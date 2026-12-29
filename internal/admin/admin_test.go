package admin

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/hostmon"
	"orcaport/internal/sched"
)

type stub struct {
	core.Engine // 使わないメソッドは呼ばれたら落ちる

	mu      sync.Mutex
	version int64
	calls   []string
	changed chan struct{}
	stopped atomic.Int32
}

func newStub() *stub { return &stub{version: 5, changed: make(chan struct{}, 1)} }

func (s *stub) Snapshot() sched.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return sched.Snapshot{Version: s.version, Bundles: []sched.BundleView{}, Jobs: []sched.JobView{}}
}
func (s *stub) Models() []core.ModelInfo {
	return []core.ModelInfo{{Spec: sched.ModelSpec{Name: "m"}, Path: `C:\secret\m.gguf`, State: core.ModelReady}}
}
func (s *stub) op(name string, version int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version != s.version {
		return sched.ErrConflict
	}
	s.calls = append(s.calls, name)
	return nil
}
func (s *stub) SetClass(v int64, id string, c sched.Class) error {
	if id == "none" {
		return sched.ErrNotFound
	}
	return s.op("class "+id, v)
}
func (s *stub) Hold(v int64, id string, h bool) error { return s.op("hold "+id, v) }
func (s *stub) Move(v int64, m sched.Move) error      { return s.op("move "+m.BundleID+" "+m.Before, v) }
func (s *stub) CancelBundle(v int64, id string) error { return s.op("cancel "+id, v) }
func (s *stub) CancelJob(id string) error             { return s.op("job "+id, s.version) }
func (s *stub) Pause(bool)                            { s.calls = append(s.calls, "pause") }
func (s *stub) PreviewMove(sched.Move) ([]sched.Impact, error) {
	return []sched.Impact{{BundleID: "b1", Delta: -time.Minute}}, nil
}
func (s *stub) Subscribe() (<-chan struct{}, func()) {
	return s.changed, func() { s.stopped.Add(1) }
}

var assets = fstest.MapFS{"index.html": {Data: []byte("<!doctype html>ok")}}

// fakeSampler は見ている人がいる間だけ測る偽物。
type fakeSampler struct {
	util       int
	subs, sent atomic.Int32
}

func (f *fakeSampler) Latest() (hostmon.Stats, bool) { return hostmon.Stats{}, false }
func (f *fakeSampler) Subscribe() (<-chan hostmon.Stats, func()) {
	f.subs.Add(1)
	ch := make(chan hostmon.Stats, 1)
	ch <- hostmon.Stats{GPUs: []hostmon.GPU{{Util: &f.util}}}
	return ch, func() { f.subs.Add(-1) }
}

func request(h http.Handler, method, path, body string, edit func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:11434"
	if method == "POST" {
		r.Header.Set("Content-Type", "application/json")
	}
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestOperations(t *testing.T) {
	s := newStub()
	h := New(s, assets, Options{Sampler: &fakeSampler{}})
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/admin/api/bundles/b1/priority", `{"version":5,"class":2}`, 200},
		{"/admin/api/bundles/b1/priority", `{"version":4,"class":2}`, 409},
		{"/admin/api/bundles/b1/priority", `{"version":5,"class":9}`, 400},
		{"/admin/api/bundles/b1/priority", `{"version":5}`, 400},
		{"/admin/api/bundles/b1/priority", `{"class":1}`, 400},
		{"/admin/api/bundles/none/priority", `{"version":5,"class":1}`, 404},
		{"/admin/api/bundles/b1/hold", `{"version":5,"held":true}`, 200},
		{"/admin/api/bundles/b1/hold", `{"version":4,"held":true}`, 409},
		{"/admin/api/bundles/b1/move", `{"version":5,"before":"b2","top":false}`, 200},
		{"/admin/api/bundles/b1/move", `{"version":1,"top":true}`, 409},
		{"/admin/api/bundles/b1/preview", `{"before":"b2"}`, 200},
		{"/admin/api/bundles/b1/cancel", `{"version":5}`, 200},
		{"/admin/api/bundles/b1/cancel", `{"version":6}`, 409},
		{"/admin/api/jobs/j1/cancel", `{}`, 200},
		{"/admin/api/pause", `{"paused":true}`, 200},
		{"/admin/api/pause", `{}`, 400},
		{"/admin/api/pause", `{"paused":true}{}`, 400},
		{"/admin/api/pause", `{"paused":true,"x":1}`, 400},
	} {
		if w := request(h, "POST", c.path, c.body, nil); w.Code != c.want {
			t.Errorf("%s %s: %d, want %d (%s)", c.path, c.body, w.Code, c.want, w.Body)
		}
	}
	want := "class b1,hold b1,move b1 b2,cancel b1,job j1,pause"
	if got := strings.Join(s.calls, ","); got != want {
		t.Errorf("calls %q", got)
	}
}

func TestStateHidesPathsAndGPU(t *testing.T) {
	h := New(newStub(), assets, Options{Sampler: &fakeSampler{}})
	w := request(h, "GET", "/admin/api/state", "", nil)
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "secret") || !strings.Contains(body, `"gpu":{"available":false}`) {
		t.Fatalf("%d %s", w.Code, body)
	}
}

func TestGuard(t *testing.T) {
	s := newStub()
	h := New(s, assets, Options{Sampler: &fakeSampler{}})
	for host, want := range map[string]int{
		"127.0.0.1:1": 200, "localhost:1": 200, "[::1]:1": 200, "localhost": 200, "[::1]": 200,
		"evil.example": 403, "127.0.0.1.evil.example:80": 403, "192.168.0.2:80": 403, "": 403,
	} {
		for _, p := range []string{"/admin/api/state", "/ui/"} {
			if w := request(h, "GET", p, "", func(r *http.Request) { r.Host = host }); w.Code != want {
				t.Errorf("host %q %s: %d", host, p, w.Code)
			}
		}
	}
	for _, c := range []struct {
		key, value string
		want       int
	}{
		{"Origin", "http://127.0.0.1:11434", 200},
		{"Origin", "http://evil.example", 403},
		{"Origin", "http://127.0.0.1:9999", 403},
		{"Origin", "null", 403},
		{"Sec-Fetch-Site", "cross-site", 403},
		{"Content-Type", "text/plain", 415},
		{"Content-Type", "", 415},
		{"Content-Type", "application/json; charset=utf-8", 200},
	} {
		w := request(h, "POST", "/admin/api/pause", `{"paused":true}`, func(r *http.Request) { r.Header.Set(c.key, c.value) })
		if w.Code != c.want {
			t.Errorf("%s=%q: %d, want %d", c.key, c.value, w.Code, c.want)
		}
	}
	if len(s.calls) != 2 {
		t.Errorf("拒否した操作が実行された: %v", s.calls)
	}
}

func TestSSE(t *testing.T) {
	s := newStub()
	gpus := &fakeSampler{util: 40}
	h := New(s, assets, Options{Sampler: gpus, Heartbeat: 30 * time.Millisecond, MinInterval: 5 * time.Millisecond})
	srv := httptest.NewServer(h)
	defer srv.Close()
	if gpus.subs.Load() != 0 {
		t.Fatal("画面がないのに GPU を読んだ")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/admin/api/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatal(ct)
	}
	br := bufio.NewReader(res.Body)
	next := func(event string) string {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("waiting %s: %v", event, err)
			}
			if line == "event: "+event+"\n" {
				data, _ := br.ReadString('\n')
				return strings.TrimPrefix(data, "data: ")
			}
		}
	}
	next("state")
	if !strings.Contains(next("gpu"), `"util":40`) {
		t.Fatal("gpu")
	}
	next("ping")
	s.mu.Lock()
	s.version = 9
	s.mu.Unlock()
	s.changed <- struct{}{}
	var v stateView
	if err := json.Unmarshal([]byte(next("state")), &v); err != nil || v.Snapshot.Version != 9 {
		t.Fatal(v, err)
	}

	cancel()
	_, _ = io.Copy(io.Discard, res.Body)
	deadline := time.Now().Add(2 * time.Second)
	for s.stopped.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.stopped.Load() == 0 {
		t.Fatal("購読が止まらない")
	}
	for gpus.subs.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gpus.subs.Load() != 0 {
		t.Fatal("切断後も GPU を読んでいる")
	}
}
