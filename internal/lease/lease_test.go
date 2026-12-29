package lease

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

type fake struct {
	mu     sync.Mutex
	loaded map[string]bool
	events chan core.Event
}

func (f *fake) Models() []core.ModelInfo {
	return []core.ModelInfo{{Spec: sched.ModelSpec{Name: "a", VRAMMB: 3000, Slots: 2}}}
}
func (f *fake) Load(_ context.Context, m string) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loaded[m] = true
	return 0, nil
}
func (f *fake) Unload(_ context.Context, m string) error {
	time.Sleep(20 * time.Millisecond) // 止まるまでの時間
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.loaded, m)
	return nil
}
func (f *fake) Do(context.Context, string, string, http.Header, []byte) (*http.Response, error) {
	return nil, nil
}
func (f *fake) Events() <-chan core.Event { return f.events }
func (f *fake) Close() error              { return nil }
func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.loaded)
}

func setup(t *testing.T) (core.Engine, *fake, *Handler) {
	t.Helper()
	cfg := sched.DefaultConfig()
	cfg.VRAMMB = 8000
	cfg.MaxParallel = 2
	cfg.Models = []sched.ModelSpec{{Name: "a", VRAMMB: 3000, Slots: 2}, Spec(8000)}
	s, err := sched.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{loaded: map[string]bool{}, events: make(chan core.Event)}
	e := core.New(s, Wrap(f), nil, core.Options{CloseTimeout: time.Second})
	t.Cleanup(func() { e.Close() })
	return e, f, New(e, Options{unit: 20 * time.Millisecond})
}

func call(t *testing.T, h http.Handler, method, path, body string) (int, view) {
	t.Helper()
	r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var v view
	json.Unmarshal(w.Body.Bytes(), &v)
	return w.Code, v
}

const base = "/orca/v1/gpu-leases"

func create(t *testing.T, h http.Handler, body string) string {
	t.Helper()
	code, v := call(t, h, "POST", base, body)
	if code != 202 || v.State != "waiting" || v.ID == "" {
		t.Fatal(code, v)
	}
	return v.ID
}

func llm(t *testing.T, e core.Engine, run func()) core.Handle {
	t.Helper()
	h, err := e.Submit(sched.Request{App: "chat", Model: "a"}, func(context.Context, int, core.Backend, core.Control) (sched.Result, error) {
		run()
		return sched.Result{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestGrantAfterAllStopped(t *testing.T) {
	e, f, h := setup(t)
	release := make(chan struct{})
	first := llm(t, e, func() { <-release })
	id := create(t, h, `{"app":"upscaler","label":"拡大","priority":"normal"}`)
	if _, v := call(t, h, "GET", base+"/"+id, ""); v.State != "waiting" || v.Reason == "" {
		t.Fatal(v)
	}
	close(release)
	first.Wait(context.Background())
	_, v := call(t, h, "GET", base+"/"+id+"?wait=30", "")
	if v.State != "granted" || f.count() != 0 {
		t.Fatal(v, f.count())
	}
	// 許可中のLLMは待つ
	started := make(chan struct{})
	next := llm(t, e, func() { close(started) })
	select {
	case <-started:
		t.Fatal("許可中に実行した")
	case <-time.After(30 * time.Millisecond):
	}
	if code, v := call(t, h, "POST", base+"/"+id+"/heartbeat", `{"done":3}`); code != 200 || v.Done != 3 {
		t.Fatal(code, v)
	}
	if code, v := call(t, h, "DELETE", base+"/"+id, ""); code != 200 || v.State != "released" {
		t.Fatal(code, v)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := next.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, h, "POST", base+"/"+id+"/heartbeat", ""); code != 410 {
		t.Fatal(code)
	}
}

func TestExpiry(t *testing.T) {
	e, _, h := setup(t)
	a := create(t, h, `{"app":"x","ttlSeconds":5}`)
	b := create(t, h, `{"app":"y","ttlSeconds":5}`)
	// 放置した許可と順番待ちは、どちらも自動で返る
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for len(e.Snapshot().Jobs) > 0 {
		if ctx.Err() != nil {
			t.Fatal("返却されない")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, id := range []string{a, b} {
		if _, v := call(t, h, "GET", base+"/"+id, ""); v.State != "expired" {
			t.Fatal(v)
		}
	}
	// heartbeat があれば続く
	c := create(t, h, `{"app":"z","ttlSeconds":5}`)
	for range 10 {
		time.Sleep(40 * time.Millisecond)
		if code, v := call(t, h, "POST", base+"/"+c+"/heartbeat", ""); code != 200 || v.State != "granted" {
			t.Fatal(code, v)
		}
	}
}

func TestUserCancelAndClose(t *testing.T) {
	e, _, h := setup(t)
	id := create(t, h, `{"app":"x"}`)
	call(t, h, "GET", base+"/"+id+"?wait=30", "")
	if err := e.CancelJob(id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if code, v := call(t, h, "POST", base+"/"+id+"/heartbeat", ""); code != 410 || v.State != "released" || v.Error == "" {
		t.Fatal(code, v)
	}
	// アプリが返すまで枠は空けない
	if len(e.Snapshot().Jobs) != 1 {
		t.Fatal("先に枠が空いた")
	}
	call(t, h, "DELETE", base+"/"+id, "")
	other := create(t, h, `{"app":"y"}`)
	call(t, h, "GET", base+"/"+other+"?wait=30", "")
	start := time.Now()
	e.Close()
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("終了が遅い")
	}
}

func TestRejects(t *testing.T) {
	e, _, h := setup(t)
	for _, body := range []string{`{}`, `{"app":"x","priority":"urgent"}`, `{"app":"x","ttlSeconds":4}`, `{"app":"x","x":1}`} {
		if code, _ := call(t, h, "POST", base, body); code != 400 {
			t.Error(body, code)
		}
	}
	for _, c := range []struct{ host, origin string }{{"evil.example", ""}, {"127.0.0.1", "http://evil.example"}} {
		r := httptest.NewRequest("POST", "http://127.0.0.1"+base, strings.NewReader(`{"app":"x"}`))
		r.Host = c.host
		r.Header.Set("Origin", c.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Error(c, w.Code)
		}
	}
	pub := Hide(e)
	for _, m := range pub.Models() {
		if Hidden(m.Spec.Name) {
			t.Error("一覧に出ている")
		}
	}
	if _, err := pub.Submit(sched.Request{Model: Model}, nil); err == nil {
		t.Error("指定できてしまう")
	}
}

func TestRevokedIsBounded(t *testing.T) {
	e, _, h := setup(t)
	revoke := func() string {
		id := create(t, h, `{"app":"x","ttlSeconds":5}`)
		call(t, h, "GET", base+"/"+id+"?wait=30", "")
		if err := e.CancelJob(id); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
		return id
	}
	// 問い合わせを続けても、返さなければ期限で空く
	id := revoke()
	for i := 0; len(e.Snapshot().Jobs) > 0; i++ {
		if i > 100 {
			t.Fatal("枠が空かない")
		}
		call(t, h, "GET", base+"/"+id, "")
		time.Sleep(10 * time.Millisecond)
	}
	// 終了時は返却を待たない
	revoke()
	e.Pause(true)
	h.Close()
	start := time.Now()
	e.Close()
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("終了が遅い")
	}
}
