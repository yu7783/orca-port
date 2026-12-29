package store

import (
	"errors"
	"syscall"
	"unsafe"
)

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	crypt32            = syscall.NewLazyDLL("crypt32.dll")
	procMoveFileEx     = kernel32.NewProc("MoveFileExW")
	procCryptProtect   = crypt32.NewProc("CryptProtectData")
	procCryptUnprotect = crypt32.NewProc("CryptUnprotectData")
)

// replaceFile は置き換えがディスクに届くまで戻らない。
func replaceFile(from, to string) error {
	f, err := syscall.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	t, err := syscall.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	const replaceExisting, writeThrough = 1, 8
	r, _, e := procMoveFileEx.Call(uintptr(unsafe.Pointer(f)), uintptr(unsafe.Pointer(t)), replaceExisting|writeThrough)
	if r == 0 {
		return e
	}
	return nil
}

// lockFile は共有なしで開く。プロセスが落ちれば OS が解放する。
func lockFile(path string) (func(), error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		const sharingViolation = syscall.Errno(32)
		if errors.Is(err, sharingViolation) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { syscall.CloseHandle(h) }, nil
}

type dataBlob struct {
	n    uint32
	data *byte
}

func newBlob(b []byte) *dataBlob {
	if len(b) == 0 {
		return &dataBlob{}
	}
	return &dataBlob{uint32(len(b)), &b[0]}
}

// dpapi は現在の Windows ユーザーに結びついた保護。
type dpapi struct{}

func (dpapi) call(proc *syscall.LazyProc, in []byte) ([]byte, error) {
	const uiForbidden = 1
	var out dataBlob
	entropy := newBlob([]byte("orcaport/store/v1"))
	r, _, e := proc.Call(uintptr(unsafe.Pointer(newBlob(in))), 0, uintptr(unsafe.Pointer(entropy)),
		0, 0, uiForbidden, uintptr(unsafe.Pointer(&out)))
	if r == 0 {
		return nil, e
	}
	defer syscall.LocalFree(syscall.Handle(uintptr(unsafe.Pointer(out.data))))
	return append([]byte(nil), unsafe.Slice(out.data, out.n)...), nil
}

func (d dpapi) Protect(b []byte) ([]byte, error)   { return d.call(procCryptProtect, b) }
func (d dpapi) Unprotect(b []byte) ([]byte, error) { return d.call(procCryptUnprotect, b) }

func defaultProtector() Protector { return dpapi{} }
