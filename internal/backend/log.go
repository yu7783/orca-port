package backend

import (
	"os"
	"strings"
	"sync"
)

const (
	tailLines = 20
	tailWidth = 500
)

// logFile は大きさの上限で入れ替えるログ。書けなくてもエンジンは止めない。
type logFile struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		if l.f == nil {
			f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return n, nil
			}
			st, err := f.Stat()
			if err != nil {
				f.Close()
				return n, nil
			}
			l.f, l.size = f, st.Size()
		}
		if l.size >= l.max {
			l.f.Close()
			l.f = nil
			if os.Rename(l.path, l.path+".1") != nil && os.Truncate(l.path, 0) != nil {
				return n, nil
			}
			continue
		}
		k := min(int64(len(p)), l.max-l.size)
		w, err := l.f.Write(p[:k])
		l.size += int64(w)
		if err != nil {
			return n, nil
		}
		p = p[k:]
	}
	return n, nil
}

func (l *logFile) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
}

// tail は出力の最後の数行を覚える。
type tail struct {
	mu    sync.Mutex
	lines []string
	part  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range p {
		switch {
		case c == '\n':
			t.lines = append(t.lines, strings.TrimRight(string(t.part), "\r"))
			t.part = t.part[:0]
			if len(t.lines) > tailLines {
				t.lines = t.lines[1:]
			}
		case len(t.part) < tailWidth:
			t.part = append(t.part, c)
		}
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.Join(t.lines, "\n")
	if len(t.part) > 0 {
		s = strings.TrimPrefix(s+"\n"+string(t.part), "\n")
	}
	return strings.ToValidUTF8(s, "?")
}
