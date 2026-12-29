package lease

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// Options は受け口の調整値。ゼロ値で使える。
type Options struct {
	DefaultTTL time.Duration // 既定30秒
	Retain     time.Duration // 終わった許可を引ける時間。既定10分
	MaxActive  int           // 同時に受け付ける件数。既定256

	unit time.Duration // テストで秒を縮める
}

const (
	minTTLSec, maxTTLSec = 5, 300
	maxWaitSec           = 30
	maxEnded             = 1000
)

const (
	stateWaiting  = "waiting"
	stateGranted  = "granted"
	stateReleased = "released"
	stateExpired  = "expired"
)

type lease struct {
	id  string
	h   core.Handle
	ttl time.Duration

	// 以下は server.mu で守る
	state    string
	errText  string
	done     int // アプリが報告した完了件数
	ctl      core.Control
	lastSeen time.Time
	pollers  int
	timer    *time.Timer
	release  chan struct{} // 閉じると枠を返す
	freed    bool
	changed  chan struct{} // 状態が変わるたびに閉じて作り直す
	ended    time.Time     // 仕事が終わった時刻
}

type server struct {
	e    core.Engine
	opts Options

	mu     sync.Mutex
	leases map[string]*lease
}

// Handler は順番待ちの受け口。
type Handler struct {
	http.Handler
	s *server
}

// Close は、利用者が取り消して返却を待っている枠を返す。Engine.Close の前に呼ぶ。
func (h *Handler) Close() error {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	for _, l := range h.s.leases {
		if l.state == stateReleased {
			h.s.free(l)
		}
	}
	return nil
}

// New は /orca/v1/gpu-leases を扱うハンドラーを返す。e は Hide していないものを渡す。
func New(e core.Engine, opts Options) *Handler {
	if opts.unit <= 0 {
		opts.unit = time.Second
	}
	if opts.DefaultTTL <= 0 {
		opts.DefaultTTL = 30 * opts.unit
	}
	if opts.Retain <= 0 {
		opts.Retain = 10 * time.Minute
	}
	if opts.MaxActive <= 0 {
		opts.MaxActive = 256
	}
	s := &server{e: e, opts: opts, leases: map[string]*lease{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /orca/v1/gpu-leases", s.create)
	mux.HandleFunc("GET /orca/v1/gpu-leases/{id}", s.get)
	mux.HandleFunc("POST /orca/v1/gpu-leases/{id}/heartbeat", s.heartbeat)
	mux.HandleFunc("DELETE /orca/v1/gpu-leases/{id}", s.delete)
	return &Handler{guard(mux), s}
}

// guard は gateway と同じ方針。
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !localHost(r.Host) {
			fail(w, http.StatusForbidden, "このホスト名では利用できません")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" {
				u, err := url.Parse(o)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !localHost(u.Host) {
					fail(w, http.StatusForbidden, "別のサイトからの書き込みは受け付けません")
					return
				}
				if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); r.Method != http.MethodDelete && t != "application/json" {
					fail(w, http.StatusUnsupportedMediaType, "Content-Type は application/json にしてください")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func localHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	return strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"error": map[string]any{"message": msg, "code": status}})
}

// decode は本文を読む。empty なら本文なしを許す。
func decode(w http.ResponseWriter, r *http.Request, v any, empty bool) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	err := d.Decode(v)
	if empty && errors.Is(err, io.EOF) {
		return true
	}
	if err != nil {
		fail(w, http.StatusBadRequest, "本文を読めません: "+err.Error())
		return false
	}
	return true
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var q struct {
		App      string `json:"app"`
		Label    string `json:"label"`
		Priority string `json:"priority"`
		TTL      *int   `json:"ttlSeconds"`
		Bundle   struct {
			ID    string `json:"id"`
			Label string `json:"label"`
			Total int    `json:"total"`
		} `json:"bundle"`
	}
	if !decode(w, r, &q, false) {
		return
	}
	if strings.TrimSpace(q.App) == "" {
		fail(w, http.StatusBadRequest, "app がありません")
		return
	}
	if q.Bundle.Total < 0 {
		fail(w, http.StatusBadRequest, "bundle.total は0以上で指定してください")
		return
	}
	req := sched.Request{App: q.App, Model: Model, BundleKey: q.Bundle.ID, BundleLabel: q.Bundle.Label, BundleTotal: q.Bundle.Total}
	if req.BundleLabel == "" {
		req.BundleLabel = q.Label
	}
	if q.Priority != "" {
		c, ok := map[string]sched.Class{"background": sched.Background, "normal": sched.Normal, "interactive": sched.Interactive}[q.Priority]
		if !ok {
			fail(w, http.StatusBadRequest, "priority は background / normal / interactive のいずれかです")
			return
		}
		req.Class = &c
	}
	ttl := s.opts.DefaultTTL
	if q.TTL != nil {
		if *q.TTL < minTTLSec || *q.TTL > maxTTLSec {
			fail(w, http.StatusBadRequest, "ttlSeconds は5から300で指定してください")
			return
		}
		ttl = time.Duration(*q.TTL) * s.opts.unit
	}

	l := &lease{ttl: ttl, state: stateWaiting, release: make(chan struct{}), changed: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sweep() >= s.opts.MaxActive {
		fail(w, http.StatusTooManyRequests, "順番待ちが多すぎます")
		return
	}
	// Exec は s.mu を取るので、登録が済むまで先へ進まない
	h, err := s.e.Submit(req, s.hold(l))
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, core.ErrClosed) {
			status = http.StatusServiceUnavailable
		}
		fail(w, status, err.Error())
		return
	}
	l.h, l.id, l.lastSeen = h, h.ID(), time.Now()
	l.timer = time.AfterFunc(ttl, func() { s.check(l) })
	s.leases[l.id] = l
	go s.follow(l)
	reply(w, http.StatusAccepted, map[string]string{"id": l.id, "state": stateWaiting})
}

// hold は順番が来ている間、枠を持ち続ける実行。
func (s *server) hold(l *lease) core.Exec {
	return func(ctx context.Context, _ int, _ core.Backend, ctl core.Control) (sched.Result, error) {
		// 許可を出した後は割り込ませない
		if !ctl.Sent() {
			return sched.Result{}, context.Cause(ctx)
		}
		s.mu.Lock()
		l.ctl = ctl
		if l.state == stateWaiting {
			s.setState(l, stateGranted)
		}
		s.mu.Unlock()
		select {
		case <-l.release:
		case <-ctx.Done():
			if errors.Is(context.Cause(ctx), core.ErrClosed) {
				return sched.Result{}, core.ErrClosed
			}
			// 利用者の取り消し。アプリはまだGPUを使っているので、次の heartbeat で
			// 知らせ、返却か期限切れを待ってから枠を空ける
			s.mu.Lock()
			if l.state == stateGranted {
				l.errText = "利用者が取り消しました。GPUの利用を止めて返却してください"
				s.setState(l, stateReleased)
			}
			s.mu.Unlock()
			<-l.release
		}
		return sched.Result{}, nil
	}
}

func (s *server) setState(l *lease, state string) {
	l.state = state
	close(l.changed)
	l.changed = make(chan struct{})
}

// free は枠を返す。待機中なら呼び出し側が Cancel する。mu を持って呼ぶ。
func (s *server) free(l *lease) {
	if !l.freed {
		l.freed = true
		close(l.release)
	}
}

// follow は仕事の終わりを許可の状態に反映する。
func (s *server) follow(l *lease) {
	_, err := l.h.Wait(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	l.ended = time.Now()
	l.timer.Stop()
	s.free(l)
	if l.state == stateWaiting || l.state == stateGranted {
		if err != nil {
			l.errText = err.Error()
		}
		s.setState(l, stateReleased)
	}
}

// check は期限を確かめる。
func (s *server) check(l *lease) {
	s.mu.Lock()
	if !l.ended.IsZero() || l.freed {
		s.mu.Unlock()
		return
	}
	left := l.ttl - time.Since(l.lastSeen)
	if l.pollers > 0 {
		left = l.ttl
	}
	if left > 0 {
		l.timer.Reset(left)
		s.mu.Unlock()
		return
	}
	s.end(l, stateExpired)
}

// end はアプリか期限の都合で終わらせる。mu を持って呼び、放して戻る。
func (s *server) end(l *lease, state string) {
	if l.state == stateWaiting || l.state == stateGranted {
		s.setState(l, state)
	}
	granted := l.ctl != nil
	s.free(l)
	s.mu.Unlock()
	if !granted {
		l.h.Cancel()
	}
}

// sweep は古い記録を捨て、残っている件数を返す。mu を持って呼ぶ。
func (s *server) sweep() (active int) {
	var ended []*lease
	for id, l := range s.leases {
		switch {
		case l.ended.IsZero():
			active++
		case time.Since(l.ended) > s.opts.Retain:
			delete(s.leases, id)
		default:
			ended = append(ended, l)
		}
	}
	if len(ended) > maxEnded {
		slices.SortFunc(ended, func(a, b *lease) int { return a.ended.Compare(b.ended) })
		for _, l := range ended[:len(ended)-maxEnded] {
			delete(s.leases, l.id)
		}
	}
	return active
}

// find は mu を取ったまま返す。見つからなければ放して404を返す。
func (s *server) find(w http.ResponseWriter, r *http.Request) *lease {
	s.mu.Lock()
	l := s.leases[r.PathValue("id")]
	if l == nil {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, "許可が見つかりません")
	}
	return l
}

type view struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	Done   int    `json:"done,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (l *lease) view() view { return view{ID: l.id, State: l.state, Done: l.done, Error: l.errText} }

func (s *server) write(w http.ResponseWriter, status int, v view) {
	if v.State == stateWaiting {
		if j, ok := s.e.Job(v.ID); ok && j.Reason != nil {
			v.Reason = j.Reason.Detail
		}
	}
	reply(w, status, v)
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	wait := 0
	if q := r.URL.Query().Get("wait"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, "wait は0以上の秒数で指定してください")
			return
		}
		wait = min(n, maxWaitSec)
	}
	l := s.find(w, r)
	if l == nil {
		return
	}
	// 終わった許可は延長しない。取り消し後に問い合わせ続けても枠は期限で空く
	if l.state == stateWaiting || l.state == stateGranted {
		l.lastSeen = time.Now()
	}
	if l.state == stateWaiting && wait > 0 {
		changed := l.changed
		l.pollers++
		s.mu.Unlock()
		t := time.NewTimer(time.Duration(wait) * s.opts.unit)
		select {
		case <-changed:
		case <-t.C:
		case <-r.Context().Done():
		}
		t.Stop()
		s.mu.Lock()
		l.pollers--
		if l.state == stateWaiting || l.state == stateGranted {
			l.lastSeen = time.Now()
		}
	}
	v := l.view()
	s.mu.Unlock()
	s.write(w, http.StatusOK, v)
}

func (s *server) heartbeat(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Done *int `json:"done"`
	}
	if !decode(w, r, &q, true) {
		return
	}
	if q.Done != nil && *q.Done < 0 {
		fail(w, http.StatusBadRequest, "done は0以上で指定してください")
		return
	}
	l := s.find(w, r)
	if l == nil {
		return
	}
	// 終わった許可は延長しない
	if l.state != stateWaiting && l.state != stateGranted {
		v := l.view()
		s.mu.Unlock()
		s.write(w, http.StatusGone, v)
		return
	}
	l.lastSeen = time.Now()
	if q.Done != nil {
		l.done = *q.Done
	}
	v, ctl := l.view(), l.ctl
	s.mu.Unlock()
	if ctl != nil && q.Done != nil {
		ctl.Progress(*q.Done)
	}
	s.write(w, http.StatusOK, v)
}

func (s *server) delete(w http.ResponseWriter, r *http.Request) {
	l := s.find(w, r)
	if l == nil {
		return
	}
	id := l.id
	s.end(l, stateReleased)
	s.mu.Lock()
	v := l.view()
	s.mu.Unlock()
	v.ID = id
	s.write(w, http.StatusOK, v)
}
