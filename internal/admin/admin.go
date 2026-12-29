// Package admin は管理APIと管理画面を配る。
//
// 認証は持たない。代わりに、Host をこのPCの名前に限り(DNSリバインディング対策)、
// 書き込みは同じ画面からの application/json だけを受け付ける(CSRF対策)。
package admin

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/hostmon"
	"orcaport/internal/sched"
)

// Options は任意の設定。ゼロ値で使える。
type Options struct {
	API         API             // 拡張API。nil なら基本の経路だけ
	Sampler     Sampler         // GPUの状態。省略時は nvidia-smi を2秒ごと
	Heartbeat   time.Duration   // 接続維持の信号の間隔。省略時は10秒
	MinInterval time.Duration   // 状態を続けて送る最短間隔。省略時は300ミリ秒
	Done        <-chan struct{} // 閉じるとイベント配信を終える(サーバー終了時)
}

type server struct {
	e    core.Engine
	opts Options
}

type modelView struct {
	Name      string          `json:"name"`
	State     core.ModelState `json:"state"`
	LastError string          `json:"lastError,omitempty"`
}

// 画面が大文字の名前(Code, Detail)を参照している間は、両方の名前で出す。
type reasonView struct {
	Code      string `json:"code"`
	Detail    string `json:"detail"`
	OldCode   string `json:"Code"`
	OldDetail string `json:"Detail"`
}

func newReason(r *sched.Reason) *reasonView {
	if r == nil {
		return nil
	}
	return &reasonView{r.Code, r.Detail, r.Code, r.Detail}
}

type bundleView struct {
	sched.BundleView
	Reason          *reasonView `json:"reason,omitempty"`
	WhereReason     string      `json:"whereReason"`
	WhereReasonCode string      `json:"whereReasonCode,omitempty"`
}

type jobView struct {
	sched.JobView
	Reason *reasonView `json:"reason,omitempty"`
	Where  string      `json:"where"`
}

type snapshotView struct {
	sched.Snapshot
	Bundles []bundleView `json:"bundles"`
	Jobs    []jobView    `json:"jobs"`
}

func viewOf(s sched.Snapshot, a API) snapshotView {
	v := snapshotView{Snapshot: s, Bundles: []bundleView{}, Jobs: []jobView{}}
	for _, b := range s.Bundles {
		bv := bundleView{BundleView: b, Reason: newReason(b.Reason)}
		if a != nil {
			bv.WhereReason, bv.WhereReasonCode = a.WhereReason(b.ID)
		}
		v.Bundles = append(v.Bundles, bv)
	}
	for _, j := range s.Jobs {
		jv := jobView{JobView: j, Reason: newReason(j.Reason), Where: "local"}
		if a != nil {
			jv.Where = a.Where(j.Model)
		}
		v.Jobs = append(v.Jobs, jv)
	}
	return v
}

type stateView struct {
	Snapshot snapshotView `json:"snapshot"`
	Models   []modelView  `json:"models"`
	GPU      *GPU         `json:"gpu,omitempty"`
	Extra
	Viewer Viewer `json:"viewer"`
}

// New は /admin/api/ と /ui/ を扱うハンドラーを返す。assets の直下に index.html を置く。
func New(e core.Engine, assets fs.FS, opts Options) http.Handler {
	if opts.Sampler == nil {
		opts.Sampler = hostmon.NewSampler(2 * time.Second)
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = 10 * time.Second
	}
	if opts.MinInterval <= 0 {
		opts.MinInterval = 300 * time.Millisecond
	}
	s := &server{e: e, opts: opts}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/state", s.getState)
	mux.HandleFunc("GET /admin/api/events", s.events)
	mux.HandleFunc("POST /admin/api/bundles/{id}/priority", s.priority)
	mux.HandleFunc("POST /admin/api/bundles/{id}/hold", s.hold)
	mux.HandleFunc("POST /admin/api/bundles/{id}/move", s.move)
	mux.HandleFunc("POST /admin/api/bundles/{id}/preview", s.preview)
	mux.HandleFunc("POST /admin/api/bundles/{id}/cancel", s.cancelBundle)
	mux.HandleFunc("POST /admin/api/jobs/{id}/cancel", s.cancelJob)
	mux.HandleFunc("POST /admin/api/pause", s.pause)
	if opts.API != nil {
		s.routes(mux, opts.API)
		if setup, ok := opts.API.(SetupAPI); ok {
			s.setupRoutes(mux, setup)
		}
	}
	mux.Handle("GET /ui/", http.StripPrefix("/ui/", http.FileServerFS(assets)))
	return guard(mux)
}

func localHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("Cache-Control", "no-store")
		if !localHost(r.Host) {
			fail(w, http.StatusForbidden, "このPCからだけ使えます")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			origin := r.Header.Get("Origin")
			if (origin != "" && !strings.EqualFold(origin, "http://"+r.Host)) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				fail(w, http.StatusForbidden, "別のサイトからの操作は受け付けません")
				return
			}
			if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/json" {
				fail(w, http.StatusUnsupportedMediaType, "application/json で送ってください")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// 失敗の形は {"error":{"code","message","fields"}}。
func fail(w http.ResponseWriter, status int, msg string) {
	code := map[int]string{400: "invalid", 403: "forbidden", 404: "not_found", 409: "conflict", 413: "too_large",
		415: "unsupported_media_type", 503: "unavailable"}[status]
	if code == "" {
		code = "internal"
	}
	reply(w, status, map[string]*Error{"error": {Code: code, Message: msg}})
}

func engineFail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, sched.ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, sched.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, sched.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, core.ErrClosed):
		status = http.StatusServiceUnavailable
	}
	fail(w, status, err.Error())
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil || d.Decode(&struct{}{}) != io.EOF {
		fail(w, http.StatusBadRequest, "リクエストの内容を読めません")
		return false
	}
	return true
}

func (s *server) state(r *http.Request) stateView {
	v := stateView{Snapshot: viewOf(s.e.Snapshot(), s.opts.API), Models: []modelView{}, Viewer: viewer(r)}
	for _, m := range s.e.Models() {
		v.Models = append(v.Models, modelView{m.Spec.Name, m.State, m.LastError})
	}
	if s.opts.API != nil {
		v.Extra = s.opts.API.Extra()
	}
	return v
}

// done は操作の後の状態を返す。画面は次の通知を待たずに反映できる。
func (s *server) done(w http.ResponseWriter, r *http.Request, err error) {
	if err != nil {
		engineFail(w, err)
		return
	}
	reply(w, http.StatusOK, s.state(r))
}

func (s *server) getState(w http.ResponseWriter, r *http.Request) {
	v := s.state(r)
	var g GPU
	if st, ok := s.opts.Sampler.Latest(); ok {
		g = gpuOf(st)
	}
	v.GPU = &g
	reply(w, http.StatusOK, v)
}

// version は必須にする。0(確かめない)は画面からは使わない。
func needVersion(w http.ResponseWriter, v int64) bool {
	if v <= 0 {
		fail(w, http.StatusBadRequest, "version が必要です")
		return false
	}
	return true
}

func (s *server) priority(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Version int64           `json:"version"`
		Class   json.RawMessage `json:"class"` // 数値か "auto"
	}
	if !decode(w, r, &q) || !needVersion(w, q.Version) {
		return
	}
	if string(q.Class) == `"auto"` {
		s.done(w, r, s.e.ResetClass(q.Version, r.PathValue("id")))
		return
	}
	var c *sched.Class
	if json.Unmarshal(q.Class, &c) != nil || c == nil || *c < sched.Background || *c > sched.Urgent {
		fail(w, http.StatusBadRequest, "優先度の指定が正しくありません")
		return
	}
	s.done(w, r, s.e.SetClass(q.Version, r.PathValue("id"), *c))
}

func (s *server) hold(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Version int64 `json:"version"`
		Held    *bool `json:"held"`
	}
	if !decode(w, r, &q) || !needVersion(w, q.Version) {
		return
	}
	if q.Held == nil {
		fail(w, http.StatusBadRequest, "held が必要です")
		return
	}
	s.done(w, r, s.e.Hold(q.Version, r.PathValue("id"), *q.Held))
}

type moveRequest struct {
	Version int64  `json:"version"`
	Before  string `json:"before"`
	After   string `json:"after"`
	Top     bool   `json:"top"`
}

func (s *server) move(w http.ResponseWriter, r *http.Request) {
	var q moveRequest
	if !decode(w, r, &q) || !needVersion(w, q.Version) {
		return
	}
	s.done(w, r, s.e.Move(q.Version, sched.Move{BundleID: r.PathValue("id"), Before: q.Before, After: q.After, Top: q.Top}))
}

// preview は状態を変えないので version を確かめない。計算に使った版を返す。
func (s *server) preview(w http.ResponseWriter, r *http.Request) {
	var q moveRequest
	if !decode(w, r, &q) {
		return
	}
	impacts, err := s.e.PreviewMove(sched.Move{BundleID: r.PathValue("id"), Before: q.Before, After: q.After, Top: q.Top})
	if err != nil {
		engineFail(w, err)
		return
	}
	if impacts == nil {
		impacts = []sched.Impact{}
	}
	reply(w, http.StatusOK, map[string]any{"version": s.e.Snapshot().Version, "impacts": impacts})
}

func (s *server) cancelBundle(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Version int64 `json:"version"`
	}
	if !decode(w, r, &q) || !needVersion(w, q.Version) {
		return
	}
	s.done(w, r, s.e.CancelBundle(q.Version, r.PathValue("id")))
}

func (s *server) cancelJob(w http.ResponseWriter, r *http.Request) {
	var q struct{}
	if !decode(w, r, &q) {
		return
	}
	s.done(w, r, s.e.CancelJob(r.PathValue("id")))
}

func (s *server) pause(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Paused *bool `json:"paused"`
	}
	if !decode(w, r, &q) {
		return
	}
	if q.Paused == nil {
		fail(w, http.StatusBadRequest, "paused が必要です")
		return
	}
	s.e.Pause(*q.Paused)
	s.done(w, r, nil)
}
