package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"orcaport/internal/secret"
)

type clock struct{ ns atomic.Int64 }

func (c *clock) now() time.Time      { return time.Unix(1_800_000_000, 0).Add(time.Duration(c.ns.Load())) }
func (c *clock) add(d time.Duration) { c.ns.Add(int64(d)) }

type env struct {
	*Auth
	c     *clock
	store *secret.Memory
	dir   string
}

func setup(t *testing.T, mod ...func(*Options)) env {
	t.Helper()
	e := env{c: &clock{}, store: secret.NewMemory(), dir: t.TempDir()}
	o := Options{Store: e.store, Dir: e.dir, Now: e.c.now}
	for _, f := range mod {
		f(&o)
	}
	a, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	e.Auth = a
	return e
}

func (e env) enroll(t *testing.T, role Role) (Device, string) {
	t.Helper()
	tk, err := e.Register(e.IssueCode().Long, "phone", "10.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Approve(tk.ID, role); err != nil {
		t.Fatal(err)
	}
	r, err := e.Poll(tk.ID, tk.PollToken)
	if err != nil || r.Status != "approved" || r.Key == "" {
		t.Fatal(r.Status, err)
	}
	return *r.Device, r.Key
}

func TestPairingExpiryAndReuse(t *testing.T) {
	e := setup(t)
	c := e.IssueCode()
	e.c.add(codeTTL)
	if _, err := e.Register(c.Long, "a", "s1"); !errors.Is(err, ErrCode) {
		t.Fatal("期限切れ", err)
	}
	old := e.IssueCode()
	c = e.IssueCode()
	if _, err := e.Register(old.Long, "a", "s1"); !errors.Is(err, ErrCode) {
		t.Fatal("古いコード", err)
	}
	tk, err := e.Register(strings.ToLower(c.Short), "a", "s1")
	if err != nil {
		t.Fatal("短い形式", err)
	}
	for _, code := range []string{c.Short, c.Long} {
		if _, err := e.Register(code, "b", "s1"); !errors.Is(err, ErrCode) {
			t.Fatal("使い回し", err)
		}
	}
	if r, _ := e.Poll(tk.ID, tk.PollToken); r.Status != "pending" || r.Key != "" {
		t.Fatal(r)
	}
	if _, err := e.Poll(tk.ID, "wrong"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := e.Approve(tk.ID, RoleAdmin); !errors.Is(err, ErrRole) {
		t.Fatal("adminを付けた", err)
	}
	e.c.add(approvalTTL)
	if _, err := e.Approve(tk.ID, RoleView); !errors.Is(err, ErrNotFound) {
		t.Fatal("期限切れの承認", err)
	}

	tk, _ = e.Register(e.IssueCode().Long, "b", "s1")
	if err := e.Reject(tk.ID); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.Poll(tk.ID, tk.PollToken); r.Status != "rejected" {
		t.Fatal(r)
	}
	if _, err := e.Approve(tk.ID, RoleView); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}

	// 鍵は使い始めるまで再取得でき、使った後と期限後は取れない。
	tk, _ = e.Register(e.IssueCode().Long, "c", "s1")
	e.Approve(tk.ID, RoleView)
	a, _ := e.Poll(tk.ID, tk.PollToken)
	b, _ := e.Poll(tk.ID, tk.PollToken)
	if a.Key == "" || a.Key != b.Key {
		t.Fatal("再取得")
	}
	if w := e.call(t, "GET", "/auth/me", "", bearer(a.Key)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, err := e.Poll(tk.ID, tk.PollToken); !errors.Is(err, ErrNotFound) {
		t.Fatal("使用後の再取得", err)
	}
	tk, _ = e.Register(e.IssueCode().Long, "d", "s1")
	e.Approve(tk.ID, RoleView)
	e.c.add(deliverTTL)
	if _, err := e.Poll(tk.ID, tk.PollToken); !errors.Is(err, ErrNotFound) {
		t.Fatal("受け渡しの期限", err)
	}
	for _, bad := range []string{"", " ", "a\nb", "a\u202eb", strings.Repeat("あ", 41)} {
		if _, err := e.Register(e.IssueCode().Long, bad, "s1"); !errors.Is(err, ErrName) {
			t.Fatalf("%q %v", bad, err)
		}
	}
}

func TestBruteForce(t *testing.T) {
	e := setup(t)
	c := e.IssueCode()
	// 送信元を変えても、短い形式は5回の間違いで使えなくなる。
	for i := range shortTries {
		if _, err := e.Register("ZZZZ-ZZZ"+string(rune('0'+i)), "x", fmt.Sprint("s", i)); !errors.Is(err, ErrCode) {
			t.Fatal(err)
		}
	}
	if _, err := e.Register(c.Short, "x", "new"); !errors.Is(err, ErrCode) {
		t.Fatal("短い形式が生きている", err)
	}
	if _, err := e.Register(c.Long, "x", "new"); err != nil {
		t.Fatal(err)
	}

	for range failPerPeer {
		e.Register("bad", "x", "evil")
	}
	c = e.IssueCode()
	if _, err := e.Register(c.Long, "x", "evil"); !errors.Is(err, ErrLimited) {
		t.Fatal("送信元の制限", err)
	}
	for i := range failGlobal {
		e.Register("bad", "x", fmt.Sprint("g", i))
	}
	if _, err := e.Register(c.Short, "x", "other"); !errors.Is(err, ErrLimited) {
		t.Fatal("全体の制限", err)
	}
	if _, err := e.Register(c.Long, "x", "other"); err != nil {
		t.Fatal("正しい長いコードは通す", err)
	}
	e.c.add(failWindow)
	if _, err := e.Register(e.IssueCode().Short, "x", "evil"); err != nil {
		t.Fatal("時間が経てば解ける", err)
	}
	for i := range maxPeers * 3 {
		e.limit.fail(fmt.Sprint("p", i), e.c.now())
	}
	if len(e.limit.peers) > maxPeers {
		t.Fatal("増え続ける", len(e.limit.peers))
	}
}

func TestKeyBruteForceHTTP(t *testing.T) {
	e := setup(t)
	_, key := e.enroll(t, RoleView)
	from := func(ip string) func(*http.Request) {
		return func(r *http.Request) { r.RemoteAddr = ip + ":1" }
	}
	for range failPerPeer {
		if w := e.call(t, "GET", "/auth/me", "", bearer("op1.device.x.1.y"), from("10.9.9.9")); w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	if w := e.call(t, "GET", "/auth/me", "", bearer(key), from("10.9.9.9")); w.Code != 429 {
		t.Fatal(w.Code)
	}
	for i := range failGlobal {
		e.call(t, "GET", "/auth/me", "", bearer("bad"), from(fmt.Sprintf("10.1.0.%d", i)))
	}
	if w := e.call(t, "GET", "/auth/me", "", bearer("bad"), from("10.2.0.1")); w.Code != 429 {
		t.Fatal(w.Code)
	}
	if w := e.call(t, "GET", "/auth/me", "", bearer(key), from("10.2.0.2")); w.Code != 200 {
		t.Fatal("全体の制限中も正しい鍵は通す", w.Code)
	}
}

func TestConcurrentRegister(t *testing.T) {
	e := setup(t)
	c := e.IssueCode()
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code := c.Long
			if i%2 == 0 {
				code = c.Short
			}
			if _, err := e.Register(code, "x", fmt.Sprint("s", i)); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || len(e.Pending()) != 1 {
		t.Fatal(ok.Load())
	}
	id := e.Pending()[0].ID
	ok.Store(0)
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.Approve(id, RoleQueue); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || len(e.Devices()) != 1 {
		t.Fatal(ok.Load(), len(e.Devices()))
	}
}

func bearer(k string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+k) }
}

func header(k, v string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(k, v) }
}

func cookie(k string) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: cookieName, Value: k}) }
}

// call は別の端末(10.0.0.2)からの要求を作る。
func (e env) call(t *testing.T, method, path, body string, mod ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return serve(e.Handler(), method, path, body, mod...)
}

func serve(h http.Handler, method, path, body string, mod ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://pc.example"+path, strings.NewReader(body))
	r.RemoteAddr = "10.0.0.2:5000"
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

func direct(r *http.Request) { r.RemoteAddr, r.Host = "127.0.0.1:5000", "127.0.0.1:11500" }

func TestRolesAndRevocation(t *testing.T) {
	e := setup(t)
	view, vk := e.enroll(t, RoleView)
	_, qk := e.enroll(t, RoleQueue)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	origin := header("Origin", "http://pc.example")
	code := func(need Role, method string, mod ...func(*http.Request)) int {
		return serve(e.Require(need, ok), method, "/admin/api/pause", "", mod...).Code
	}
	for _, c := range []struct {
		need Role
		key  string
		want int
	}{{RoleView, vk, 200}, {RoleQueue, vk, 403}, {RoleQueue, qk, 200}, {RoleAdmin, qk, 403}} {
		if got := code(c.need, "GET", bearer(c.key)); got != c.want {
			t.Fatal(c.need, got)
		}
		if got := code(c.need, "POST", cookie(c.key), origin); got != c.want {
			t.Fatal(c.need, got)
		}
	}
	// 端末の鍵は、このPCから使っても admin にならない。
	if got := code(RoleAdmin, "GET", direct, bearer(qk)); got != 403 {
		t.Fatal(got)
	}
	// Origin
	for name, c := range map[string]struct {
		mod  []func(*http.Request)
		want int
	}{
		"cookieでOrigin無し": {[]func(*http.Request){cookie(qk)}, 403},
		"別サイト":            {[]func(*http.Request){cookie(qk), header("Origin", "http://evil.example")}, 403},
		"httpとhttpsの違い":   {[]func(*http.Request){cookie(qk), header("Origin", "https://pc.example:444")}, 403},
		"https中継":         {[]func(*http.Request){cookie(qk), header("Origin", "https://pc.example")}, 200},
		"cross-site":      {[]func(*http.Request){cookie(qk), origin, header("Sec-Fetch-Site", "cross-site")}, 403},
		"bearerは無くてよい":    {[]func(*http.Request){bearer(qk)}, 200},
		"bearerでも別サイトは断る": {[]func(*http.Request){bearer(qk), header("Origin", "null")}, 403},
	} {
		if got := code(RoleQueue, "POST", c.mod...); got != c.want {
			t.Fatal(name, got)
		}
	}
	// 改ざん
	p := strings.Split(vk, ".")
	bump := []string{p[0], p[1], p[2], "2", p[4]}
	for _, k := range []string{
		strings.Join(bump, "."),
		strings.Replace(vk, ".device.", ".local.", 1),
		strings.Replace(vk, view.ID, e.Devices()[1].ID, 1),
		vk[:len(vk)-1], vk + "A",
	} {
		if got := code(RoleView, "GET", bearer(k), func(r *http.Request) { r.RemoteAddr = "10.3.0.1:1" }); got != 401 {
			t.Fatal("改ざんが通った", got)
		}
		e.limit = limiter{}
	}

	appKey, err := e.AppKey("novel")
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := e.VerifyApp(appKey); !ok || id != "novel" {
		t.Fatal("アプリの鍵")
	}
	if _, ok := e.VerifyApp(vk); ok {
		t.Fatal("端末の鍵がアプリで通る")
	}
	if got := code(RoleView, "GET", bearer(appKey)); got != 401 {
		t.Fatal("アプリの鍵が管理で通る", got)
	}
	other, _ := e.AppKey("talk")
	e.RevokeApp("novel")
	if _, ok := e.VerifyApp(appKey); ok {
		t.Fatal("失効後")
	}
	if _, ok := e.VerifyApp(other); !ok {
		t.Fatal("他のアプリまで失効")
	}
	if renewed, _ := e.AppKey("novel"); renewed == appKey {
		t.Fatal("世代が上がらない")
	}
	first, _ := e.IssueAppKey("agent")
	second, err := e.IssueAppKey("agent")
	if _, ours, ok := e.IdentifyApp(first); err != nil || first == second || !ours || ok {
		t.Fatal("発行し直しても前の鍵が使える")
	}
	if id, ours, ok := e.IdentifyApp(second); id != "agent" || !ours || !ok {
		t.Fatal("新しい鍵が使えない")
	}
	// 発行と失効は、開き直しても残る
	e.RevokeApp("agent")
	again, err := New(e.Auth.opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := again.IdentifyApp(second); ok {
		t.Fatal("開き直すと失効した鍵が使える")
	}
	if issued, active := again.AppState("agent"); !issued || active {
		t.Fatal("発行した名前の記録が消えた")
	}
	if _, ours, _ := e.IdentifyApp("sk-anything"); ours {
		t.Fatal("他社の鍵を自分の鍵とみなした")
	}

	if err := e.Revoke(view.ID); err != nil {
		t.Fatal(err)
	}
	if code(RoleView, "GET", bearer(vk)) != 401 || code(RoleView, "GET", bearer(qk)) != 200 {
		t.Fatal("1台だけの失効")
	}
	if d := e.Devices()[0]; !d.Revoked || d.Gen != 2 {
		t.Fatal(d)
	}
	// 再起動しても失効と鍵が保たれる。
	again, err = New(Options{Store: e.store, Dir: e.dir, Now: e.c.now})
	if err != nil {
		t.Fatal(err)
	}
	h := again.Require(RoleView, ok)
	if serve(h, "GET", "/", "", bearer(vk)).Code != 401 || serve(h, "GET", "/", "", bearer(qk)).Code != 200 {
		t.Fatal("再起動後")
	}
	local := e.LocalKey()
	other, _ = e.AppKey("talk")
	if err := e.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.VerifyApp(other); ok || code(RoleView, "GET", bearer(qk)) != 401 || e.LocalKey() == local {
		t.Fatal("全体の失効")
	}
}

func TestLocalAndRelay(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	strict := setup(t)
	trust := setup(t, func(o *Options) { o.TrustLoopback = true })
	code := func(a env, mod ...func(*http.Request)) int {
		return serve(a.Require(RoleAdmin, ok), "GET", "/", "", mod...).Code
	}
	if code(strict, direct) != 401 {
		t.Fatal("既定では鍵が要る")
	}
	if code(strict, direct, bearer(strict.LocalKey())) != 200 || code(trust, direct) != 200 {
		t.Fatal("PCから")
	}
	if k, err := LocalKey(strict.store); err != nil || k != strict.LocalKey() {
		t.Fatal(err)
	}
	relays := map[string]func(*http.Request){
		"xff":       header("X-Forwarded-For", "100.64.0.1"),
		"tailscale": header("Tailscale-User-Login", "a@example.com"),
		"forwarded": header("Forwarded", "for=1.2.3.4"),
		"xfhost":    header("X-Forwarded-Host", "x"),
		"cf":        header("Cf-Connecting-Ip", "1.2.3.4"),
		"host":      func(r *http.Request) { r.Host = "pc.tail.ts.net" },
		"rebind":    func(r *http.Request) { r.Host = "127.0.0.1.evil.example" },
		"lan":       func(r *http.Request) { r.RemoteAddr = "192.168.0.5:1" },
	}
	for name, m := range relays {
		if got := code(trust, direct, m); got != 401 {
			t.Fatal(name, got)
		}
		if got := code(strict, direct, m, bearer(strict.LocalKey())); got != 401 {
			t.Fatal("PCの鍵が遠隔で通る", name, got)
		}
	}
	if serve(Remote(trust.Require(RoleAdmin, ok)), "GET", "/", "", direct).Code != 401 {
		t.Fatal("Remote で包んだ待ち受け")
	}
	// ヘッダーを付けない生の中継で Host を偽っても、鍵が無ければ管理できない。
	if serve(strict.Handler(), "POST", "/auth/admin/codes", "{}", direct).Code != 401 {
		t.Fatal("生の中継")
	}
	// PCの鍵は回数制限に締め出されない。
	for range failPerPeer {
		code(strict, direct, bearer("bad"))
	}
	if code(strict, direct, bearer(strict.LocalKey())) != 200 {
		t.Fatal("締め出し")
	}
}

func TestHTTPFlow(t *testing.T) {
	e := setup(t, func(o *Options) { o.PairBaseURL = "https://pc.example" })
	pc := func(method, path, body string, c *http.Cookie) *httptest.ResponseRecorder {
		return e.call(t, method, path, body, direct, header("Origin", "http://127.0.0.1:11500"), func(r *http.Request) {
			if c != nil {
				r.AddCookie(c)
			}
		})
	}
	s := pc("POST", "/auth/session", `{"key":"`+e.LocalKey()+`"}`, nil)
	if s.Code != 200 {
		t.Fatal(s.Body)
	}
	admin := s.Result().Cookies()[0]
	var c struct{ Code, Short, URL, QR string }
	w := pc("POST", "/auth/admin/codes", "{}", admin)
	json.Unmarshal(w.Body.Bytes(), &c)
	if w.Code != 200 || c.URL != "https://pc.example/ui/#pair="+c.Code || !strings.HasPrefix(c.QR, "<svg") {
		t.Fatal(w.Body)
	}
	phone := func(r *http.Request) { // スマホは中継専用の入口から来る
		*r = *r.WithContext(context.WithValue(r.Context(), ctxRemote, true))
		r.Header.Set("Origin", "https://pc.example")
	}
	var tk Ticket
	// 18100 に別の名前で来たもの(DNSリバインディング)は、コードの照合に進ませない
	if w := e.call(t, "POST", "/auth/pair", `{"code":"000000","name":"x"}`, header("Origin", "http://evil.example"), func(r *http.Request) {
		r.RemoteAddr, r.Host = "127.0.0.1:5000", "evil.example"
	}); w.Code != 403 || !strings.Contains(w.Body.String(), "ホスト名") {
		t.Fatal(w.Code, w.Body)
	}
	w = e.call(t, "POST", "/auth/pair", `{"code":"`+c.Code+`","name":"スマホ"}`, phone)
	json.Unmarshal(w.Body.Bytes(), &tk)
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := pc("GET", "/auth/admin/pending", "", admin); !strings.Contains(w.Body.String(), tk.Verify) {
		t.Fatal(w.Body)
	}
	if w := pc("POST", "/auth/admin/pending/"+tk.ID+"/approve", `{"role":"admin"}`, admin); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := pc("POST", "/auth/admin/pending/"+tk.ID+"/approve", `{"role":"queue"}`, admin); w.Code != 200 {
		t.Fatal(w.Body)
	}
	body := `{"requestId":"` + tk.ID + `","pollToken":"` + tk.PollToken + `"}`
	w = e.call(t, "POST", "/auth/pair/status", body, phone)
	ck := w.Result().Cookies()
	if w.Code != 200 || len(ck) != 1 || !ck[0].HttpOnly || !ck[0].Secure || ck[0].SameSite != http.SameSiteStrictMode {
		t.Fatal(w.Code, ck)
	}
	w = e.call(t, "GET", "/auth/me", "", cookie(ck[0].Value))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"role":"queue"`) {
		t.Fatal(w.Body)
	}
	if w := e.call(t, "GET", "/auth/admin/devices", "", cookie(ck[0].Value)); w.Code != 403 {
		t.Fatal(w.Code)
	}
	id := e.Devices()[0].ID
	if w := pc("POST", "/auth/admin/devices/"+id+"/rename", `{"name":"新しい名前"}`, admin); w.Code != 200 || e.Devices()[0].Name != "新しい名前" {
		t.Fatal(w.Body)
	}
	serve(e.Require(RoleQueue, http.NotFoundHandler()), "POST", "/admin/api/nothing", "", bearer(ck[0].Value))
	serve(e.Require(RoleQueue, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})), "POST", "/admin/api/pause?secret=1", "", bearer(ck[0].Value))
	log, _ := os.ReadFile(filepath.Join(e.dir, logFile))
	st, _ := os.ReadFile(filepath.Join(e.dir, stateFile))
	for _, leak := range []string{ck[0].Value, c.Code, c.Short, tk.PollToken, e.LocalKey(), "secret=1", "nothing"} {
		if strings.Contains(string(log)+string(st), leak) {
			t.Fatal("保存ファイルに含まれる", leak)
		}
	}
	entries := e.Log()
	if last := entries[len(entries)-1]; last.Actor != id || last.Action != "POST /admin/api/pause" {
		t.Fatal(last)
	}
	for range maxLog + 10 {
		e.Record("pc", "x")
	}
	if len(e.Log()) != maxLog {
		t.Fatal(len(e.Log()))
	}
}

func TestBrokenFiles(t *testing.T) {
	for _, body := range []string{
		"", "{", `{"version":2}`,
		`{"version":1,"devices":[{"id":"a","role":"admin","generation":1}]}`,
		`{"version":1,"devices":[{"id":"a","role":"view","generation":0}]}`,
		`{"version":1,"devices":[{"id":"a","role":"view","generation":1},{"id":"a","role":"view","generation":1}]}`,
	} {
		dir := t.TempDir()
		p := filepath.Join(dir, stateFile)
		os.WriteFile(p, []byte(body), 0o600)
		if _, err := New(Options{Store: secret.NewMemory(), Dir: dir}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%q: %v", body, err)
		}
		if got, _ := os.ReadFile(p); string(got) != body {
			t.Fatal("上書きした")
		}
	}
	s := secret.NewMemory()
	s.Set(masterName, secret.NewValue([]byte("short")))
	if _, err := New(Options{Store: s, Dir: t.TempDir()}); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, logFile), []byte("{broken"), 0o600)
	if _, err := New(Options{Store: secret.NewMemory(), Dir: dir}); err != nil {
		t.Fatal(err)
	}
}

func TestPairURL(t *testing.T) {
	for base, want := range map[string]string{
		"https://pc.ts.net":         "https://pc.ts.net/ui/#pair=c",
		"http://192.168.0.2:8/app/": "http://192.168.0.2:8/app/#pair=c",
		"javascript:alert(1)":       "",
		"https://u@pc":              "",
		"https://pc/?a=1":           "",
		"pc.ts.net":                 "",
	} {
		got, err := PairURL(base, "c")
		if got != want || (err == nil) != (want != "") {
			t.Fatal(base, got, err)
		}
	}
}

func TestRevokeHook(t *testing.T) {
	e := setup(t)
	a, _ := e.enroll(t, RoleView)
	b, _ := e.enroll(t, RoleQueue)
	var got []string
	e.OnRevoke(func(id string) {
		if _, ok := e.Role(id); ok { // ロックの外で呼ばれる
			t.Error("有効なまま")
		}
		got = append(got, id)
	})
	e.Revoke(a.ID)
	if r, ok := e.Role(b.ID); !ok || r != RoleQueue {
		t.Fatal(r, ok)
	}
	e.RevokeAll()
	if !slices.Equal(got, []string{a.ID, b.ID}) {
		t.Fatal(got)
	}
}
