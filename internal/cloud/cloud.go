// Package cloud はクラウドの AI を core.Backend として扱い、
// ローカルのモデルと同じ順番待ちで使えるようにする。
//
// 外へ送るのは、呼び出し側が WithCaller で外部送信を許可した要求だけである。
package cloud

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// Kind は接続先の種類。
type Kind string

const (
	OpenAI     Kind = "openai"
	Gemini     Kind = "gemini" // Google 公式の OpenAI 互換の口
	OpenRouter Kind = "openrouter"
	Compatible Kind = "compatible" // 任意の OpenAI 互換サーバー
	Anthropic  Kind = "anthropic"  // ネイティブの Messages API
)

var defaultBase = map[Kind]string{
	OpenAI:     "https://api.openai.com/v1",
	Gemini:     "https://generativelanguage.googleapis.com/v1beta/openai",
	OpenRouter: "https://openrouter.ai/api/v1",
	Anthropic:  "https://api.anthropic.com",
}

const anthropicVersion = "2026-10-21"

// Anthropic の cache_control を Orca Port 側で付ける方法。既定は CacheOff。
const (
	CacheOff    = ""       // アプリの指定だけを渡す
	CachePrefix = "prefix" // system の末尾(なければ tools の末尾)に付ける
	CacheAuto   = "auto"   // 最上位の cache_control(会話の末尾に自動で付く)
)

// KeySource は API キーの取り出し口。保存は別のパッケージが受け持つ。
type KeySource interface {
	Key(provider string) (string, error)
}

// Provider は接続先。
type Provider struct {
	Name    string `json:"name"` // KeySource に渡す名前
	Kind    Kind   `json:"kind"`
	BaseURL string `json:"baseUrl,omitempty"` // 空なら種類ごとの公式の口
	// AllowInsecureLoopback はテスト用。127.0.0.1 などに限り http を許す。
	AllowInsecureLoopback bool `json:"allowInsecureLoopback,omitempty"`
	// NoKey はキー不要の互換サーバー。
	NoKey bool `json:"noKey,omitempty"`
	// NoStreamUsage は stream_options を受け付けないサーバー向け。
	NoStreamUsage bool `json:"noStreamUsage,omitempty"`
}

// Model はクラウドのモデル。
type Model struct {
	Name      string `json:"name"` // Orca Port での名前
	Provider  string `json:"provider"`
	Upstream  string `json:"upstream"` // 提供元のモデル ID
	CtxSize   int    `json:"ctxSize,omitempty"`
	MaxOutput int    `json:"maxOutput,omitempty"` // 出力上限の指定がないときの値。既定 4096
	Slots     int    `json:"slots,omitempty"`     // 同時実行数。既定 4

	PrefillTPS  float64 `json:"prefillTps,omitempty"`
	GenerateTPS float64 `json:"generateTps,omitempty"`

	CacheControl string `json:"cacheControl,omitempty"` // Anthropic だけ
	NoForcedTool bool   `json:"noForcedTool,omitempty"` // tool_choice の強制を受け付けないモデル
	MidSystem    bool   `json:"midSystem,omitempty"`    // 会話途中の system を受け付けるモデル
}

// Config は接続先とモデル。
type Config struct {
	Providers []Provider `json:"providers"`
	Models    []Model    `json:"models"`
}

// Options は動作の調整。ゼロ値は既定値。
type Options struct {
	Ledger *Ledger    // nil なら上限なし・記録なし
	Prices PriceTable // nil なら費用はすべて不明

	MaxRetries    int           // 429 と 5xx の再試行回数。既定 2。負なら再試行しない
	RetryBase     time.Duration // 既定 1秒。回数ごとに倍
	MaxRetryWait  time.Duration // これより長い Retry-After は待たずに返す。既定 30秒
	HeaderTimeout time.Duration // 応答が始まるまで。既定 10分
	IdleTimeout   time.Duration // 流れが途切れてから。既定 2分
	TotalTimeout  time.Duration // 1回の Do 全体。0 は無制限

	OnUsage   func(UsageReport)
	Transport http.RoundTripper
	Now       func() time.Time
}

// Caller は依頼元。WithCaller で ctx に載せる。
type Caller struct {
	App           string
	Bundle        string
	AllowExternal bool // false なら何も送らない
}

type callerKey struct{}

// WithCaller は依頼元を ctx に載せる。これがない要求は外へ送らない。
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

type target struct {
	Provider
	url string
}

// Backend はクラウドのモデルを core.Backend にしたもの。
type Backend struct {
	opt       Options
	keys      KeySource
	client    *http.Client
	providers map[string]target
	models    map[string]Model
	events    chan core.Event

	root context.Context
	stop context.CancelCauseFunc
	once sync.Once
}

var _ core.Backend = (*Backend)(nil)

// New は設定を検査して Backend を作る。
func New(cfg Config, keys KeySource, opts Options) (*Backend, error) {
	b := &Backend{opt: opts, keys: keys, providers: map[string]target{}, models: map[string]Model{}, events: make(chan core.Event)}
	o := &b.opt
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&o.RetryBase, time.Second)
	def(&o.MaxRetryWait, 30*time.Second)
	def(&o.HeaderTimeout, 10*time.Minute)
	def(&o.IdleTimeout, 2*time.Minute)
	if o.MaxRetries == 0 {
		o.MaxRetries = 2
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	for _, p := range cfg.Providers {
		t, err := newTarget(p)
		if err != nil {
			return nil, err
		}
		if _, dup := b.providers[p.Name]; dup || p.Name == "" {
			return nil, fmt.Errorf("接続先の名前が空か重複しています: %q", p.Name)
		}
		if !p.NoKey && keys == nil {
			return nil, errors.New("KeySource がありません")
		}
		b.providers[p.Name] = t
	}
	for _, m := range cfg.Models {
		if _, ok := b.providers[m.Provider]; !ok {
			return nil, fmt.Errorf("モデル %q の接続先 %q がありません", m.Name, m.Provider)
		}
		if _, dup := b.models[m.Name]; dup || m.Name == "" || m.Upstream == "" {
			return nil, fmt.Errorf("モデルの名前か upstream が空、または重複しています: %q", m.Name)
		}
		if m.CacheControl != CacheOff && m.CacheControl != CachePrefix && m.CacheControl != CacheAuto {
			return nil, fmt.Errorf("モデル %q の cacheControl が不正です", m.Name)
		}
		if m.MaxOutput <= 0 {
			m.MaxOutput = 4096
		}
		if m.Slots <= 0 {
			m.Slots = 4
		}
		b.models[m.Name] = m
	}
	// 転送は追わない。キーや本文が別のホストへ渡るのを防ぐ。
	b.client = &http.Client{
		Transport:     opts.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	b.root, b.stop = context.WithCancelCause(context.Background())
	return b, nil
}

func newTarget(p Provider) (target, error) {
	switch p.Kind {
	case OpenAI, Gemini, OpenRouter, Compatible, Anthropic:
	default:
		return target{}, fmt.Errorf("接続先 %q の種類が不明です", p.Name)
	}
	base := p.BaseURL
	if base == "" {
		base = defaultBase[p.Kind]
	}
	u, err := url.Parse(base)
	// URL はエラー文に入れない(利用者がキーを埋め込んでいる恐れがある)。
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return target{}, fmt.Errorf("接続先 %q の URL が不正です(ユーザー情報やクエリは使えません)", p.Name)
	}
	if u.Scheme != "https" {
		h := u.Hostname()
		ip := net.ParseIP(h)
		if u.Scheme != "http" || !p.AllowInsecureLoopback || !(h == "localhost" || ip != nil && ip.IsLoopback()) {
			return target{}, fmt.Errorf("接続先 %q は https にしてください", p.Name)
		}
	}
	path := "/chat/completions"
	if p.Kind == Anthropic {
		path = "/v1/messages"
	}
	return target{p, strings.TrimRight(base, "/") + path}, nil
}

// Models は設定されたモデルを名前順に返す。
func (b *Backend) Models() []core.ModelInfo {
	out := make([]core.ModelInfo, 0, len(b.models))
	for _, m := range b.models {
		out = append(out, core.ModelInfo{
			Spec: sched.ModelSpec{Name: m.Name, Remote: true, Slots: m.Slots, PrefillTPS: m.PrefillTPS,
				GenerateTPS: m.GenerateTPS, DefaultOutTk: min(m.MaxOutput, 1024)},
			CtxSize: m.CtxSize,
			State:   core.ModelReady,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Spec.Name < out[j].Spec.Name })
	return out
}

func (b *Backend) check(model string) error {
	if b.root.Err() != nil {
		return core.ErrClosed
	}
	if _, ok := b.models[model]; !ok {
		return &core.EngineError{Model: model, Reason: fmt.Sprintf("クラウドのモデル %q は登録されていません", model)}
	}
	return nil
}

// Load はクラウドでは何もしない。
func (b *Backend) Load(_ context.Context, model string) (time.Duration, error) {
	return 0, b.check(model)
}

// Unload はクラウドでは何もしない。
func (b *Backend) Unload(_ context.Context, model string) error { return b.check(model) }

// Events は何も知らせない。Close で閉じる。
func (b *Backend) Events() <-chan core.Event { return b.events }

// Close は実行中の通信を切る。
func (b *Backend) Close() error {
	b.once.Do(func() { b.stop(core.ErrClosed); close(b.events) })
	return nil
}
