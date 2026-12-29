package secret

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	crypt32       = syscall.NewLazyDLL("crypt32.dll")
	kernel32      = syscall.NewLazyDLL("kernel32.dll")
	procProtect   = crypt32.NewProc("CryptProtectData")
	procUnprotect = crypt32.NewProc("CryptUnprotectData")
	procLocalFree = kernel32.NewProc("LocalFree")
)

const uiForbidden = 0x1

type blob struct {
	n    uint32
	data *byte
}

func newBlob(b []byte) blob {
	if len(b) == 0 {
		return blob{}
	}
	return blob{uint32(len(b)), &b[0]}
}

// dpapi は現在のユーザーの鍵で暗号化または復号する。entropy が違うと復号できない。
func dpapi(proc *syscall.LazyProc, in, entropy []byte) ([]byte, error) {
	src, ent := newBlob(in), newBlob(entropy)
	var out blob
	r, _, err := proc.Call(uintptr(unsafe.Pointer(&src)), 0, uintptr(unsafe.Pointer(&ent)), 0, 0,
		uiForbidden, uintptr(unsafe.Pointer(&out)))
	if r == 0 {
		return nil, fmt.Errorf("secret: DPAPI: %w", err)
	}
	b := unsafe.Slice(out.data, out.n)
	res := slices.Clone(b)
	clear(b)
	procLocalFree.Call(uintptr(unsafe.Pointer(out.data)))
	return res, nil
}

const ext = ".dpapi"

type fileStore struct {
	mu  sync.Mutex
	dir string
}

// Open は dir に DPAPI で暗号化して保存する Store を返す。
func Open(dir string) (Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &fileStore{dir: dir}, nil
}

// 名前を追加の乱雑さに使い、別の名前のファイルへの差し替えを検出する。
func entropy(name string) []byte { return []byte("orcaport/secret/v1/" + name) }

func (s *fileStore) path(name string) string { return filepath.Join(s.dir, name+ext) }

func (s *fileStore) Get(name string) (Value, error) {
	if err := checkName(name); err != nil {
		return Value{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	enc, err := os.ReadFile(s.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return Value{}, ErrNotFound
	}
	if err != nil {
		return Value{}, err
	}
	plain, err := dpapi(procUnprotect, enc, entropy(name))
	if err != nil {
		return Value{}, err
	}
	return Value{plain}, nil
}

func (s *fileStore) Set(name string, v Value) error {
	if err := checkName(name); err != nil {
		return err
	}
	enc, err := dpapi(procProtect, v.b, entropy(name))
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return WriteFile(s.path(name), enc)
}

func (s *fileStore) Delete(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *fileStore) Names() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ext); ok && checkName(n) == nil {
			names = append(names, n)
		}
	}
	return names, nil
}
