package main

import (
	"bytes"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type memKey map[string]string

func (m memKey) Get(n string) (string, bool, error) { v, ok := m[n]; return v, ok, nil }
func (m memKey) Set(n, v string) error              { m[n] = v; return nil }
func (m memKey) Delete(n string) error              { delete(m, n); return nil }

func TestAutostart(t *testing.T) {
	m := memKey{}
	a := autostart{m, `C:\Program Files\x\orcaport-tray.exe`}
	if a.enabled() {
		t.Fatal("既定で有効")
	}
	a.set(true)
	if !a.enabled() || m[runName] != `"C:\Program Files\x\orcaport-tray.exe" -autostart` {
		t.Fatal(m)
	}
	a.set(false)
	if len(m) != 0 {
		t.Fatal(m)
	}
}

func TestSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "d", "tray.json")
	s := loadSettings(p)
	if !s.CheckUpdates {
		t.Fatal("既定")
	}
	s.CheckUpdates = false
	if err := s.save(p); err != nil {
		t.Fatal(err)
	}
	if loadSettings(p).CheckUpdates {
		t.Fatal("保存されない")
	}
	os.WriteFile(p, []byte("{"), 0o600)
	if loadSettings(p).CheckUpdates {
		t.Fatal("読めない設定で通信する")
	}
}

func TestStatusAndSummary(t *testing.T) {
	var paused string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			paused = r.URL.Path + " " + r.Header.Get("Content-Type") + " " + string(b)
			return
		}
		w.Write([]byte(`{"snapshot":{"paused":true,"gate":{"localStopped":true,"detail":"ゲーム中"},
			"jobs":[{"state":"running"},{"state":"waiting"},{"state":"waiting"}]}}`))
	}))
	defer s.Close()
	a := coreAPI{s.URL}
	st, err := a.status()
	if err != nil || st.Running != 1 || st.Waiting != 2 || !st.Paused || st.Stopped != "ゲーム中" {
		t.Fatal(st, err)
	}
	got := strings.Join(summary(running, "", st, nil), "/")
	if got != "実行中 1件・待機 2件/一時停止中/停止中: ゲーム中" {
		t.Fatal(got)
	}
	if got := summary(failed, "理由", st, nil); got[1] != "理由" {
		t.Fatal(got)
	}
	if err := a.pause(false); err != nil || paused != `/admin/api/pause application/json {"paused":false}` {
		t.Fatal(paused, err)
	}
}

func TestCoreBase(t *testing.T) {
	d := t.TempDir()
	if got := coreBase(d); got != "http://127.0.0.1:18100" {
		t.Fatal(got)
	}
	os.WriteFile(filepath.Join(d, "config.json"), []byte("\xef\xbb\xbf{\"port\": 19000, \"vramMB\": 1}"), 0o600)
	if got := coreBase(d); got != "http://127.0.0.1:19000" {
		t.Fatal(got)
	}
}

func TestOutput(t *testing.T) {
	var tl tail
	tl.Write([]byte("起動\nエラー: 設定がありません\n詳しく\n"))
	if got := tl.reason(); got != "エラー: 設定がありません\n詳しく" {
		t.Fatal(got)
	}
	tl.Write(bytes.Repeat([]byte("x"), 10000))
	if len(tl.b) > 4096 || len([]rune(tl.reason())) > 301 {
		t.Fatal(len(tl.b))
	}
	l := &logFile{path: filepath.Join(t.TempDir(), "logs", "a.log"), max: 10}
	l.Write([]byte("12345678"))
	l.Write([]byte("abcdefgh"))
	a, _ := os.ReadFile(l.path)
	b, _ := os.ReadFile(l.path + ".1")
	if string(a) != "abcdefgh" || string(b) != "12345678" {
		t.Fatal(string(a), string(b))
	}
}

func TestIcons(t *testing.T) {
	for _, light := range []bool{true, false} {
		for _, size := range []int{16, 20, 32} {
			b, err := iconPNG(light, size)
			if err != nil {
				t.Fatal(err)
			}
			img, err := png.Decode(bytes.NewReader(b))
			if err != nil || img.Bounds().Dx() != size {
				t.Fatal(err)
			}
		}
	}
}

func TestWelcomeOnce(t *testing.T) {
	dir := t.TempDir()
	w := newWelcome(dir)
	if !w.due() || w.due() {
		t.Fatal("初回に1回だけ開く")
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o600)
	w = newWelcome(dir)
	if w.due() {
		t.Fatal("設定があれば開かない")
	}
}
