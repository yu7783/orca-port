package app

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

const logMaxBytes = 5 << 20 // 超えたら .1 に1世代だけ残す

// capped は大きさに上限のあるログファイル。書けなくても本体は止めない。
type capped struct {
	mu   sync.Mutex
	path string
	max  int64
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, err := os.Stat(c.path); err == nil && st.Size()+int64(len(p)) > c.max {
		os.Remove(c.path + ".1")
		if os.Rename(c.path, c.path+".1") != nil {
			os.Truncate(c.path, 0)
		}
	}
	if f, err := os.OpenFile(c.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		f.Write(p[:min(int64(len(p)), c.max)])
		f.Close()
	}
	return len(p), nil
}

// newLogger は画面と dir/logs/core.log の両方に書く(orcaport.log は通知領域の見張り役が使う)。
// 書くのは本体が作った日本語の文だけにする。会話の本文・鍵・トークン・要求の内容は渡さない。
func newLogger(dir string, console io.Writer) *log.Logger {
	logs := filepath.Join(dir, "logs")
	if console == nil {
		console = io.Discard
	}
	w := console
	if os.MkdirAll(logs, 0o700) == nil {
		w = io.MultiWriter(&capped{path: filepath.Join(logs, "core.log"), max: logMaxBytes}, console)
	}
	return log.New(w, "", log.LstdFlags)
}
