package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

var errClientGone = errors.New("アプリが切断しました")

// stream はアプリへの応答。実行側のゴルーチンと維持信号が同じ応答に書くため排他する。
type stream struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	ctype     string // 逐次表示の Content-Type
	committed bool   // 状態コードを送った
	closed    bool   // ハンドラーが戻った。以後は書けない
	last      time.Time
}

func (s *stream) write(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(b)
}

func (s *stream) writeLocked(b []byte) error {
	if s.closed {
		return errClientGone
	}
	if !s.committed {
		s.committed = true
		s.w.Header().Set("Content-Type", s.ctype)
		s.w.Header().Set("Cache-Control", "no-cache")
		s.w.WriteHeader(http.StatusOK)
	}
	s.last = time.Now()
	if _, err := s.w.Write(b); err != nil {
		return errClientGone
	}
	if err := http.NewResponseController(s.w).Flush(); err != nil {
		return errClientGone
	}
	return nil
}

// beat は前の書き込みから時間が空いていれば維持信号を送る。
func (s *stream) beat(b []byte, interval time.Duration) error {
	// 書き込み中なら接続は生きているので待たない。待つと切断の監視が止まる。
	if !s.mu.TryLock() {
		return nil
	}
	defer s.mu.Unlock()
	if time.Since(s.last) < interval {
		return nil
	}
	return s.writeLocked(b)
}

func (s *stream) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// send は仕事の出力を書く。最初の1回の直前に Control.Sent を呼ぶ。
// 維持信号はここを通らないので、信号の後でも割り込みとやり直しができる。
type sender struct {
	out  *stream
	ctl  core.Control
	sent bool
}

func (s *sender) send(b []byte) error {
	if !s.sent {
		if !s.ctl.Sent() {
			return core.ErrPreempted
		}
		s.sent = true
	}
	return s.out.write(b)
}

// failed は実行の失敗を Result にする。ctx の取り消し(割り込み・取り消し)は失敗と数えない。
func failed(ctx context.Context, res sched.Result, err error) (sched.Result, error) {
	switch {
	case ctx.Err() != nil:
		res.State, err = sched.Cancelled, context.Cause(ctx)
	case errors.Is(err, errClientGone):
		res.State = sched.Cancelled
	case errors.Is(err, core.ErrPreempted):
		res.State = sched.Cancelled
	default:
		res.State, res.Err = sched.Failed, err.Error()
	}
	return res, err
}

// jobExtra は仕事に添える情報。
type jobExtra struct {
	reason string // 自動で選んだ理由
	sample []byte // お試し比較のために控えてよい本文
	queued func() // 順番待ちに積んだ直後に呼ぶ
}

// jobFailure は仕事の失敗。gone ならアプリが切断していて何も書けない。
type jobFailure struct {
	gone   bool
	status int // 受付の失敗
	msg    string
	up     *upstreamError
	err    error
}

// serve は仕事を積んで終わりまで待つ。beat が nil でなければ、待つ間に維持信号を送る。
// 逐次表示なしの応答は1つのJSONなので途中に何も送れない。長く待つと、
// アプリ側の時間切れで切断されることがある(その場合は仕事を取り消す)。
//
// ok=false なら応答は済んでいる(エラーを返したか、切断された)。
// out は成功時だけ使い、呼び出し側は残りを書いてから out.close を呼ぶ。
func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, s style, req sched.Request, beat []byte, out *stream, exec core.Exec, extra ...jobExtra) (ok bool) {
	f := g.await(r, req, beat, out, exec, extra...)
	if f != nil {
		g.report(w, s, out, f)
	}
	return f == nil
}

func (g *Gateway) report(w http.ResponseWriter, s style, out *stream, f *jobFailure) {
	switch {
	case f.gone:
	case f.status != 0:
		out.mu.Lock()
		committed := out.committed
		out.mu.Unlock()
		if committed {
			g.writeFailure(s, out, nil, errors.New(f.msg))
		} else {
			writeError(w, s, f.status, f.msg)
		}
	default:
		g.writeFailure(s, out, f.up, f.err)
	}
}

// await は serve の本体。失敗を書かずに返すので、呼び出し側が代わりの応答を返せる。
func (g *Gateway) await(r *http.Request, req sched.Request, beat []byte, out *stream, exec core.Exec, extra ...jobExtra) *jobFailure {
	if g.remote(req.Model) && !g.policy(req.App, req.BundleKey).AllowExternal {
		return &jobFailure{status: http.StatusForbidden, msg: deniedMessage(req.App, req.Model)}
	}
	exec = g.guard(req.App, req.BundleKey, req.Model, exec)
	// 上流の失敗は core が包み直しても状態コードを失わないよう、ここで覚えておく。
	var mu sync.Mutex
	var upErr *upstreamError
	// 実行側が書き始める前に起点を決める。
	out.mu.Lock()
	out.last = time.Now()
	out.mu.Unlock()
	h, err := g.e.Submit(req, func(ctx context.Context, attempt int, be core.Backend, ctl core.Control) (sched.Result, error) {
		res, err := exec(ctx, attempt, be, ctl)
		mu.Lock()
		upErr = nil
		errors.As(err, &upErr)
		mu.Unlock()
		return res, err
	})
	if err != nil {
		status, msg := g.submitError(err, req.Model)
		return &jobFailure{status: status, msg: msg}
	}
	for _, x := range extra {
		if x.queued != nil {
			x.queued()
		}
		if x.reason == "" && (x.sample == nil || g.opts.Samples <= 0) {
			continue
		}
		view, _ := g.e.Job(h.ID())
		if x.reason != "" {
			where := "local"
			if g.remote(req.Model) {
				where = "cloud"
			}
			g.record(RouteInfo{JobID: h.ID(), BundleID: view.BundleID, App: req.App, Model: req.Model, Where: where, Reason: x.reason, Time: g.opts.Now()})
		}
		if x.sample != nil {
			g.keepSample(view.BundleID, req, x.sample)
		}
	}

	done := make(chan error, 1)
	go func() {
		_, err := h.Wait(context.Background())
		done <- err
	}()
	var tick <-chan time.Time
	if beat != nil {
		t := time.NewTicker(max(g.opts.Heartbeat/4, time.Millisecond))
		defer t.Stop()
		tick = t.C
	}
	gone := func() *jobFailure {
		h.Cancel()
		out.close()
		return &jobFailure{gone: true}
	}
	for {
		select {
		case <-r.Context().Done():
			return gone()
		case <-tick:
			if out.beat(beat, g.opts.Heartbeat) != nil {
				return gone()
			}
		case err := <-done:
			if r.Context().Err() != nil {
				return gone()
			}
			if err == nil {
				return nil
			}
			mu.Lock()
			up := upErr
			mu.Unlock()
			return &jobFailure{up: up, err: err}
		}
	}
}

// escalated は上位でやり直す印を付ける。応答を始めた後は note を流れに書く。
func (s *stream) escalated(name, value string, note []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.committed {
		s.w.Header().Set(name, value)
	} else if note != nil {
		s.writeLocked(note)
	}
}

func (g *Gateway) submitError(err error, model string) (int, string) {
	switch {
	case errors.Is(err, sched.ErrModel):
		return http.StatusNotFound, g.unknownModel(model)
	default:
		return http.StatusServiceUnavailable, "受け付けられません: " + err.Error()
	}
}

func failureStatus(err error) int {
	if errors.Is(err, core.ErrCancelled) || errors.Is(err, core.ErrClosed) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

// writeFailure は失敗を返す。維持信号などで200を送った後は、流れの中にエラーを書く。
func (g *Gateway) writeFailure(s style, out *stream, up *upstreamError, err error) {
	out.mu.Lock()
	defer out.mu.Unlock()
	defer func() { out.closed = true }()
	status, msg := failureStatus(err), err.Error()
	if up != nil {
		status, msg = up.status, up.message()
	}
	if !out.committed {
		if up != nil && s == styleOpenAI && up.body != nil {
			up.captured.write(out.w)
			return
		}
		writeError(out.w, s, status, msg)
		return
	}
	line := errorBody(s, status, msg)
	if strings.HasPrefix(out.ctype, "text/event-stream") {
		line = append(append([]byte("data: "), line...), '\n', '\n')
	} else {
		line = append(line, '\n')
	}
	out.writeLocked(line)
}
