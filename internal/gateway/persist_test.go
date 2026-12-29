package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"orcaport/internal/core"
	"orcaport/internal/sched"
	"orcaport/internal/store"
)

// opEngine は束の操作を記録し、束の状態を差し替えられる。
type opEngine struct {
	*fakeEngine
	bundle  atomic.Pointer[sched.BundleView]
	changed chan struct{}
	ops     []string
}

func (e *opEngine) Subscribe() (<-chan struct{}, func()) { return e.changed, func() {} }
func (e *opEngine) Snapshot() sched.Snapshot {
	var s sched.Snapshot
	if b := e.bundle.Load(); b != nil {
		s.Bundles = []sched.BundleView{*b}
	}
	return s
}
func (e *opEngine) Pause(p bool) {
	e.ops = append(e.ops, map[bool]string{true: "pause", false: "resume"}[p])
}
func (e *opEngine) Hold(_ int64, id string, _ bool) error {
	e.ops = append(e.ops, "hold "+id)
	return nil
}
func (e *opEngine) SetClass(_ int64, id string, c sched.Class) error {
	if c == sched.Interactive {
		e.ops = append(e.ops, "interactive "+id)
	}
	return nil
}

type boot struct {
	*env
	gw *Gateway
	op *opEngine
	st *store.Store
}

// start は保存先を開いて起動し直した状態を作る。
func start(t *testing.T, dir string, llm http.HandlerFunc, gated bool) boot {
	t.Helper()
	st, err := store.Open(store.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	v := newEnv(t, Options{}, llm)
	if gated {
		v.e.gate = make(chan struct{})
	}
	op := &opEngine{fakeEngine: v.e, changed: make(chan struct{}, 1)}
	g := New(op, Options{Store: st})
	srv := httptest.NewServer(g)
	v.url = srv.URL
	t.Cleanup(func() {
		srv.Close()
		for _, j := range v.e.allJobs() {
			j.cancel()
		}
		g.Close()
		st.Close()
	})
	return boot{v, g, op, st}
}

func (e *fakeEngine) allJobs() []*fakeJob {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*fakeJob
	for _, j := range e.jobs {
		out = append(out, j)
	}
	return out
}

const persistSubmit = `{"app":"novel","idempotencyKey":"k1","bundle":{"id":"c1","label":"章"},"priority":"background","request":{"model":"qwen","messages":[{"role":"user","content":"本文"}]}}`

func submit(t *testing.T, b boot, body string) string {
	t.Helper()
	code, got, _ := b.do("POST", "/orca/v1/jobs", body)
	var v struct {
		ID         string
		Persistent bool
	}
	json.Unmarshal([]byte(got), &v)
	if code != 202 || v.Persistent != b.st.Persistent() {
		t.Fatal(code, got)
	}
	return v.ID
}

func TestRecover(t *testing.T) {
	answer := reply(200, `{"choices":[{"message":{"content":"答"}}]}`)
	hang := func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for _, phase := range []string{"受付直後", "実行中", "完了直後", "本体の終了"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			llm := http.HandlerFunc(answer)
			if phase == "実行中" || phase == "本体の終了" {
				llm = hang
			}
			a := start(t, dir, llm, phase == "受付直後")
			if !a.st.Persistent() {
				t.Skip("このOSでは保存できない")
			}
			id := submit(t, a, persistSubmit)
			state := func(want store.State) {
				waitFor(t, func() bool { j, ok := a.st.Get(id); return ok && j.State == want })
			}
			switch phase {
			case "実行中":
				state(store.Running)
			case "完了直後":
				state(store.Done)
			case "本体の終了":
				state(store.Running)
				// core.Close と同じく、実行中の仕事が ErrClosed で終わる
				j := a.e.allJobs()[0]
				j.closing.Store(true)
				j.cancel()
				state(store.Accepted)
			}
			a.st.Close() // これ以降は何も保存されない

			b := start(t, dir, answer, false)
			n, err := b.gw.Recover()
			want := 1
			if phase == "完了直後" {
				want = 0
			}
			if err != nil || n != want {
				t.Fatal(n, err)
			}
			waitFor(t, func() bool { j, _ := b.st.Get(id); return j.State == store.Done })
			code, body, _ := b.do("GET", "/orca/v1/jobs/"+id+"/result", "")
			if code != 200 || !strings.Contains(body, "答") {
				t.Fatal(code, body)
			}
			if want == 1 {
				r := b.e.reqs[0]
				if r.BundleKey != "c1" || r.BundleLabel != "章" || r.App != "novel" || r.Class == nil || *r.Class != sched.Background {
					t.Errorf("%+v", r)
				}
				if !strings.Contains(string(b.last().body), "本文") {
					t.Error("本文")
				}
			}
			// 再起動後も冪等キーが効く
			if got := submit(t, b, persistSubmit); got != id {
				t.Error("別の仕事ができた", got)
			}
			if code, _, _ := b.do("POST", "/orca/v1/jobs", strings.Replace(persistSubmit, "本文", "違う", 1)); code != 409 {
				t.Error(code)
			}
		})
	}
}

// クラウドへ送った仕事は、本体が止まっても自動では送り直さない(二重課金を防ぐ)。
func TestRecoverDoesNotResendCloud(t *testing.T) {
	dir := t.TempDir()
	a := start(t, dir, nil, true)
	if !a.st.Persistent() {
		t.Skip("このOSでは保存できない")
	}
	for _, id := range []string{"sent", "waiting", "closed"} {
		if err := a.st.Accept(store.NewJob{ID: id, App: "novel", Params: []byte(`{"model":"cloudm"}`), Request: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	a.st.Start("sent")
	a.st.Close()

	b := start(t, dir, nil, true)
	b.e.models = append(b.e.models, core.ModelInfo{Spec: sched.ModelSpec{Name: "cloudm", Slots: 4, Remote: true}})
	n, err := b.gw.Recover()
	if err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if j, _ := b.st.Get("sent"); j.State != store.Failed || !strings.Contains(j.Error, "二重") {
		t.Fatal(j)
	}
	// 実行中に本体を閉じた場合も同じ。まだ送っていない仕事は次の起動で続ける
	b.st.Start("closed")
	for _, j := range b.e.allJobs() {
		j.closing.Store(true)
		j.cancel()
	}
	waitFor(t, func() bool { j, _ := b.st.Get("closed"); return j.State == store.Failed })
	if j, _ := b.st.Get("waiting"); j.State != store.Accepted {
		t.Fatal(j)
	}
}

func TestBundleStateAndCancel(t *testing.T) {
	dir := t.TempDir()
	a := start(t, dir, nil, true)
	if !a.st.Persistent() {
		t.Skip("このOSでは保存できない")
	}
	id := submit(t, a, persistSubmit)
	other := submit(t, a, strings.Replace(persistSubmit, "k1", "k2", 1))
	a.op.bundle.Store(&sched.BundleView{ID: "b1", Held: true, Class: sched.Interactive, Source: sched.ByUser, Waiting: 2})
	a.op.changed <- struct{}{}
	waitFor(t, func() bool {
		b := a.st.Bundles()
		return len(b) == 1 && b[0].Held && b[0].Priority == "interactive"
	})
	// 利用者の取消は保存され、再開しない
	if _, body, _ := a.do("DELETE", "/orca/v1/jobs/"+other, ""); !strings.Contains(body, "cancelled") {
		t.Fatal(body)
	}
	a.st.Close()

	b := start(t, dir, reply(200, `{}`), true)
	b.op.bundle.Store(&sched.BundleView{ID: "b1", Waiting: 1})
	if n, err := b.gw.Recover(); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if !slices.Equal(b.op.ops, []string{"pause", "interactive b1", "hold b1", "resume"}) {
		t.Error(b.op.ops)
	}
	if j, _ := b.st.Get(other); j.State != store.Cancelled {
		t.Error(j.State)
	}
	if j, _ := b.st.Get(id); j.State != store.Accepted {
		t.Error(j.State)
	}
}

func TestAcceptFailure(t *testing.T) {
	a := start(t, t.TempDir(), nil, true)
	a.st.Close()
	code, body, _ := a.do("POST", "/orca/v1/jobs", persistSubmit)
	if code != 503 || !strings.Contains(body, "保存できない") || len(a.e.reqs) != 0 {
		t.Fatal(code, body)
	}
}

var _ core.Engine = (*opEngine)(nil)
