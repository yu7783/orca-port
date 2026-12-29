package remote

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/auth"
	"orcaport/internal/core"
	"orcaport/internal/hostmon"
	"orcaport/internal/sched"
	"orcaport/internal/secret"
)

const host = "pc.tail1.ts.net"

type engine struct {
	core.Engine
	paused chan bool
}

func (engine) Snapshot() sched.Snapshot { return sched.Snapshot{Version: 1} }
func (engine) Models() []core.ModelInfo { return nil }
func (e engine) Pause(p bool)           { e.paused <- p }
func (engine) Subscribe() (<-chan struct{}, func()) {
	return make(chan struct{}), func() {}
}

func newAuth(t *testing.T) *auth.Auth {
	t.Helper()
	a, err := auth.New(auth.Options{Store: secret.NewMemory(), Dir: t.TempDir(), TrustLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func enroll(t *testing.T, a *auth.Auth, role auth.Role) (string, string) {
	t.Helper()
	tk, err := a.Register(a.IssueCode().Long, "phone", "x")
	if err != nil {
		t.Fatal(err)
	}
	d, err := a.Approve(tk.ID, role)
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.Poll(tk.ID, tk.PollToken)
	if err != nil {
		t.Fatal(err)
	}
	return d.ID, r.Key
}

func build(t *testing.T, o Options) http.Handler {
	t.Helper()
	if o.UI == nil {
		o.UI = o.AdminAPI
	}
	h, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// req は中継を通った要求(接続元はループバック)を作る。
func req(h http.Handler, method, path, key, body string, mod ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("X-Forwarded-Proto", "https")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, f := range mod {
		f(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// 許可した経路以外は、何を持っていても裏側に届かない。会話の本文を返す経路も無い。
func TestAllowList(t *testing.T) {
	a := newAuth(t)
	_, queue := enroll(t, a, auth.RoleQueue)
	reached := 0
	spy := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached++; io.WriteString(w, "BACKEND") })
	h := build(t, Options{Auth: a, AdminAPI: spy, Push: spy, Burst: 1000})
	paths := []string{
		"/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/models", "/v1/messages",
		"/api/chat", "/api/generate", "/api/tags", "/api/show", "/api/ps", "/api/version",
		"/orca/v1/jobs", "/orca/v1/jobs/1", "/orca/v1/jobs/1/result", "/orca/v1/bundles/1", "/orca/v1/gpu-leases",
		"/auth/admin/codes", "/auth/admin/pending", "/auth/admin/devices", "/auth/admin/log", "/auth/admin/revoke-all",
		"/auth/admin/pending/1/approve", "/auth/session", "/admin/api/settings", "/admin/api/", "/", "/push/other",
	}
	for _, p := range paths {
		for _, m := range []string{"GET", "POST", "PUT", "DELETE"} {
			for _, key := range []string{"", queue, a.LocalKey()} {
				w := req(h, m, p, key, "{}")
				if strings.Contains(w.Body.String(), "BACKEND") || (w.Code != 404 && w.Code != 405 && !(p == "/" && m == "GET" && w.Code == 302)) {
					t.Fatal(m, p, w.Code, w.Body)
				}
			}
		}
	}
	for _, p := range []string{"/ui/../v1/models", "/ui/%2e%2e/v1/models", "/admin/api/../../v1/models"} {
		if w := req(h, "GET", p, queue, ""); w.Code == 200 && !strings.HasPrefix(p, "/ui/%") {
			t.Fatal(p, w.Code)
		}
	}
	// 鍵が無ければ、ループバックからでも通らない(PC側は TrustLoopback でも)。
	reached = 0
	for _, p := range []string{"/admin/api/state", "/admin/api/events", "/push/key", "/auth/me"} {
		if w := req(h, "GET", p, "", "", func(r *http.Request) { r.Host = "127.0.0.1"; r.Header.Del("X-Forwarded-Proto") }); w.Code == 200 {
			t.Fatal(p)
		}
		if w := req(h, "GET", p, "", ""); w.Code != 401 {
			t.Fatal(p, w.Code)
		}
		if w := req(h, "GET", p, a.LocalKey(), ""); w.Code != 401 {
			t.Fatal("PCの鍵が通る", p, w.Code)
		}
	}
	if reached != 0 {
		t.Fatal(reached)
	}
}

func TestRealAdmin(t *testing.T) {
	a := newAuth(t)
	_, view := enroll(t, a, auth.RoleView)
	_, queue := enroll(t, a, auth.RoleQueue)
	e := engine{paused: make(chan bool, 1)}
	assets := fs.FS(fstest.MapFS{"index.html": {Data: []byte("<title>ui</title>")}})
	h := build(t, Options{Auth: a, AdminAPI: admin.New(e, assets, admin.Options{
		Sampler: noGPU{},
	})})
	if w := req(h, "GET", "/ui/", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "ui") {
		t.Fatal(w.Code, w.Body)
	}
	w := req(h, "GET", "/admin/api/state", view, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "snapshot") {
		t.Fatal(w.Code, w.Body)
	}
	for k, v := range map[string]string{
		"X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Strict-Transport-Security": "max-age=31536000",
	} {
		if w.Header().Get(k) != v {
			t.Fatal(k, w.Header())
		}
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal(w.Header())
	}
	if w := req(h, "GET", "/ui/", "", "", func(r *http.Request) { r.Header.Del("X-Forwarded-Proto") }); w.Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("http で HSTS")
	}
	origin := func(r *http.Request) { r.Header.Set("Origin", "https://"+host) }
	cookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "orcaport_key", Value: queue}) }
	body := `{"paused":true}`
	if w := req(h, "POST", "/admin/api/pause", view, body, origin); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := req(h, "POST", "/admin/api/pause", "", body, cookie); w.Code != 403 {
		t.Fatal("Origin無し", w.Code)
	}
	if w := req(h, "POST", "/admin/api/pause", "", body, cookie, func(r *http.Request) { r.Header.Set("Origin", "https://evil.ts.net") }); w.Code != 403 {
		t.Fatal("別サイト", w.Code)
	}
	if w := req(h, "POST", "/admin/api/pause", "", body, cookie, origin); w.Code != 200 || !<-e.paused {
		t.Fatal(w.Code, w.Body)
	}
	if w := req(h, "POST", "/admin/api/pause", queue, body, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }); w.Code != 415 {
		t.Fatal(w.Code)
	}
	if w := req(h, "GET", "/ui/", "", "", func(r *http.Request) { r.Host = "evil.example" }); w.Code != 421 {
		t.Fatal(w.Code)
	}
	strict := build(t, Options{Auth: a, AdminAPI: http.NotFoundHandler(), AllowedHosts: []string{"other.example"}})
	if w := req(strict, "GET", "/ui/", "", ""); w.Code != 421 {
		t.Fatal(w.Code)
	}
}

func TestStreamCutOnRevoke(t *testing.T) {
	a := newAuth(t)
	id, key := enroll(t, a, auth.RoleView)
	e := engine{paused: make(chan bool, 1)}
	h := build(t, Options{
		Auth: a, Recheck: 20 * time.Millisecond, PerDevice: 1, AllowedHosts: []string{"127.0.0.1"},
		AdminAPI: admin.New(e, fstest.MapFS{}, admin.Options{Sampler: noGPU{}}),
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	open := func() *http.Response {
		r, _ := http.NewRequest("GET", srv.URL+"/admin/api/events", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		res, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := open()
	defer res.Body.Close()
	br := bufio.NewReader(res.Body)
	if line, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(line, "event: state") {
		t.Fatal(res.StatusCode, line, err)
	}
	second := open()
	second.Body.Close()
	if second.StatusCode != 429 {
		t.Fatal(second.StatusCode)
	}
	if err := a.Revoke(id); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { io.Copy(io.Discard, br); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("切れない")
	}
}

func TestLimits(t *testing.T) {
	a := newAuth(t)
	_, key := enroll(t, a, auth.RoleView)
	now := time.Now()
	block, entered := make(chan struct{}), make(chan struct{})
	h := build(t, Options{Auth: a, Burst: 3, MaxConcurrent: 1, MaxResponse: 10, Now: func() time.Time { return now },
		AdminAPI: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("block") {
				entered <- struct{}{}
				<-block
				return
			}
			if _, err := w.Write(make([]byte, 11)); err == nil {
				t.Error("大きい応答が通った")
			}
		})})
	from := func(ip string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("X-Forwarded-For", ip) }
	}
	req(h, "GET", "/admin/api/state", key, "", from("100.0.0.1"))
	done := make(chan struct{})
	go func() { req(h, "GET", "/admin/api/state?block", key, "", from("100.0.0.2")); close(done) }()
	<-entered
	if w := req(h, "GET", "/admin/api/state", key, "", from("100.0.0.3")); w.Code != 503 {
		t.Fatal(w.Code)
	}
	close(block)
	<-done
	for range 3 {
		req(h, "GET", "/ui/x", "", "", from("100.0.0.4"))
	}
	if w := req(h, "GET", "/ui/x", "", "", from("100.0.0.4")); w.Code != 429 {
		t.Fatal(w.Code)
	}
}

func TestTailscale(t *testing.T) {
	run := func(out string, err error) Runner {
		return func(context.Context, ...string) ([]byte, error) { return []byte(out), err }
	}
	ctx := context.Background()
	if s, err := TailscaleStatus(ctx, run("", exec.ErrNotFound)); err != nil || s.Installed {
		t.Fatal(s, err)
	}
	s, err := TailscaleStatus(ctx, run(`{"BackendState":"Running","Self":{"DNSName":"pc.t.ts.net."},"CertDomains":["pc.t.ts.net"]}`, nil))
	if err != nil || !s.LoggedIn || s.Name != "pc.t.ts.net" || s.URL != "https://pc.t.ts.net" {
		t.Fatal(s, err)
	}
	s, _ = TailscaleStatus(ctx, run(`{"BackendState":"NeedsLogin"}`, errors.New("exit 1")))
	if !s.Installed || s.LoggedIn || s.URL != "" {
		t.Fatal(s)
	}
	if _, err := TailscaleStatus(ctx, run("garbage", nil)); err == nil {
		t.Fatal("壊れた出力")
	}
	on, _, off := ServeCommands(DefaultPort)
	if on != "tailscale serve --bg --https=443 localhost:18101" || off != on+" off" {
		t.Fatal(on, off)
	}
}

type noGPU struct{}

func (noGPU) Latest() (hostmon.Stats, bool)             { return hostmon.Stats{}, false }
func (noGPU) Subscribe() (<-chan hostmon.Stats, func()) { return nil, func() {} }
