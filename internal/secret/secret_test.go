package secret

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestValueHidden(t *testing.T) {
	v := NewValue([]byte("hunter2"))
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "v", v, "s", struct{ V Value }{v})
	j, _ := json.Marshal(struct{ V Value }{v})
	out := fmt.Sprintf("%v %+v %#v %s %x %q %d", v, struct{ V Value }{v}, v, v, v, &v, v) + log.String() + string(j)
	for _, leak := range []string{"hunter2", "68756e74", "104 117", "aHVudGVy"} {
		if strings.Contains(out, leak) {
			t.Fatalf("漏れた: %s", out)
		}
	}
}

func contract(t *testing.T, s Store) {
	if _, err := s.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "A", "../x", "aux", "com1.key", "a/b", ".h", "a."} {
		if err := s.Set(bad, NewValue([]byte("x"))); !errors.Is(err, ErrName) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	for _, v := range []string{"one", "two"} {
		if err := s.Set("master", NewValue([]byte(v))); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get("master")
		if err != nil || string(got.Reveal()) != v {
			t.Fatal(err)
		}
	}
	names, err := s.Names()
	if err != nil || !slices.Equal(names, []string{"master"}) {
		t.Fatal(names, err)
	}
	if err := s.Delete("master"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("master"); err != nil {
		t.Fatal(err)
	}
}

func TestMemory(t *testing.T) { contract(t, NewMemory()) }

func TestDPAPI(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if runtime.GOOS != "windows" {
		if !errors.Is(err, ErrUnsupported) {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	contract(t, s)
	plain := []byte("very-secret-value-0123456789")
	if err := s.Set("k", NewValue(plain)); err != nil {
		t.Fatal(err)
	}
	enc, err := os.ReadFile(filepath.Join(dir, "k.dpapi"))
	if err != nil || bytes.Contains(enc, plain) {
		t.Fatal("平文で保存されている", err)
	}
	again, _ := Open(dir)
	got, err := again.Get("k")
	if err != nil || !bytes.Equal(got.Reveal(), plain) {
		t.Fatal(err)
	}
	// 別の名前への差し替えは復号できない。
	_ = os.WriteFile(filepath.Join(dir, "other.dpapi"), enc, 0o600)
	if _, err := s.Get("other"); err == nil {
		t.Fatal("差し替えを通した")
	}
	enc[len(enc)-1] ^= 1
	_ = os.WriteFile(filepath.Join(dir, "k.dpapi"), enc, 0o600)
	if _, err := s.Get("k"); err == nil {
		t.Fatal("改ざんを通した")
	}
	_ = os.WriteFile(filepath.Join(dir, "k.dpapi"), nil, 0o600)
	if _, err := s.Get("k"); err == nil {
		t.Fatal("空を通した")
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".tmp-*"))
	if len(left) != 0 {
		t.Fatal(left)
	}
}
