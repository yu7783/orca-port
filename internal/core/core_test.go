package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"orcaport/internal/sched"
)

type fakeBackend struct {
	mu        sync.Mutex
	loaded    map[string]bool
	using     map[string]int
	loads     map[string]int
	unloads   int
	loadWait  time.Duration
	loadErr   map[string]error
	violation []string
	events    chan Event
	closed    bool
	unloadErr map[string]int // 残りの失敗回数
	loading   map[string]bool
}

func newFake() *fakeBackend {
	return &fakeBackend{
		loaded: map[string]bool{}, using: map[string]int{}, loads: map[string]int{},
		loadErr: map[string]error{}, unloadErr: map[string]int{}, loading: map[string]bool{}, events: make(chan Event, 8),
	}
}

func (f *fakeBackend) Models() []ModelInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ModelInfo
	for _, name := range []string{"a", "b"} {
		st := ModelIdle
		switch {
		case f.loading[name]:
			st = ModelLoading
		case f.loaded[name]:
			st = ModelReady
		}
		out = append(out, ModelInfo{Spec: sched.ModelSpec{Name: name}, State: st})
	}
	return out
}

func (f *fakeBackend) Load(ctx context.Context, m string) (time.Duration, error) {
	f.mu.Lock()
	if f.loaded[m] {
		f.mu.Unlock()
		return 0, nil
	}
	f.loads[m]++
	// テストのモデルは2つ同時には載らない大きさ
	if len(f.loaded) > 0 {
		f.violation = append(f.violation, "VRAMを超える読み込み: "+m)
	}
	wait, err := f.loadWait, f.loadErr[m]
	f.loading[m] = true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.loading, m)
		f.mu.Unlock()
	}()
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	f.loaded[m] = true
	f.mu.Unlock()
	return wait, nil
}

func (f *fakeBackend) Unload(_ context.Context, m string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.using[m] > 0 {
		f.violation = append(f.violation, "使用中のモデルを降ろした: "+m)
	}
	if f.unloadErr[m] > 0 {
		f.unloadErr[m]--
		return errors.New("止められません")
	}
	f.unloads++
	delete(f.loaded, m)
	return nil
}

func (f *fakeBackend) Do(context.Context, string, string, http.Header, []byte) (*http.Response, error) {
	return nil, errors.New("未使用")
}
func (f *fakeBackend) Events() <-chan Event { return f.events }
func (f *fakeBackend) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.events)
	}
	return nil
}

func (f *fakeBackend) use(m string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n > 0 && !f.loaded[m] {
		f.violation = append(f.violation, "読み込み前に実行: "+m)
	}
	f.using[m] += n
}

type memRec struct {
	mu   sync.Mutex
	recs []Record
}

func (r *memRec) Write(rec Record) { r.mu.Lock(); r.recs = append(r.recs, rec); r.mu.Unlock() }
func (r *memRec) Close() error     { return nil }
func (r *memRec) all() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Record(nil), r.recs...)
}

func setup(t *testing.T, edit func(*sched.Config), opts ...Options) (Engine, *fakeBackend, *memRec) {
	t.Helper()
	before := runtime.NumGoroutine()
	cfg := sched.DefaultConfig()
	cfg.VRAMMB = 10000
	cfg.Models = []sched.ModelSpec{
		{Name: "a", VRAMMB: 6000, Slots: 4},
		{Name: "b", VRAMMB: 6000, Slots: 4},
	}
	if edit != nil {
		edit(&cfg)
	}
	s, err := sched.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f, r := newFake(), &memRec{}
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	e := New(s, f, r, o)
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		for _, v := range f.violation {
			t.Error(v)
		}
		f.mu.Unlock()
		for i := 0; runtime.NumGoroutine() > before; i++ {
			if i > 500 {
				t.Errorf("ゴルーチンが残っている: %d > %d", runtime.NumGoroutine(), before)
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	return e, f, r
}

func req(model string, c sched.Class) sched.Request {
	return sched.Request{App: fmt.Sprintf("app%d", c), Model: model, Class: &c, MaxTokens: 100}
}

func submit(t *testing.T, e Engine, r sched.Request, run Exec) Handle {
	t.Helper()
	h, err := e.Submit(r, run)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func wait(t *testing.T, h Handle) (sched.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := h.Wait(ctx)
	if ctx.Err() != nil {
		t.Fatalf("仕事 %s が終わらない", h.ID())
	}
	return res, err
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("待ちきれない")
		panic("unreachable")
	}
}

func ok(context.Context, int, Backend, Control) (sched.Result, error) { return sched.Result{}, nil }

// block は release か取り消しまで戻らない。
func block(started chan<- int, release <-chan struct{}) Exec {
	return func(ctx context.Context, n int, _ Backend, _ Control) (sched.Result, error) {
		started <- n
		select {
		case <-release:
			return sched.Result{}, nil
		case <-ctx.Done():
			return sched.Result{}, context.Cause(ctx)
		}
	}
}

func TestPreempt(t *testing.T) {
	e, _, r := setup(t, nil)
	started := make(chan int, 4)
	release := make(chan struct{})
	causes := make(chan error, 4)
	stale := make(chan Control, 1)
	low := submit(t, e, req("a", sched.Background), func(ctx context.Context, n int, be Backend, c Control) (sched.Result, error) {
		if n > 0 {
			return sched.Result{}, nil
		}
		res, err := block(started, release)(ctx, n, be, c)
		causes <- context.Cause(ctx)
		if c.Sent() {
			t.Error("割り込み後の Sent が true")
		}
		stale <- c
		return res, err
	})
	recv(t, started)
	// PreemptMinRemain を超える残りが要るので、出力の見込みを大きくする
	high := submit(t, e, req("a", sched.Interactive), ok)
	if err := recv(t, causes); !errors.Is(err, ErrPreempted) {
		t.Fatalf("取り消し原因: %v", err)
	}
	wait(t, high)
	if res, err := wait(t, low); err != nil || res.State != sched.Done {
		t.Fatal(res, err)
	}
	if (<-stale).Sent() {
		t.Error("古い回の Sent が true")
	}
	for _, rec := range r.all() {
		if rec.JobID == low.ID() && rec.Restarts != 1 {
			t.Error("やり直し回数", rec.Restarts)
		}
	}
}

func TestPreemptThenCancel(t *testing.T) {
	e, _, _ := setup(t, nil)
	started := make(chan int, 1)
	preempted := make(chan struct{})
	finish := make(chan struct{})
	low := submit(t, e, req("a", sched.Background), func(ctx context.Context, _ int, _ Backend, _ Control) (sched.Result, error) {
		started <- 0
		<-ctx.Done()
		close(preempted)
		<-finish // 後始末中
		return sched.Result{}, context.Cause(ctx)
	})
	recv(t, started)
	high := submit(t, e, req("a", sched.Interactive), ok)
	recv(t, preempted)
	low.Cancel()
	low.Cancel()
	close(finish)
	if _, err := wait(t, low); !errors.Is(err, ErrCancelled) {
		t.Fatal(err)
	}
	wait(t, high)
	if v, found := e.Job(low.ID()); !found || v.State != sched.Cancelled {
		t.Fatal(v, found)
	}
}

func TestPreemptSentRace(t *testing.T) {
	e, _, _ := setup(t, nil)
	for i := range 300 {
		started := make(chan struct{})
		var won atomic.Bool
		low := submit(t, e, sched.Request{App: "bg", Model: "a", Class: ptr(sched.Background), BundleKey: fmt.Sprint(i), MaxTokens: 100},
			func(ctx context.Context, n int, _ Backend, c Control) (sched.Result, error) {
				if n > 0 {
					return sched.Result{}, nil
				}
				close(started)
				for range rand.Intn(20) {
					runtime.Gosched()
				}
				if !c.Sent() {
					return sched.Result{}, nil
				}
				won.Store(true)
				runtime.Gosched()
				if ctx.Err() != nil || !c.Sent() {
					t.Error("送信開始後に止められた", context.Cause(ctx))
				}
				return sched.Result{}, nil
			})
		recv(t, started)
		high := submit(t, e, req("a", sched.Interactive), ok)
		wait(t, high)
		if _, err := wait(t, low); err != nil {
			t.Fatal(err)
		}
		if v, _ := e.Job(low.ID()); won.Load() && v.Restarts != 0 {
			t.Fatal("送信した仕事がやり直された")
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestCancelCompletionRace(t *testing.T) {
	e, _, r := setup(t, nil)
	var hs []Handle
	for range 300 {
		h := submit(t, e, req("a", sched.Normal), ok)
		go h.Cancel()
		hs = append(hs, h)
	}
	for _, h := range hs {
		res, err := wait(t, h)
		if (res.State == sched.Done) != (err == nil) || (res.State != sched.Done && !errors.Is(err, ErrCancelled)) {
			t.Fatal(res, err)
		}
	}
	if n := len(r.all()); n != 300 {
		t.Fatal("記録", n)
	}
	if s := e.Snapshot(); len(s.Jobs) != 0 {
		t.Fatal("残り", len(s.Jobs))
	}
}

func TestManyJobsAndLimit(t *testing.T) {
	e, f, r := setup(t, func(c *sched.Config) { c.MaxParallel = 3 })
	changed, stop := e.Subscribe()
	defer stop()
	f.loadWait = time.Millisecond
	var running, peak, ran atomic.Int32
	var hs []Handle
	for i := range 400 {
		m := []string{"a", "b"}[rand.Intn(2)]
		c := sched.Class(rand.Intn(3))
		q := req(m, c)
		q.BundleKey = fmt.Sprint(i % 7)
		h := submit(t, e, q, func(ctx context.Context, _ int, _ Backend, ctl Control) (sched.Result, error) {
			n := running.Add(1)
			defer running.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			f.use(m, 1)
			defer f.use(m, -1)
			ctl.Progress(1)
			runtime.Gosched()
			if ctx.Err() != nil || !ctl.Sent() {
				return sched.Result{}, context.Cause(ctx)
			}
			ran.Add(1)
			return sched.Result{OutputTokens: 1}, nil
		})
		hs = append(hs, h)
	}
	recv(t, changed)
	for _, h := range hs {
		if _, err := wait(t, h); err != nil {
			t.Fatal(err)
		}
	}
	if peak.Load() > 3 || ran.Load() != 400 || len(r.all()) != 400 {
		t.Fatal("枠か件数", peak.Load(), ran.Load(), len(r.all()))
	}
}

func TestSwapAndLoadCoalesce(t *testing.T) {
	e, f, _ := setup(t, func(c *sched.Config) { c.MaxParallel = 4 })
	f.loadWait = 20 * time.Millisecond
	run := func(m string) Exec {
		return func(context.Context, int, Backend, Control) (sched.Result, error) {
			f.use(m, 1)
			defer f.use(m, -1)
			time.Sleep(time.Millisecond)
			return sched.Result{}, nil
		}
	}
	var hs []Handle
	for _, m := range []string{"a", "b", "a"} {
		for range 4 {
			hs = append(hs, submit(t, e, req(m, sched.Normal), run(m)))
		}
		for _, h := range hs {
			wait(t, h)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loads["a"] != 2 || f.loads["b"] != 1 || f.unloads != 2 {
		t.Fatal(f.loads, f.unloads)
	}
}

func TestCancelDuringLoad(t *testing.T) {
	e, f, _ := setup(t, nil)
	f.loadWait = 50 * time.Millisecond
	h := submit(t, e, req("a", sched.Normal), ok)
	h.Cancel()
	if _, err := wait(t, h); !errors.Is(err, ErrCancelled) {
		t.Fatal(err)
	}
	// 読み込み中のモデルを追い出す仕事が来ても固まらない
	if _, err := wait(t, submit(t, e, req("b", sched.Normal), ok)); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFailure(t *testing.T) {
	e, f, r := setup(t, nil)
	f.loadErr["a"] = &EngineError{Model: "a", Reason: "VRAMが足りません"}
	var hs []Handle
	for range 20 {
		hs = append(hs, submit(t, e, req("a", sched.Normal), ok))
	}
	other := submit(t, e, req("b", sched.Normal), ok)
	for _, h := range hs {
		res, err := wait(t, h)
		var ee *EngineError
		if res.State != sched.Failed || !errors.As(err, &ee) || res.Err != "VRAMが足りません" {
			t.Fatal(res, err)
		}
	}
	if _, err := wait(t, other); err != nil {
		t.Fatal(err)
	}
	if rec := r.all()[0]; rec.Err == "" {
		t.Error("理由がない")
	}
}

func TestCrash(t *testing.T) {
	e, f, _ := setup(t, nil)
	crash := func() {
		f.mu.Lock()
		delete(f.loaded, "a")
		f.mu.Unlock()
		f.events <- Event{Model: "a", Kind: EventCrashed, Err: "落ちました"}
	}
	started := make(chan int, 4)
	release := make(chan struct{})
	h := submit(t, e, req("a", sched.Normal), block(started, release))
	recv(t, started)
	crash()
	if n := recv(t, started); n != 1 {
		t.Fatal("attempt", n)
	}
	crash()
	res, err := wait(t, h)
	if res.State != sched.Failed || err == nil || res.Err != "落ちました" {
		t.Fatal(res, err)
	}
	f.mu.Lock()
	n := f.loads["a"]
	f.mu.Unlock()
	if n != 2 {
		t.Fatal("読み込み回数", n)
	}

	// 送った後は、やり直さない
	var calls atomic.Int32
	h = submit(t, e, req("a", sched.Normal), func(context.Context, int, Backend, Control) (sched.Result, error) {
		return sched.Result{}, nil
	})
	wait(t, h)
	h = submit(t, e, req("a", sched.Normal), func(_ context.Context, _ int, _ Backend, c Control) (sched.Result, error) {
		calls.Add(1)
		c.Sent()
		return sched.Result{}, &EngineError{Model: "a", Reason: "切れました"}
	})
	if _, err := wait(t, h); err == nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}

	// 届かなかっただけなら1回やり直す
	h = submit(t, e, req("a", sched.Normal), func(_ context.Context, n int, _ Backend, _ Control) (sched.Result, error) {
		if n == 0 {
			return sched.Result{}, &EngineError{Model: "a", Reason: "届きません"}
		}
		return sched.Result{}, nil
	})
	if _, err := wait(t, h); err != nil {
		t.Fatal(err)
	}
}

// クラウドは二重に課金されうるので、切れても自動では送り直さない。
func TestRemoteIsNotResent(t *testing.T) {
	e, _, _ := setup(t, func(c *sched.Config) {
		c.Models = append(c.Models, sched.ModelSpec{Name: "cloud", Slots: 2, Remote: true})
	})
	var calls atomic.Int32
	h := submit(t, e, req("cloud", sched.Normal), func(context.Context, int, Backend, Control) (sched.Result, error) {
		calls.Add(1)
		return sched.Result{}, &EngineError{Model: "cloud", Reason: "切れました"}
	})
	if _, err := wait(t, h); err == nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
}

func TestPanicAndNoBody(t *testing.T) {
	e, _, r := setup(t, nil)
	const secret = "秘密の会話"
	for range 5 {
		res, err := wait(t, submit(t, e, req("a", sched.Normal), func(context.Context, int, Backend, Control) (sched.Result, error) {
			panic(secret)
		}))
		if res.State != sched.Failed || err == nil {
			t.Fatal(res, err)
		}
	}
	wait(t, submit(t, e, req("a", sched.Normal), func(context.Context, int, Backend, Control) (sched.Result, error) {
		return sched.Result{}, errors.New(secret)
	}))
	if _, err := wait(t, submit(t, e, req("a", sched.Normal), ok)); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r.all())
	if err != nil || strings.Contains(string(b), secret) {
		t.Fatal(err, string(b))
	}
}

func TestOps(t *testing.T) {
	e, _, _ := setup(t, nil)
	started := make(chan int, 1)
	release := make(chan struct{})
	first := submit(t, e, req("a", sched.Normal), block(started, release))
	recv(t, started)
	second := submit(t, e, req("a", sched.Normal), ok)
	v, found := e.Job(second.ID())
	if !found || v.State != sched.Waiting {
		t.Fatal(v, found)
	}
	if err := e.Hold(0, v.BundleID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.CancelBundle(0, v.BundleID); err != nil {
		t.Fatal(err)
	}
	for _, h := range []Handle{first, second} {
		if _, err := wait(t, h); !errors.Is(err, ErrCancelled) {
			t.Fatal(err)
		}
	}
	if err := e.CancelJob(first.ID()); !errors.Is(err, sched.ErrNotFound) {
		t.Fatal(err)
	}
	e.Pause(true)
	h := submit(t, e, req("a", sched.Normal), ok)
	if err := e.CancelJob(h.ID()); err != nil {
		t.Fatal(err)
	}
	wait(t, h)
}

func TestClose(t *testing.T) {
	e, _, r := setup(t, func(c *sched.Config) { c.MaxParallel = 2 })
	started := make(chan int, 100)
	var hs []Handle
	for range 100 {
		hs = append(hs, submit(t, e, req("a", sched.Normal), block(started, nil)))
	}
	recv(t, started)
	recv(t, started)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { e.Close() })
	}
	wg.Wait()
	for _, h := range hs {
		if res, err := wait(t, h); res.State != sched.Cancelled || !errors.Is(err, ErrClosed) {
			t.Fatal(res, err)
		}
	}
	if _, err := e.Submit(req("a", sched.Normal), ok); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if n := len(r.all()); n != 100 {
		t.Fatal("記録", n)
	}
}

func TestLateCrashEvent(t *testing.T) {
	e, f, _ := setup(t, nil)
	started := make(chan int, 4)
	release := make(chan struct{})
	h := submit(t, e, req("a", sched.Normal), block(started, release))
	recv(t, started)
	ev := Event{Model: "a", Kind: EventCrashed, Err: "落ちました"}
	f.mu.Lock()
	delete(f.loaded, "a")
	f.mu.Unlock()
	f.events <- ev
	recv(t, started)
	// 起動し直した後に届く、前のプロセスの知らせ
	f.events <- ev
	time.Sleep(20 * time.Millisecond)
	close(release)
	if res, err := wait(t, h); err != nil || res.State != sched.Done {
		t.Fatal(res, err)
	}
}

func TestUnloadFailure(t *testing.T) {
	e, f, _ := setup(t, nil, Options{UnloadRetryWait: time.Millisecond})
	wait(t, submit(t, e, req("a", sched.Normal), ok))
	f.mu.Lock()
	f.unloadErr["a"] = 1 << 20
	f.mu.Unlock()
	var hs []Handle
	for range 10 {
		hs = append(hs, submit(t, e, req("b", sched.Normal), ok))
	}
	for _, h := range hs {
		res, err := wait(t, h)
		var ee *EngineError
		if res.State != sched.Failed || !errors.As(err, &ee) {
			t.Fatal(res, err)
		}
	}
	f.mu.Lock()
	loads := f.loads["b"]
	f.mu.Unlock()
	if loads != 0 {
		t.Fatal("降ろせないのに読み込んだ", loads)
	}
	// 残っているモデルは使える
	if _, err := wait(t, submit(t, e, req("a", sched.Normal), ok)); err != nil {
		t.Fatal(err)
	}
	// 一時的な失敗は再試行で通る
	f.mu.Lock()
	f.unloadErr["a"] = 1
	f.mu.Unlock()
	if _, err := wait(t, submit(t, e, req("b", sched.Normal), ok)); err != nil {
		t.Fatal(err)
	}
}

func TestCloseIgnoringContext(t *testing.T) {
	e, f, r := setup(t, nil, Options{CloseTimeout: 50 * time.Millisecond})
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	h := submit(t, e, req("a", sched.Normal), func(context.Context, int, Backend, Control) (sched.Result, error) {
		close(started)
		<-release
		return sched.Result{}, nil
	})
	recv(t, started)
	done := make(chan struct{})
	go func() {
		e.Close()
		close(done)
	}()
	recv(t, done)
	if _, err := wait(t, h); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed || len(r.all()) != 1 {
		t.Fatal("Backend を閉じていないか、記録がない")
	}
}

type slowWriter struct {
	gate chan struct{}
	mu   sync.Mutex
	b    strings.Builder
}

func (w *slowWriter) Write(p []byte) (int, error) {
	<-w.gate
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
func (w *slowWriter) Close() error { return nil }

func TestFileRecorder(t *testing.T) {
	w := &slowWriter{gate: make(chan struct{})}
	r := newRecorder(w, 2)
	for range 10 {
		r.Write(Record{JobID: "x"})
	}
	if r.Dropped() < 7 {
		t.Fatal("捨てた件数", r.Dropped())
	}
	close(w.gate)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r.Write(Record{})
	if !strings.Contains(w.b.String(), `"dropped":`) {
		t.Fatal(w.b.String())
	}

	path := filepath.Join(t.TempDir(), "sub", "log.jsonl")
	fr, err := NewFileRecorder(path)
	if err != nil {
		t.Fatal(err)
	}
	fr.Write(Record{JobID: "1"})
	fr.Write(Record{JobID: "2"})
	if err := fr.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	if n := strings.Count(string(b), "\n"); n != 2 {
		t.Fatal(string(b))
	}
}
