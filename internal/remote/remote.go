// Package remote は中継(Tailscale Serve など)専用の入口を作る。
//
// ここに来る要求はすべて遠隔として扱い、許可した経路だけを通す。AI の互換API、専用API、
// GPU順番待ち、admin の操作には経路が無い。
package remote

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"orcaport/internal/auth"
)

// Options は New の設定。Auth、AdminAPI、UI は必須。
type Options struct {
	Auth     *auth.Auth
	AdminAPI http.Handler // admin.New の戻り値
	UI       http.Handler // /ui/ 以下を配る。admin.New の戻り値でよい
	Push     http.Handler // push の Handler。nil なら通知の経路は無い

	// AllowedHosts は受け付ける Host(ポートなし)。空なら *.ts.net だけ。
	AllowedHosts []string

	Recheck       time.Duration // 配信中に失効を確かめる間隔。省略時は1秒
	MaxConcurrent int           // 配信以外の同時処理数。省略時は32
	MaxStreams    int           // 配信の同時接続数。省略時は16
	PerDevice     int           // 端末ごとの配信の数。省略時は3
	RatePerSecond float64       // 送信元ごとの頻度。省略時は10
	Burst         int           // 省略時は40
	MaxResponse   int           // 応答の上限バイト数(配信は1回の送信ごと)。省略時は4MiB
	Now           func() time.Time
}

const (
	maxBody    = 8 << 10
	maxURL     = 2 << 10
	maxSources = 1024
)

type bucket struct {
	tokens float64
	at     time.Time
}

type gate struct {
	o     Options
	slots chan struct{}

	mu      sync.Mutex
	sources map[string]bucket
	all     bucket
	streams map[string]int
	total   int
}

// New は中継専用の入口を返す。
func New(o Options) (http.Handler, error) {
	if o.Auth == nil || o.AdminAPI == nil || o.UI == nil {
		return nil, errors.New("remote: Auth、AdminAPI、UI が必要です")
	}
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&o.MaxConcurrent, 32)
	def(&o.MaxStreams, 16)
	def(&o.PerDevice, 3)
	def(&o.Burst, 40)
	def(&o.MaxResponse, 4<<20)
	if o.RatePerSecond <= 0 {
		o.RatePerSecond = 10
	}
	if o.Recheck <= 0 {
		o.Recheck = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	g := &gate{o: o, slots: make(chan struct{}, o.MaxConcurrent), sources: map[string]bucket{}, streams: map[string]int{}}

	mux := http.NewServeMux()
	need := func(role auth.Role, pattern string, h http.Handler) { mux.Handle(pattern, o.Auth.Require(role, h)) }

	mux.Handle("GET /{$}", http.RedirectHandler("/ui/", http.StatusFound))
	mux.Handle("GET /ui/", g.limited(bridge(o.UI)))

	authAPI := g.limited(o.Auth.Handler())
	mux.Handle("POST /auth/pair", authAPI)
	mux.Handle("POST /auth/pair/status", authAPI)
	mux.Handle("GET /auth/me", authAPI)

	adm := g.limited(bridge(o.AdminAPI))
	need(auth.RoleView, "GET /admin/api/state", adm)
	need(auth.RoleView, "GET /admin/api/events", g.stream(bridge(o.AdminAPI)))
	for _, p := range []string{
		"bundles/{id}/priority", "bundles/{id}/hold", "bundles/{id}/move", "bundles/{id}/preview",
		"bundles/{id}/cancel", "jobs/{id}/cancel", "pause",
	} {
		need(auth.RoleQueue, "POST /admin/api/"+p, adm)
	}
	need(auth.RoleView, "GET /admin/api/history", adm)
	need(auth.RoleView, "GET /admin/api/usage", adm)
	if o.Push != nil {
		// 自分の端末の通知設定だけなので view で使える。
		push := g.limited(o.Push)
		for _, p := range []string{"GET /push/key", "GET /push/subscription", "POST /push/subscribe", "POST /push/unsubscribe"} {
			need(auth.RoleView, p, push)
		}
	}

	return auth.Remote(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secureHeaders(w, r)
		if !g.hostAllowed(r.Host) {
			fail(w, http.StatusMisdirectedRequest, "このホスト名では利用できません")
			return
		}
		if len(r.URL.RequestURI()) > maxURL {
			fail(w, http.StatusRequestURITooLong, "URLが長すぎます")
			return
		}
		if !g.allow(source(r)) {
			w.Header().Set("Retry-After", "1")
			fail(w, http.StatusTooManyRequests, "要求が多すぎます")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// 本体を少しずつ送って接続を占有されないようにする。
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		}
		mux.ServeHTTP(w, r)
	})), nil
}

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(auth.ErrorBody(status, msg))
}

func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback()
}

// source は頻度制限の単位。中継が末尾に足した X-Forwarded-For を使う。
func source(r *http.Request) string {
	if v := r.Header.Values("X-Forwarded-For"); loopbackPeer(r) && len(v) > 0 {
		parts := strings.Split(v[len(v)-1], ",")
		if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
			return ip.String()
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func secureHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	if r.TLS != nil || loopbackPeer(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
}

func (g *gate) hostAllowed(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if len(g.o.AllowedHosts) == 0 {
		return strings.HasSuffix(host, ".ts.net")
	}
	return slices.ContainsFunc(g.o.AllowedHosts, func(a string) bool { return strings.EqualFold(strings.TrimSuffix(a, "."), host) })
}

func (g *gate) take(b bucket, now time.Time, rate, burst float64) (bucket, bool) {
	if b.at.IsZero() {
		b.tokens = burst
	} else {
		b.tokens = math.Min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
	}
	b.at = now
	if b.tokens < 1 {
		return b, false
	}
	b.tokens--
	return b, true
}

// allow は送信元ごとと全体(その5倍)の頻度を確かめる。覚える送信元は maxSources まで。
func (g *gate) allow(src string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.o.Now()
	b, known := g.sources[src]
	if !known && len(g.sources) >= maxSources {
		clear(g.sources)
	}
	b, ok := g.take(b, now, g.o.RatePerSecond, float64(g.o.Burst))
	g.sources[src] = b
	if !ok {
		return false
	}
	g.all, ok = g.take(g.all, now, 5*g.o.RatePerSecond, float64(5*g.o.Burst))
	return ok
}

// bridge は認証を済ませた要求を、このPC専用の検査を持つ admin へ渡す。
// Host と Origin は入口で確かめたので置き換える。鍵は渡さない。Content-Type の検査は admin に任せる。
func bridge(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := r.Clone(r.Context())
		c.Host = "127.0.0.1"
		for _, k := range []string{"Origin", "Sec-Fetch-Site", "Authorization", "Cookie"} {
			c.Header.Del(k)
		}
		h.ServeHTTP(w, c)
	})
}

var errTooLarge = errors.New("remote: 応答が大きすぎます")

type capWriter struct {
	http.ResponseWriter
	left     int
	perWrite bool
}

func (w *capWriter) Write(b []byte) (int, error) {
	if len(b) > w.left {
		return 0, errTooLarge
	}
	if !w.perWrite {
		w.left -= len(b)
	}
	return w.ResponseWriter.Write(b)
}

func (w *capWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// limited は同時処理数と応答の大きさを制限する。
func (g *gate) limited(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		default:
			fail(w, http.StatusServiceUnavailable, "混み合っています")
			return
		}
		h.ServeHTTP(&capWriter{ResponseWriter: w, left: g.o.MaxResponse}, r)
	})
}

func (g *gate) join(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.total >= g.o.MaxStreams || g.streams[id] >= g.o.PerDevice {
		return false
	}
	g.total++
	g.streams[id]++
	return true
}

func (g *gate) leave(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.total--
	if g.streams[id]--; g.streams[id] == 0 {
		delete(g.streams, id)
	}
}

// stream は長く続く応答。端末が失効するか権限を失ったら打ち切る。
func (g *gate) stream(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			fail(w, http.StatusUnauthorized, "認証が必要です")
			return
		}
		if !g.join(p.ID) {
			w.Header().Set("Retry-After", strconv.Itoa(5))
			fail(w, http.StatusTooManyRequests, "接続が多すぎます")
			return
		}
		defer g.leave(p.ID)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			t := time.NewTicker(g.o.Recheck)
			defer t.Stop()
			for {
				if role, ok := g.o.Auth.Role(p.ID); !ok || role < auth.RoleView {
					cancel()
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
		h.ServeHTTP(&capWriter{ResponseWriter: w, left: g.o.MaxResponse, perWrite: true}, r.WithContext(ctx))
	})
}

// Listen は中継専用の待ち受けを開く。ループバックだけで、LANからは届かない。
func Listen(port int) (net.Listener, error) {
	return net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
}

// Server は中継専用の入口に合う http.Server を返す。配信があるので書き込みの時間制限は付けない。
func Server(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10}
}
