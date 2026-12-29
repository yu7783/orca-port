package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// logFile は大きくなったら .1 に移して書き直すログ。
type logFile struct {
	path string
	max  int64
	mu   sync.Mutex
}

func (l *logFile) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// 書けなくても本体は動かし続けるので、失敗は伝えない
	os.MkdirAll(filepath.Dir(l.path), 0o700)
	if st, err := os.Stat(l.path); err == nil && st.Size()+int64(len(b)) > l.max {
		os.Rename(l.path, l.path+".1")
	}
	if f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		f.Write(b)
		f.Close()
	}
	return len(b), nil
}

// tail は直近の出力を覚えて、失敗の理由を取り出す。
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, b...)
	if n := len(t.b) - 4096; n > 0 {
		t.b = append(t.b[:0], t.b[n:]...)
	}
	return len(b), nil
}

// reason は最後の「エラー:」から先。無ければ最後の行。
func (t *tail) reason() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.TrimSpace(strings.ToValidUTF8(string(t.b), ""))
	if i := strings.LastIndex(s, "エラー:"); i >= 0 {
		s = s[i:]
	} else if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}
