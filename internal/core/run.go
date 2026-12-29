package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"orcaport/internal/sched"
)

// attempt は1回分の実行。Control でもあるので、古い回の呼び出しは無視できる。
type attempt struct {
	j      *job
	model  string
	ctx    context.Context
	cancel context.CancelCauseFunc

	barrier   []*ticket // 読み込みの前に終わっている必要がある降ろし
	unloadSeq int       // 開始を決めた時点の、このモデルの降ろし回数

	remote    bool // クラウド。読み込みも降ろし待ちもしない
	preempted bool
	sent      bool
	executing bool
	crash     *EngineError
}

type modelState struct {
	starts     int // このモデルで開始を決めた回数
	unloadSeq  int
	lastUnload *ticket
	loading    *flight // 読み込み中。重なった要求はこれに相乗りする
	resident   bool    // プロセスが載っている(可能性がある)
}

type ticket struct {
	done chan struct{}
	err  error // done の後に読む。降ろせなかった理由
}

type flight struct {
	done chan struct{}
	err  error
}

type jobIDKey struct{}

// JobID は Exec に渡った ctx の仕事の番号を返す。
func JobID(ctx context.Context) string {
	id, _ := ctx.Value(jobIDKey{}).(string)
	return id
}

var errPanic = errors.New("実行中に内部エラーが起きました")

func (e *engine) model(name string) *modelState {
	m := e.models[name]
	if m == nil {
		m = &modelState{}
		e.models[name] = m
	}
	return m
}

// start は ActStart を実行に移す。mu を持って呼ぶ。
func (e *engine) start(now time.Time, a sched.Action) {
	j := e.live[a.JobID]
	if j == nil || j.cur != nil {
		return
	}
	for _, name := range a.Unload {
		e.unload(name)
	}
	e.prunePending()

	m := e.model(a.Model)
	m.starts++
	j.started = now
	var barrier []*ticket
	if !a.Remote {
		barrier = append(barrier, e.unloads...)
	}
	j.cur = e.newAttempt(j, a.Model, barrier)
	j.cur.remote = a.Remote
	e.wg.Add(1)
	go e.runJob(j, j.cur)
}

// prunePending は終わった降ろしを一覧から除く。mu を持って呼ぶ。
func (e *engine) prunePending() {
	pending := e.unloads[:0]
	for _, t := range e.unloads {
		select {
		case <-t.done:
		default:
			pending = append(pending, t)
		}
	}
	clear(e.unloads[len(pending):])
	e.unloads = pending
}

func (e *engine) newAttempt(j *job, model string, barrier []*ticket) *attempt {
	ctx, cancel := context.WithCancelCause(context.WithValue(e.ctx, jobIDKey{}, j.id))
	return &attempt{j: j, model: model, ctx: ctx, cancel: cancel, barrier: barrier, unloadSeq: e.model(model).unloadSeq}
}

// unload は降ろしを裏で始める。仕事が取り消されても最後まで行う。
func (e *engine) unload(name string) {
	m := e.model(name)
	m.unloadSeq++
	prev, load, starts := m.lastUnload, m.loading, m.starts
	t := &ticket{done: make(chan struct{})}
	m.lastUnload = t
	e.unloads = append(e.unloads, t)
	e.wg.Add(1)
	seq := m.unloadSeq
	go func() {
		defer e.wg.Done()
		if prev != nil {
			<-prev.done
		}
		if load != nil {
			<-load.done
		}
		err := e.tryUnload(name)

		e.mu.Lock()
		defer e.mu.Unlock()
		if err == nil {
			m.resident = false
		} else {
			t.err = &EngineError{Model: name, Reason: fmt.Sprintf("モデル %q を降ろせないため、読み込みを中止しました: %v", name, err), Err: err}
		}
		close(t.done)
		if e.closed || m.unloadSeq != seq {
			return
		}
		switch {
		case err != nil:
			// 降りていないので、VRAMを使っていると sched に戻す
			e.s.ModelLoaded(e.now(), name, 0)
		case m.starts == starts:
			// 後から同じモデルの開始が決まっていれば、sched の見込みを上書きしない
			e.s.ModelUnloaded(e.now(), name)
		}
		e.pump()
	}()
}

// tryUnload は間隔を空けて数回試す。
func (e *engine) tryUnload(name string) (err error) {
	for i := range unloadTries {
		if i > 0 {
			select {
			case <-time.After(e.opts.UnloadRetryWait):
			case <-e.ctx.Done():
				return err
			}
		}
		ctx, cancel := context.WithTimeout(e.ctx, e.opts.UnloadTimeout)
		err = e.be.Unload(ctx, name)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}

// load はモデルを読み込む。重なった呼び出しは1回にまとめる。
// 読み込み自体は他の仕事も待つため、この回の取り消しでは止めない。
func (e *engine) load(a *attempt) error {
	if a.remote {
		return context.Cause(a.ctx)
	}
	for _, t := range a.barrier {
		select {
		case <-t.done:
		case <-a.ctx.Done():
			return context.Cause(a.ctx)
		}
	}
	e.mu.Lock()
	m := e.model(a.model)
	// 降ろせなかったモデルがある間は、新たに載せない
	for _, t := range a.barrier {
		if t.err != nil && !m.resident {
			e.mu.Unlock()
			return t.err
		}
	}
	// 開始後に降ろしが決まるのは、この仕事が用済みになった場合だけ
	if a.ctx.Err() != nil || m.unloadSeq != a.unloadSeq {
		e.mu.Unlock()
		return cmp.Or(context.Cause(a.ctx), ErrCancelled)
	}
	f := m.loading
	if f == nil {
		f = &flight{done: make(chan struct{})}
		m.loading = f
		e.wg.Add(1)
		go e.fly(m, a.model, f, m.unloadSeq)
	}
	e.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-a.ctx.Done():
		return context.Cause(a.ctx)
	}
}

func (e *engine) fly(m *modelState, name string, f *flight, seq int) {
	defer e.wg.Done()
	took, err := e.be.Load(e.ctx, name)

	e.mu.Lock()
	defer e.mu.Unlock()
	f.err = err
	m.loading = nil
	m.resident = err == nil
	close(f.done)
	if e.closed || m.unloadSeq != seq {
		return
	}
	if err == nil {
		e.s.ModelLoaded(e.now(), name, took)
	} else {
		e.s.ModelUnloaded(e.now(), name)
	}
	e.pump()
}

func (e *engine) runJob(j *job, a *attempt) {
	defer e.wg.Done()
	for a != nil {
		var res sched.Result
		ran := false
		err := e.load(a)
		loadFailed := err != nil && a.ctx.Err() == nil
		if err == nil {
			e.mu.Lock()
			n := j.execs
			if a.ctx.Err() == nil {
				ran, a.executing = true, true
				j.execs++
			}
			run := j.run
			e.mu.Unlock()
			if ran {
				res, err = e.exec(run, a, n)
			}
		}
		e.mu.Lock()
		next := e.settle(j, a, res, err, ran, loadFailed)
		e.mu.Unlock()
		a.cancel(nil)
		a = next
	}
}

func (e *engine) exec(run Exec, a *attempt, n int) (res sched.Result, err error) {
	defer func() {
		// panic の値には会話の内容が混じりうるので捨てる
		if recover() != nil {
			res, err = sched.Result{}, errPanic
		}
	}()
	return run(a.ctx, n, e.be, a)
}

// settle は Exec が戻った後の始末。やり直す場合は次の回を返す。mu を持って呼ぶ。
func (e *engine) settle(j *job, a *attempt, res sched.Result, err error, ran, loadFailed bool) *attempt {
	a.executing = false
	if e.live[j.id] != j {
		return nil // Close が待ちきれずに終わらせた
	}
	now := e.now()
	// stopped は取り消し・終了の理由。どちらでもなければ nil
	var stopped error
	switch {
	case j.cancelled:
		stopped = ErrCancelled
	case e.closed:
		stopped = ErrClosed
	}

	if a.preempted {
		j.cur = nil
		e.s.Released(now, j.id)
		if stopped != nil {
			// 取り消しと割り込みが重なると、待ち行列に残るので抜く
			views := e.views()
			e.s.CancelJob(now, j.id)
			e.finalize(j, views, sched.Result{State: sched.Cancelled}, stopped)
		}
		e.pump()
		return nil
	}
	if stopped != nil {
		res.State, res.Err = sched.Cancelled, ""
		e.finish(j, res, stopped)
		return nil
	}

	var engineErr *EngineError
	crashed := a.crash != nil && !a.sent
	if crashed {
		err = a.crash
	}
	// Do が切断に気づくのは EventCrashed より先のことがある
	// クラウドは、届いて課金された後に切れたのかを区別できないので、自動では送り直さない
	if ran && !a.sent && !a.remote && !j.retried && (crashed || errors.As(err, &engineErr)) {
		j.retried = true
		j.restarts++
		j.output = 0
		j.cur = e.newAttempt(j, a.model, a.barrier)
		j.cur.remote = a.remote
		e.pump()
		return j.cur
	}

	switch {
	case errors.Is(err, errPanic):
		res = sched.Result{State: sched.Failed, Err: errPanic.Error()}
	case loadFailed:
		if m := e.model(a.model); !m.resident && m.loading == nil {
			e.s.ModelUnloaded(now, a.model)
		}
		if !errors.As(err, &engineErr) {
			err = &EngineError{Model: a.model, Reason: fmt.Sprintf("モデルを読み込めませんでした: %v", err), Err: err}
		}
		res = sched.Result{State: sched.Failed, Err: err.Error()}
	case err != nil:
		if errors.Is(err, ErrCancelled) {
			res.State = sched.Cancelled
		} else {
			res.State = sched.Failed
			if res.Err == "" {
				res.Err = err.Error()
			}
		}
	case res.State == sched.Failed:
		if res.Err == "" {
			res.Err = "実行に失敗しました"
		}
		err = errors.New(res.Err)
	case res.State == sched.Cancelled:
		err = ErrCancelled
	default:
		res.State = sched.Done
	}
	e.finish(j, res, err)
	return nil
}

// finish は実行中の仕事を sched と core の両方で終える。
func (e *engine) finish(j *job, res sched.Result, err error) {
	views := e.views()
	e.s.Finish(e.now(), j.id, res)
	j.cur = nil
	e.finalize(j, views, res, err)
	e.pump()
}

// recordReason は記録に残す理由。任意のエラー文は会話の本文を含みうるので使わない。
func recordReason(res sched.Result, err error) string {
	var ee *EngineError
	switch {
	case errors.As(err, &ee):
		return ee.Reason
	case errors.Is(err, ErrClosed):
		return ErrClosed.Error()
	case errors.Is(err, errPanic):
		return errPanic.Error()
	case res.State == sched.Cancelled:
		return ErrCancelled.Error()
	}
	return "実行に失敗しました"
}

func (a *attempt) Progress(outputTokens int) {
	e := a.j.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if a.j.cur != a || a.preempted {
		return
	}
	a.j.output = max(a.j.output, outputTokens)
	e.s.Progress(e.now(), a.j.id, outputTokens, a.sent)
	e.notify()
}

func (a *attempt) Sent() bool {
	e := a.j.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if a.j.cur != a || a.preempted {
		return false
	}
	if a.sent {
		return true
	}
	if a.ctx.Err() != nil {
		return false
	}
	a.sent = true
	now := e.now()
	if a.j.firstSent.IsZero() {
		a.j.firstSent = now
	}
	e.s.Progress(now, a.j.id, a.j.output, true)
	e.notify()
	return true
}

// watch は Backend の知らせを受ける。
func (e *engine) watch(ch <-chan Event) {
	defer e.wg.Done()
	for {
		select {
		case <-e.ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			e.crashed(ev)
		}
	}
}

func (e *engine) crashed(ev Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || (ev.Kind != EventCrashed && ev.Kind != EventFailed) {
		return
	}
	m := e.model(ev.Model)
	if m.loading != nil || e.running(ev.Model) {
		// 起動し直した後に届いた、前のプロセスの知らせ。
		// 前のプロセスで実行中の回は、接続の切断で失敗してやり直しになる
		return
	}
	m.resident = false
	e.s.ModelUnloaded(e.now(), ev.Model)
	reason := ev.Err
	if reason == "" {
		reason = "推論エンジンが予期せず終了しました"
	}
	for _, j := range e.live {
		a := j.cur
		// 送り始めた仕事は接続の切断で自然に失敗させる
		if a == nil || a.model != ev.Model || !a.executing || a.sent || a.preempted {
			continue
		}
		a.crash = &EngineError{Model: ev.Model, Reason: reason, Tail: ev.Tail}
		a.cancel(a.crash)
	}
	e.pump()
}

// running は Backend から見てモデルが起動中か起動済みかを返す。mu を持って呼ぶ
// (間に読み込みが始まらないようにするため)。
func (e *engine) running(model string) bool {
	for _, info := range e.be.Models() {
		if info.Spec.Name == model {
			return info.State == ModelReady || info.State == ModelLoading
		}
	}
	return false
}
