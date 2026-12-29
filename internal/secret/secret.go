// Package secret は小さな秘密を保存する。安全な保存先が無い環境では保存せずにエラーにする。
package secret

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound    = errors.New("secret: 見つかりません")
	ErrUnsupported = errors.New("secret: このOSには安全な保存先が無いため保存できません")
	ErrName        = errors.New("secret: 名前が使えません")
)

const redacted = "[秘密]"

// Value は秘密の値。書式出力、JSON、ログのどれにも中身を出さない。
type Value struct{ b []byte }

// NewValue は b の写しを持つ Value を返す。
func NewValue(b []byte) Value { return Value{b: slices.Clone(b)} }

// Reveal は中身の写しを返す。必要な場所でだけ呼ぶ。
func (v Value) Reveal() []byte { return slices.Clone(v.b) }

func (v Value) String() string               { return redacted }
func (v Value) GoString() string             { return redacted }
func (v Value) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, redacted) }
func (v Value) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
func (v Value) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (v Value) LogValue() slog.Value         { return slog.StringValue(redacted) }

// Store は秘密の保存先。名前は小文字の英数字と . _ - だけを使う。
type Store interface {
	Get(name string) (Value, error)
	Set(name string, v Value) error
	Delete(name string) error // 無くてもエラーにしない
	Names() ([]string, error)
}

func checkName(name string) error {
	if name == "" || len(name) > 64 || name[0] == '.' || name[len(name)-1] == '.' {
		return ErrName
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return ErrName
		}
	}
	base, _, _ := strings.Cut(name, ".")
	switch base {
	case "con", "prn", "aux", "nul":
		return ErrName
	}
	if len(base) == 4 && (strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt")) && base[3] >= '0' && base[3] <= '9' {
		return ErrName
	}
	return nil
}

// Memory はテスト用のメモリ上の保存先。永続化しない。
type Memory struct {
	mu sync.Mutex
	m  map[string]Value
}

func NewMemory() *Memory { return &Memory{m: map[string]Value{}} }

func (s *Memory) Get(name string) (Value, error) {
	if err := checkName(name); err != nil {
		return Value{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[name]
	if !ok {
		return Value{}, ErrNotFound
	}
	return v, nil
}

func (s *Memory) Set(name string, v Value) error {
	if err := checkName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[name] = NewValue(v.b)
	return nil
}

func (s *Memory) Delete(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, name)
	return nil
}

func (s *Memory) Names() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := []string{}
	for n := range s.m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names, nil
}

// WriteFile は一時ファイルに書いてから置き換える。途中で止まっても古い内容か新しい内容が残る。
func WriteFile(path string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	// Windows では他が開いている間は置き換えに失敗するので、少し待って繰り返す。
	for i := 0; ; i++ {
		if err = os.Rename(f.Name(), path); err == nil || i == 20 {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
