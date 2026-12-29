package auth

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
	"strings"
)

const cookieName = "orcaport_key"

type ctxKey int

const (
	ctxPrincipal ctxKey = iota
	ctxRemote
)

// Principal は確かめた相手。
type Principal struct {
	ID   string // 端末ID か "pc"
	Name string
	Role Role
}

// FromContext は Require を通った要求の相手を返す。
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxPrincipal).(Principal)
	return p, ok
}

// Remote は、このハンドラーに来る要求をすべて遠隔として扱う。
// 中継(Tailscale Serve など)専用の待ち受けに使う。
func Remote(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxRemote, true)))
	})
}

func loopbackPeer(r *http.Request) bool {
	ip := net.ParseIP(peerIP(r))
	return ip != nil && ip.IsLoopback()
}

func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func loopbackName(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

// IsLocal は、このPCから直接来た要求かを返す。迷う場合は遠隔とする。
// 接続元と Host がループバックで、転送を示すヘッダーが1つも無いときだけ true。
func IsLocal(r *http.Request) bool {
	if remote, _ := r.Context().Value(ctxRemote).(bool); remote || !loopbackPeer(r) || !loopbackName(r.Host) {
		return false
	}
	for name := range r.Header {
		n := strings.ToLower(name)
		if n == "forwarded" || n == "via" || n == "x-real-ip" || n == "true-client-ip" || n == "x-client-ip" ||
			strings.HasPrefix(n, "x-forwarded-") || strings.HasPrefix(n, "tailscale-") ||
			strings.HasPrefix(n, "cf-") || strings.HasPrefix(n, "ngrok-") {
			return false
		}
	}
	return true
}

// source は回数制限の単位。中継専用の入口に中継がループバックから来る場合だけ、
// 中継が末尾に足した X-Forwarded-For を使う。それ以外では送る側が自由に書けるので信じない。
func source(r *http.Request) string {
	if remote, _ := r.Context().Value(ctxRemote).(bool); remote && loopbackPeer(r) {
		if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
			parts := strings.Split(v[len(v)-1], ",")
			if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
				return ip.String()
			}
		}
	}
	return peerIP(r)
}

func https(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if loopbackPeer(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return true
	}
	o := r.Header.Get("Origin")
	return strings.HasPrefix(o, "https://") && sameHost(o, r.Host)
}

func sameHost(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, host)
}

func safeMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

// originOK は書き込みの Origin を確かめる。required なら Origin が無いものも断る。
func (a *Auth) originOK(r *http.Request, required bool) bool {
	if safeMethod(r.Method) {
		return true
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return !required
	}
	if slices.ContainsFunc(a.opts.PublicOrigins, func(p string) bool { return strings.EqualFold(p, o) }) {
		return true
	}
	scheme := "http://"
	if https(r) {
		scheme = "https://"
	}
	return strings.EqualFold(o, scheme+r.Host)
}

func presented(r *http.Request) (key string, fromCookie bool) {
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, v, _ := strings.Cut(h, " ")
		if strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(v), false
		}
	}
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value, true
	}
	return "", false
}

// authenticate は鍵を確かめる。失敗は status と理由を返す。
func (a *Auth) authenticate(r *http.Request) (Principal, int, string) {
	key, fromCookie := presented(r)
	local := IsLocal(r)
	// Cookie はブラウザーが勝手に送るので、書き込みには Origin を必須にする。
	if !a.originOK(r, fromCookie) {
		return Principal{}, http.StatusForbidden, "別のサイトからの操作は受け付けません"
	}
	if key == "" {
		if local && a.opts.TrustLoopback {
			return Principal{"pc", "このPC", RoleAdmin}, 0, ""
		}
		return Principal{}, http.StatusUnauthorized, "認証が必要です"
	}
	peer := source(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.opts.Now()
	// PCの鍵は、中継を通った他人の失敗に締め出されないように回数制限より先に確かめる。
	if local && matches(a.master, key, kindLocal, localID, 1) {
		return Principal{"pc", "このPC", RoleAdmin}, 0, ""
	}
	if a.limit.blocked(peer, now) {
		return Principal{}, http.StatusTooManyRequests, "失敗が多すぎます。しばらく待ってください"
	}
	if d, ok := a.verifyDeviceLocked(key); ok {
		return Principal{d.ID, d.Name, d.Role}, 0, ""
	}
	limited := a.limit.globalBlocked(now)
	a.limit.fail(peer, now)
	if limited {
		return Principal{}, http.StatusTooManyRequests, "失敗が多すぎます。しばらく待ってください"
	}
	return Principal{}, http.StatusUnauthorized, "鍵が無効です"
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(s int) {
	w.status = s
	w.ResponseWriter.WriteHeader(s)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Require は need 以上の権限を持つ要求だけを next に通し、成功した書き込みを記録する。
//
// 長く続く応答(SSEなど)は開始時にしか確かめないので、失効は次の接続から効く。
func (a *Auth) Require(need Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, status, msg := a.authenticate(r)
		if status != 0 {
			fail(w, status, msg)
			return
		}
		if p.Role < need {
			fail(w, http.StatusForbidden, "この操作の権限がありません")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxPrincipal, p))
		// /auth/ 以下の操作は、内容の分かる記録を各処理が残す。
		if safeMethod(r.Method) || strings.HasPrefix(r.URL.Path, "/auth/") {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		if sw.status < 400 {
			a.Record(p.ID, r.Method+" "+r.URL.Path)
		}
	})
}

func reply(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ErrorBody は管理APIと同じ形の失敗の本文。
func ErrorBody(status int, msg string) any {
	code := map[int]string{
		http.StatusBadRequest: "invalid", http.StatusUnauthorized: "unauthorized", http.StatusForbidden: "forbidden",
		http.StatusNotFound: "not_found", http.StatusConflict: "conflict", http.StatusRequestEntityTooLarge: "too_large",
		http.StatusUnsupportedMediaType: "unsupported_media_type", http.StatusTooManyRequests: "rate_limited",
		http.StatusServiceUnavailable: "unavailable",
	}[status]
	if code == "" {
		code = "internal"
	}
	return map[string]any{"error": map[string]string{"code": code, "message": msg}}
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, ErrorBody(status, msg))
}

func failErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	msg := "処理に失敗しました"
	for target, s := range map[error]int{
		ErrNotFound: http.StatusNotFound, ErrRole: http.StatusBadRequest, ErrName: http.StatusBadRequest,
		ErrCode: http.StatusForbidden, ErrLimited: http.StatusTooManyRequests, ErrFull: http.StatusConflict,
	} {
		if errors.Is(err, target) {
			status, msg = s, strings.TrimPrefix(target.Error(), "auth: ")
		}
	}
	fail(w, status, msg)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "application/json で送ってください")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil || d.Decode(&struct{}{}) != io.EOF {
		fail(w, http.StatusBadRequest, "リクエストの内容を読めません")
		return false
	}
	return true
}

func setCookie(w http.ResponseWriter, r *http.Request, key string) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: key, Path: "/", MaxAge: 365 * 24 * 60 * 60,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: https(r),
	})
}

// Handler は /auth/ 以下を扱う。
//
// PC用(admin): POST /auth/admin/codes、GET /auth/admin/pending、POST /auth/admin/pending/{id}/approve と /reject、
// GET /auth/admin/devices、POST /auth/admin/devices/{id}/rename と /revoke、POST /auth/admin/revoke-all、GET /auth/admin/log。
// 端末用: POST /auth/pair、POST /auth/pair/status、GET /auth/me。
// PCのブラウザー用: POST /auth/session(LocalKey を Cookie にする)。
// 本体の無い操作も {} を application/json で送る。
func (a *Auth) Handler() http.Handler {
	mux := http.NewServeMux()
	admin := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, a.Require(RoleAdmin, h)) }
	empty := func(w http.ResponseWriter, r *http.Request) bool { return decode(w, r, &struct{}{}) }
	result := func(w http.ResponseWriter, err error) {
		if err != nil {
			failErr(w, err)
			return
		}
		reply(w, http.StatusOK, struct{}{})
	}

	admin("POST /auth/admin/codes", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			BaseURL string `json:"baseUrl"`
		}
		if !decode(w, r, &q) {
			return
		}
		if q.BaseURL == "" {
			q.BaseURL = a.opts.PairBaseURL
		}
		if q.BaseURL != "" {
			if _, err := PairURL(q.BaseURL, ""); err != nil {
				fail(w, http.StatusBadRequest, "登録用URLの元が正しくありません")
				return
			}
		}
		res := struct {
			Code
			URL string `json:"url,omitempty"`
			QR  string `json:"qr,omitempty"` // SVG
		}{Code: a.IssueCode()}
		if q.BaseURL != "" {
			res.URL, _ = PairURL(q.BaseURL, res.Long)
			var err error
			if res.QR, err = QRSVG(res.URL); err != nil {
				fail(w, http.StatusBadRequest, "URLが長すぎてQRにできません")
				return
			}
		}
		reply(w, http.StatusOK, res)
	})
	admin("GET /auth/admin/pending", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, a.Pending()) })
	admin("POST /auth/admin/pending/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Role string `json:"role"`
		}
		if !decode(w, r, &q) {
			return
		}
		var role Role
		if role.UnmarshalText([]byte(q.Role)) != nil {
			failErr(w, ErrRole)
			return
		}
		d, err := a.Approve(r.PathValue("id"), role)
		if err != nil {
			failErr(w, err)
			return
		}
		reply(w, http.StatusOK, d)
	})
	admin("POST /auth/admin/pending/{id}/reject", func(w http.ResponseWriter, r *http.Request) {
		if empty(w, r) {
			result(w, a.Reject(r.PathValue("id")))
		}
	})
	admin("GET /auth/admin/devices", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, a.Devices()) })
	admin("POST /auth/admin/devices/{id}/rename", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Name string `json:"name"`
		}
		if decode(w, r, &q) {
			result(w, a.Rename(r.PathValue("id"), q.Name))
		}
	})
	admin("POST /auth/admin/devices/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		if empty(w, r) {
			result(w, a.Revoke(r.PathValue("id")))
		}
	})
	admin("POST /auth/admin/revoke-all", func(w http.ResponseWriter, r *http.Request) {
		if empty(w, r) {
			result(w, a.RevokeAll())
		}
	})
	// アプリの鍵。中継専用の入口からは届かない(internal/remote の許可一覧にない)
	admin("GET /auth/admin/apps", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, a.Apps()) })
	admin("POST /auth/admin/apps/{id}/key", func(w http.ResponseWriter, r *http.Request) {
		if !empty(w, r) {
			return
		}
		key, err := a.IssueAppKey(r.PathValue("id"))
		if err != nil {
			failErr(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		reply(w, http.StatusOK, map[string]string{"key": key})
	})
	admin("POST /auth/admin/apps/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		if empty(w, r) {
			result(w, a.RevokeApp(r.PathValue("id")))
		}
	})
	admin("GET /auth/admin/log", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, a.Log()) })

	// 鍵をまだ持たない端末の入口。別サイトからの申し込みは Origin で断る。
	open := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			// 中継専用の入口でなければ、このPCの名前だけを受ける(DNSリバインディング対策)
			if remote, _ := r.Context().Value(ctxRemote).(bool); !remote && !loopbackName(r.Host) {
				fail(w, http.StatusForbidden, "このホスト名では利用できません")
				return
			}
			if !a.originOK(r, false) {
				fail(w, http.StatusForbidden, "別のサイトからの操作は受け付けません")
				return
			}
			h(w, r)
		})
	}
	open("POST /auth/pair", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Code string `json:"code"`
			Name string `json:"name"`
		}
		if !decode(w, r, &q) {
			return
		}
		t, err := a.Register(q.Code, q.Name, source(r))
		if err != nil {
			failErr(w, err)
			return
		}
		reply(w, http.StatusOK, t)
	})
	open("POST /auth/pair/status", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			RequestID string `json:"requestId"`
			PollToken string `json:"pollToken"`
		}
		if !decode(w, r, &q) {
			return
		}
		res, err := a.Poll(q.RequestID, q.PollToken)
		if err != nil {
			failErr(w, err)
			return
		}
		if res.Key != "" {
			setCookie(w, r, res.Key)
		}
		reply(w, http.StatusOK, res)
	})
	open("POST /auth/session", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Key string `json:"key"`
		}
		if !decode(w, r, &q) {
			return
		}
		a.mu.Lock()
		ok := IsLocal(r) && matches(a.master, q.Key, kindLocal, localID, 1)
		a.mu.Unlock()
		if !ok {
			fail(w, http.StatusForbidden, "このPCの鍵ではありません")
			return
		}
		setCookie(w, r, q.Key)
		reply(w, http.StatusOK, struct{}{})
	})
	mux.Handle("GET /auth/me", a.Require(RoleView, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := FromContext(r.Context())
		reply(w, http.StatusOK, struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Role Role   `json:"role"`
		}{p.ID, p.Name, p.Role})
	})))
	return mux
}
