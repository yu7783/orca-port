package core

import (
	"context"
	"fmt"
	"sync"
	"time"

	"orcaport/internal/sched"
)

// Options は Engine の調整値。ゼロ値は既定値を使う。
type Options struct {
	Now       func() time.Time // 時計。タイマーの長さもこの時計との差で決める
	Retain    time.Duration    // 終了した仕事を引ける時間
	RetainMax int              // 終了した仕事を覚えておく件数

	UnloadTimeout   time.Duration // 降ろし1回の上限。既定30秒
	UnloadRetryWait time.Duration // 降ろしに失敗してから次に試すまで。既定1秒
	CloseTimeout    time.Duration // Close が実行の終了を待つ上限。既定10秒
}

const (
	defaultRetain    = 10 * time.Minute
	defaultRetainMax = 1000

	defaultUnloadTimeout   = 30 * time.Second
	defaultUnloadRetryWait = time.Second
	defaultCloseTimeout    = 10 * time.Second
	unloadTries            = 3
)

type engine struct {
	be   Backend
	rec  Recorder
	opts Options

	ctx    context.Context // 読み込み・降ろし・実行の親
	stop   context.CancelCauseFunc
	wg     sync.WaitGroup
	closed bool // mu で守る

	closeOnce sync.Once
	closeErr  error

	mu      sync.Mutex // 以下と s への呼び出しをすべて守る
	s       sched.Scheduler
	policy  sched.PolicyKind
	live    map[string]*job
	old     map[string]retained
	oldIDs  []string // 終了順
	models  map[string]*modelState
	unloads []*ticket // 終わっていないかもしれない降ろし
	subs    map[chan struct{}]struct{}
	timer   *time.Timer
	seq     int64
	prefix  string
}

type retained struct {
	view sched.JobView
	at   time.Time
}

type job struct {
	e   *engine
	id  string
	req sched.Request
	run Exec

	view    sched.JobView // 投入時の写し。sched から消えた後の控え
	arrived time.Time
	ahead   int // 到着時に先に待っていた件数

	cur       *attempt // 実行中(後始末中を含む)。nil なら待機中
	cancelled bool
	retried   bool // クラッシュのやり直しを使った
	execs     int  // Exec を呼んだ回数
	restarts  int
	started   time.Time
	firstSent time.Time
	output    int

	done   chan struct{}
	result sched.Result
	err    error
}

// New は s と be をまとめた Engine を返す。以後 s に直接触れてはならない。
// be と rec の Close は Engine.Close が行う。rec が nil なら記録しない。
func New(s sched.Scheduler, be Backend, rec Recorder, opts Options) Engine {
	if rec == nil {
		rec = NopRecorder{}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Retain <= 0 {
		opts.Retain = defaultRetain
	}
	if opts.RetainMax <= 0 {
		opts.RetainMax = defaultRetainMax
	}
	if opts.UnloadTimeout <= 0 {
		opts.UnloadTimeout = defaultUnloadTimeout
	}
	if opts.UnloadRetryWait <= 0 {
		opts.UnloadRetryWait = defaultUnloadRetryWait
	}
	if opts.CloseTimeout <= 0 {
		opts.CloseTimeout = defaultCloseTimeout
	}
	ctx, stop := context.WithCancelCause(context.Background())
	e := &engine{
		be: be, rec: rec, opts: opts, ctx: ctx, stop: stop, s: s,
		live:   map[string]*job{},
		old:    map[string]retained{},
		models: map[string]*modelState{},
		subs:   map[chan struct{}]struct{}{},
		prefix: fmt.Sprintf("j%x", time.Now().UnixNano()),
	}
	e.policy = s.Snapshot(e.now()).Policy
	if ch := be.Events(); ch != nil {
		e.wg.Add(1)
		go e.watch(ch)
	}
	return e
}

func (e *engine) now() time.Time { return e.opts.Now() }

// pump は ActWait が返るまで Next を回す。mu を持って呼ぶ。
func (e *engine) pump() {
	defer e.notify()
	if e.closed {
		return
	}
	for {
		now := e.now()
		switch a := e.s.Next(now); a.Kind {
		case sched.ActStart:
			e.start(now, a)
		case sched.ActUnload:
			for _, name := range a.Unload {
				e.unload(name)
			}
			e.prunePending()
		case sched.ActPreempt:
			// Sent も同じ排他の中なので、ここで決まれば以後の Sent は false になる
			if j := e.live[a.JobID]; j != nil && j.cur != nil {
				j.cur.preempted = true
				if !a.Gated {
					j.restarts++
				}
				j.output = 0
				j.cur.cancel(ErrPreempted)
			}
		default:
			e.arm(now, a.WakeAt)
			return
		}
	}
}

func (e *engine) arm(now, at time.Time) {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	if at.IsZero() {
		return
	}
	e.timer = time.AfterFunc(max(at.Sub(now), time.Millisecond), func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.pump()
	})
}

func (e *engine) notify() {
	for ch := range e.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (e *engine) Submit(r sched.Request, run Exec) (Handle, error) {
	if run == nil {
		return nil, fmt.Errorf("実行内容がありません")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, ErrClosed
	}
	if r.JobID == "" {
		e.seq++
		r.JobID = fmt.Sprintf("%s-%d", e.prefix, e.seq)
	}
	ahead := 0
	for _, j := range e.live {
		if j.cur == nil || j.cur.preempted {
			ahead++
		}
	}
	now := e.now()
	view, err := e.s.Submit(now, r)
	if err != nil {
		return nil, err
	}
	j := &job{e: e, id: r.JobID, req: r, run: run, view: view, arrived: now, ahead: ahead, done: make(chan struct{})}
	e.live[j.id] = j
	e.pump()
	return j, nil
}

func (j *job) ID() string { return j.id }

func (j *job) Wait(ctx context.Context) (sched.Result, error) {
	select {
	case <-j.done:
		return j.result, j.err
	default:
	}
	select {
	case <-j.done:
		return j.result, j.err
	case <-ctx.Done():
		return sched.Result{}, ctx.Err()
	}
}

func (j *job) Cancel() {
	e := j.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.live[j.id] != j || j.cancelled {
		return
	}
	e.cancelLocked(j)
	e.pump()
}

// cancelLocked は生きている仕事を取り消す。
func (e *engine) cancelLocked(j *job) {
	switch {
	case j.cur == nil:
		views := e.views()
		e.s.CancelJob(e.now(), j.id)
		e.finalize(j, views, sched.Result{State: sched.Cancelled}, ErrCancelled)
	case j.cur.preempted:
		// 枠は Exec が戻ってから Released で返す。待ち行列からは今抜く
		j.cancelled = true
		e.s.CancelJob(e.now(), j.id)
	default:
		j.cancelled = true
		j.cur.cancel(ErrCancelled)
	}
}

func (e *engine) CancelJob(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	j := e.live[id]
	if j == nil {
		return sched.ErrNotFound
	}
	if !j.cancelled {
		e.cancelLocked(j)
		e.pump()
	}
	return nil
}

func (e *engine) CancelBundle(version int64, bundleID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrClosed
	}
	now := e.now()
	// 消える前の写しが要る
	views := e.views()
	running, err := e.s.CancelBundle(now, version, bundleID)
	if err != nil {
		return err
	}
	for _, id := range running {
		if j := e.live[id]; j != nil && j.cur != nil && !j.cancelled {
			j.cancelled = true
			j.cur.cancel(ErrCancelled)
		}
	}
	for _, j := range e.live {
		if j.view.BundleID != bundleID {
			continue
		}
		switch {
		case j.cur == nil:
			e.finalize(j, views, sched.Result{State: sched.Cancelled}, ErrCancelled)
		case j.cur.preempted:
			j.cancelled = true
		}
	}
	e.pump()
	return nil
}

// op は sched の操作を排他の中で行い、続けて次の動作を決める。
func (e *engine) op(f func(now time.Time) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrClosed
	}
	if err := f(e.now()); err != nil {
		return err
	}
	e.pump()
	return nil
}

func (e *engine) SetClass(version int64, bundleID string, c sched.Class) error {
	return e.op(func(now time.Time) error { return e.s.SetClass(now, version, bundleID, c) })
}

func (e *engine) ResetClass(version int64, bundleID string) error {
	return e.op(func(now time.Time) error { return e.s.ResetClass(now, version, bundleID) })
}

func (e *engine) SetGate(g sched.Gate) {
	e.op(func(now time.Time) error { e.s.SetGate(now, g); return nil })
}

func (e *engine) Hold(version int64, bundleID string, held bool) error {
	return e.op(func(now time.Time) error { return e.s.Hold(now, version, bundleID, held) })
}

func (e *engine) Move(version int64, m sched.Move) error {
	return e.op(func(now time.Time) error { return e.s.MoveBundle(now, version, m) })
}

func (e *engine) PreviewMove(m sched.Move) ([]sched.Impact, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.s.PreviewMove(e.now(), m)
}

func (e *engine) Pause(paused bool) {
	e.op(func(now time.Time) error { e.s.Pause(now, paused); return nil })
}

func (e *engine) Snapshot() sched.Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.s.Snapshot(e.now())
}

func (e *engine) Models() []ModelInfo { return e.be.Models() }

func (e *engine) views() map[string]sched.JobView {
	snap := e.s.Snapshot(e.now())
	m := make(map[string]sched.JobView, len(snap.Jobs))
	for _, v := range snap.Jobs {
		m[v.ID] = v
	}
	return m
}

func (e *engine) Job(id string) (sched.JobView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if j := e.live[id]; j != nil {
		if v, ok := e.views()[id]; ok {
			return v, true
		}
		v := j.view
		v.State, v.Reason = sched.Cancelled, nil
		return v, true
	}
	e.prune(e.now())
	r, ok := e.old[id]
	return r.view, ok
}

func (e *engine) prune(now time.Time) {
	for len(e.oldIDs) > 0 {
		id := e.oldIDs[0]
		if len(e.oldIDs) <= e.opts.RetainMax && now.Sub(e.old[id].at) <= e.opts.Retain {
			return
		}
		delete(e.old, id)
		e.oldIDs = e.oldIDs[1:]
	}
}

// finalize は仕事を最終状態にする。views は sched から消える前の写し。
func (e *engine) finalize(j *job, views map[string]sched.JobView, res sched.Result, err error) {
	now := e.now()
	v, ok := views[j.id]
	if !ok {
		v = j.view
	}
	v.State, v.Reason = res.State, nil
	v.OutputTokens = max(res.OutputTokens, j.output)
	v.Restarts = j.restarts
	if !j.started.IsZero() {
		t := j.started
		v.Started = &t
	}
	delete(e.live, j.id)
	if _, dup := e.old[j.id]; !dup {
		e.oldIDs = append(e.oldIDs, j.id)
	}
	e.old[j.id] = retained{view: v, at: now}
	e.prune(now)

	rec := Record{
		Time: now, JobID: j.id, App: j.req.App, Model: j.req.Model, Policy: string(e.policy),
		Class: v.Class, State: res.State, Stream: j.req.Stream,
		PromptTokens: res.PromptTokens, OutputTokens: v.OutputTokens,
		FirstSentMs: -1, TotalMs: now.Sub(j.arrived).Milliseconds(),
		Restarts: j.restarts, WaitingAtArr: j.ahead,
	}
	if rec.PromptTokens == 0 {
		rec.PromptTokens = j.req.PromptTokens
	}
	if !j.started.IsZero() {
		rec.QueueMs = j.started.Sub(j.arrived).Milliseconds()
	} else {
		rec.QueueMs = rec.TotalMs
	}
	if !j.firstSent.IsZero() {
		rec.FirstSentMs = j.firstSent.Sub(j.arrived).Milliseconds()
	}
	if err != nil {
		rec.Err = recordReason(res, err)
	}
	e.rec.Write(rec)

	j.result, j.err = res, err
	j.run = nil
	close(j.done)
}

func (e *engine) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	e.mu.Lock()
	e.subs[ch] = struct{}{}
	e.mu.Unlock()
	return ch, func() {
		e.mu.Lock()
		delete(e.subs, ch)
		e.mu.Unlock()
	}
}

// Close は待機中と実行中をすべて取り消し、ゴルーチンの終了を CloseTimeout まで
// 待ってから Backend と Recorder を閉じる。時間内に戻らない Exec は置き去りにする。
func (e *engine) Close() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		if e.timer != nil {
			e.timer.Stop()
		}
		e.stop(ErrClosed)
		views := e.views()
		for _, j := range e.live {
			switch {
			case j.cur == nil:
				e.s.CancelJob(e.now(), j.id)
				e.finalize(j, views, sched.Result{State: sched.Cancelled}, ErrClosed)
			case j.cur.preempted:
				e.s.CancelJob(e.now(), j.id)
			}
		}
		e.notify()
		e.mu.Unlock()

		stopped := make(chan struct{})
		go func() {
			e.wg.Wait()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(e.opts.CloseTimeout):
			e.abandon()
		}
		e.closeErr = e.be.Close()
		if err := e.rec.Close(); e.closeErr == nil {
			e.closeErr = err
		}
	})
	return e.closeErr
}

// abandon は戻らない実行を待たずに終わらせ、Wait している側を解放する。
func (e *engine) abandon() {
	e.mu.Lock()
	defer e.mu.Unlock()
	views := e.views()
	for _, j := range e.live {
		reason := ErrClosed
		if j.cancelled {
			reason = ErrCancelled
		}
		j.cur = nil
		e.finalize(j, views, sched.Result{State: sched.Cancelled}, reason)
	}
}
