package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// fakeEngine は仕事を実際に実行する簡易版。順番の制御は gate だけ。
type fakeEngine struct {
	core.Engine // 使わないメソッド
	be          core.Backend
	models      []core.ModelInfo

	mu      sync.Mutex
	n       int
	jobs    map[string]*fakeJob
	reqs    []sched.Request
	gate    chan struct{} // nil でなければ、閉じるまで待機させる
	loadErr error
}

type fakeJob struct {
	id          string
	cancel      context.CancelFunc
	abort       context.CancelCauseFunc // 実行中の attempt
	sent        bool
	preempted   bool
	progress    int
	restarts    int
	state       sched.JobState
	res         sched.Result
	err         error
	done        chan struct{}
	cancelCalls int
	closing     atomic.Bool // 取り消しではなく本体の終了として終わらせる
	e           *fakeEngine
}

func (e *fakeEngine) Models() []core.ModelInfo { return e.models }

func (e *fakeEngine) Submit(r sched.Request, run core.Exec) (core.Handle, error) {
	e.mu.Lock()
	e.n++
	ctx, cancel := context.WithCancel(context.Background())
	id := r.JobID
	if id == "" {
		id = fmt.Sprintf("j%d", e.n)
	}
	j := &fakeJob{id: id, cancel: cancel, state: sched.Waiting, done: make(chan struct{}), e: e}
	e.jobs[j.id] = j
	e.reqs = append(e.reqs, r)
	gate, loadErr := e.gate, e.loadErr
	e.mu.Unlock()

	go func() {
		defer close(j.done)
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
			}
		}
		for attempt := 0; ; attempt++ {
			var res sched.Result
			var err error
			actx, abort := context.WithCancelCause(ctx)
			e.mu.Lock()
			j.abort, j.preempted, j.state = abort, false, sched.Running
			e.mu.Unlock()
			switch {
			case ctx.Err() != nil:
				res, err = sched.Result{State: sched.Cancelled}, core.ErrCancelled
			case loadErr != nil:
				res, err = sched.Result{State: sched.Failed}, loadErr
			default:
				res, err = run(actx, attempt, e.be, j)
			}
			abort(nil)
			e.mu.Lock()
			if j.preempted && ctx.Err() == nil {
				j.restarts++
				j.state = sched.Waiting
				e.mu.Unlock()
				continue
			}
			if ctx.Err() != nil {
				res.State, err = sched.Cancelled, core.ErrCancelled
				if j.closing.Load() {
					err = core.ErrClosed
				}
			}
			j.res, j.err, j.state = res, err, res.State
			e.mu.Unlock()
			return
		}
	}()
	return j, nil
}

// preempt は割り込み。Sent 済みなら false。
func (e *fakeEngine) preempt(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	j := e.jobs[id]
	if j == nil || j.sent || j.abort == nil {
		return false
	}
	j.preempted = true
	j.abort(core.ErrPreempted)
	return true
}

func (e *fakeEngine) job(id string) *fakeJob {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.jobs[id]
}

func (e *fakeEngine) Job(id string) (sched.JobView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	j := e.jobs[id]
	if j == nil {
		return sched.JobView{}, false
	}
	v := sched.JobView{ID: id, BundleID: "b1", State: j.state, OutputTokens: j.progress, Restarts: j.restarts}
	if j.state == sched.Waiting {
		v.Reason = &sched.Reason{Code: "busy", Detail: "空きを待っています"}
	}
	return v, true
}

func (e *fakeEngine) Snapshot() sched.Snapshot {
	return sched.Snapshot{Bundles: []sched.BundleView{{ID: "b1", Label: "束", Total: 5, Done: 1, Waiting: 1}}}
}

func (j *fakeJob) ID() string { return j.id }
func (j *fakeJob) Wait(ctx context.Context) (sched.Result, error) {
	select {
	case <-j.done:
		return j.res, j.err
	case <-ctx.Done():
		return sched.Result{}, ctx.Err()
	}
}
func (j *fakeJob) Cancel() {
	j.e.mu.Lock()
	j.cancelCalls++
	j.e.mu.Unlock()
	j.cancel()
}
func (j *fakeJob) Progress(n int) {
	j.e.mu.Lock()
	defer j.e.mu.Unlock()
	j.progress = n
}
func (j *fakeJob) Sent() bool {
	j.e.mu.Lock()
	defer j.e.mu.Unlock()
	if j.preempted {
		return false
	}
	j.sent = true
	return true
}

type fakeBackend struct {
	core.Backend
	url string
}

func (b fakeBackend) Load(context.Context, string) (time.Duration, error) { return 0, nil }

func (b fakeBackend) Do(ctx context.Context, model, path string, h http.Header, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", b.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = h
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, &core.EngineError{Model: model, Reason: "モデルに接続できません", Err: err}
	}
	return res, nil
}

type upstreamReq struct {
	path string
	body []byte
}

type env struct {
	t    *testing.T
	e    *fakeEngine
	url  string
	mu   sync.Mutex
	got  []upstreamReq
	llm  http.HandlerFunc
	opts Options
}

func newEnv(t *testing.T, opts Options, llm http.HandlerFunc) *env {
	v := &env{t: t, llm: llm, opts: opts}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		v.mu.Lock()
		v.got = append(v.got, upstreamReq{r.URL.Path, body})
		h := v.llm
		v.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		h(w, r)
	}))
	v.e = &fakeEngine{be: fakeBackend{url: up.URL}, jobs: map[string]*fakeJob{}, models: []core.ModelInfo{
		{Spec: sched.ModelSpec{Name: "qwen", VRAMMB: 100}, Path: "none.gguf", SizeBytes: 123, CtxSize: 4096, State: core.ModelReady},
		{Spec: sched.ModelSpec{Name: "gemma:2b"}, State: core.ModelIdle},
	}}
	gw := httptest.NewServer(New(v.e, opts))
	v.url = gw.URL
	t.Cleanup(func() { gw.Close(); up.Close() })
	return v
}

func (v *env) last() upstreamReq {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.got) == 0 {
		v.t.Fatal("上流に届いていない")
	}
	return v.got[len(v.got)-1]
}

func (v *env) send(method, path, body string, header ...string) *http.Response {
	v.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	v.t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, method, v.url+path, bytes.NewReader([]byte(body)))
	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]
		} else {
			req.Header.Set(header[i], header[i+1])
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(func() { res.Body.Close() })
	return res
}

func (v *env) do(method, path, body string, header ...string) (int, string, http.Header) {
	v.t.Helper()
	res := v.send(method, path, body, header...)
	b, err := io.ReadAll(res.Body)
	if err != nil && !errors.Is(err, io.EOF) {
		v.t.Fatal(err)
	}
	return res.StatusCode, string(b), res.Header
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !f(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("時間切れ")
		}
	}
}
