package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"orcaport/internal/auth"
	"orcaport/internal/core"
)

// API は拡張API(docs/internal/管理API拡張.md)の中身。本体は internal/app が、
// 画面の開発用は devserver が実装する。nil なら拡張の経路は作らない。
type API interface {
	Extra() Extra
	Where(model string) string // "local" か "cloud"
	WhereReason(bundleID string) (reason, code string)
	// Watch は状態の版が変わらない変化(設定・停止条件・費用)を知らせる。
	Watch() (<-chan struct{}, func())

	History(limit int, before time.Time) (History, error)
	Usage(days int) (Usage, error)
	Settings() SettingsView
	PatchSettings(body []byte) (SettingsView, error)
	ModelList() []ModelDetail
	LoadModel(ctx context.Context, name string) error
	UnloadModel(ctx context.Context, name string) error
	Providers() []Provider
	CreateCompare(CompareRequest) (Compare, error)
	ApproveCompare(id string) (Compare, error)
	Compare(id string) (Compare, error)
	ChooseCompare(id, where string) (Compare, error)
	RemoteStatus(ctx context.Context) RemoteStatus
}

// Error は拡張APIが返す失敗。
type Error struct {
	Status  int               `json:"-"`
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// NewError は Error を作る。
func NewError(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

// Gate は停止条件。
type Gate struct {
	Local      bool         `json:"local"`
	Background bool         `json:"background"`
	Detail     string       `json:"detail"`
	Reasons    []GateReason `json:"reasons"`
}

// GateReason は止まっている理由の1つ。Code は game / temperature / schedule / manual。
type GateReason struct {
	Code   string            `json:"code"`
	Detail string            `json:"detail"`
	Vars   map[string]string `json:"vars,omitempty"` // 訳した文に差し込む値
}

// Issue は使えなくなった機能と理由。
type Issue struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// Setup は初回の案内に使う、足りないもの。
type Setup struct {
	EngineFound   bool     `json:"engineFound"`
	MissingModels []string `json:"missingModels"` // ファイルが無いモデル
	FirstRun      bool     `json:"firstRun"`      // モデルが1つも登録されていない
	NeedsRestart  bool     `json:"needsRestart"`
}

// Cost は今月のクラウド費用。
type Cost struct {
	Month    string  `json:"month"`
	Spent    float64 `json:"spent"`
	Limit    float64 `json:"limit"` // 0 は上限なし
	Currency string  `json:"currency"`
	Unknown  int     `json:"unknown"` // 価格が不明で合計に入らない件数
}

// Features は使える機能。
type Features struct {
	Cloud    bool     `json:"cloud"`
	Remote   bool     `json:"remote"`
	RPAC     bool     `json:"rpac"`
	GameMode bool     `json:"gameMode"`
	Store    string   `json:"store"`              // "persistent" か "memory"
	Problems []string `json:"problems,omitempty"` // 使えなくなった機能と理由
	Issues   []Issue  `json:"issues,omitempty"`   // Problems に符号を付けたもの
}

// Viewer は画面を見ている相手。
type Viewer struct {
	Role   string `json:"role"` // admin, queue, view
	Device string `json:"device"`
}

// Extra は状態に足す項目。無い機能は nil。
type Extra struct {
	Gate     *Gate     `json:"gate"`
	Cost     *Cost     `json:"cost"`
	Features *Features `json:"features"`
	Setup    *Setup    `json:"setup"`
	// ModelErrors はモデル名ごとの、直近のエラーの符号。
	ModelErrors map[string]string `json:"modelErrors,omitempty"`
}

// HistoryItem は終わった仕事1件。本文は含まない。
type HistoryItem struct {
	core.Record
	ErrCode string   `json:"errCode,omitempty"`
	Where   string   `json:"where"`
	Cost    *float64 `json:"cost"` // 不明は null。ローカルは 0
}

// History は新しい順の一覧。Next が空でなければ before に渡して続きを読む。
type History struct {
	Items []HistoryItem `json:"items"`
	Next  string        `json:"next"`
}

// UsageRow は日・アプリ・モデルごとの集計。
type UsageRow struct {
	Key          string   `json:"key"`
	Count        int      `json:"count"`
	PromptTokens int      `json:"promptTokens"`
	OutputTokens int      `json:"outputTokens"`
	Cost         *float64 `json:"cost"`             // 分かる分の合計。1件も分からなければ null
	UnknownCost  int      `json:"unknownCost"`      // 費用が不明な件数
	WaitMedianMs *int64   `json:"chatWaitMedianMs"` // 対話の仕事が無ければ null
	WaitP95Ms    *int64   `json:"chatWaitP95Ms"`
}

// Usage は集計。
type Usage struct {
	Days      int        `json:"days"`
	Currency  string     `json:"currency"`
	Total     UsageRow   `json:"total"`
	ByDay     []UsageRow `json:"byDay"`
	ByApp     []UsageRow `json:"byApp"`
	ByModel   []UsageRow `json:"byModel"`
	Truncated bool       `json:"truncated"` // 記録が多く、古い分を数えていない
}

// GameMode はゲーム中の停止。
type GameMode struct {
	Enabled      bool     `json:"enabled"`
	Apps         []string `json:"apps"`
	GraceSeconds int      `json:"graceSeconds"`
	Suggestion   []string `json:"suggestion,omitempty"` // 読み取り専用
}

// Window は裏方を動かしてよい時間帯。Days は 0(日)〜6(土)、空は毎日。
type Window struct {
	Days []int  `json:"days"`
	From string `json:"from"` // "23:00"
	To   string `json:"to"`
}

// Schedule は時間帯の設定。
type Schedule struct {
	Enabled    bool     `json:"enabled"`
	Background []Window `json:"background"`
}

// Thermal は温度の条件。
type Thermal struct {
	Enabled bool `json:"enabled"`
	StopC   int  `json:"stopC"`
	ResumeC int  `json:"resumeC"`
}

// Cloud はクラウドの設定。
type Cloud struct {
	Enabled       bool    `json:"enabled"`
	Policy        string  `json:"policy"` // saving, fast, quality
	MonthlyLimit  float64 `json:"monthlyLimit"`
	Currency      string  `json:"currency"`
	BatchDiscount bool    `json:"batchDiscount"`
}

// AppSetting はアプリごとの方針。
type AppSetting struct {
	App            string   `json:"app"`
	Class          string   `json:"class"` // auto, background, normal, interactive
	AllowExternal  bool     `json:"allowExternal"`
	AllowAutoRoute bool     `json:"allowAutoRoute"`
	RPAC           bool     `json:"rpac"`
	MonthlyLimit   *float64 `json:"monthlyLimit"`
}

// Remote はスマホの入口の設定。
type Remote struct {
	Enabled bool `json:"enabled"`
}

// Settings は画面から変えられる設定。
type Settings struct {
	Version           int               `json:"version"`
	GameMode          GameMode          `json:"gameMode"`
	Schedule          Schedule          `json:"schedule"`
	Thermal           Thermal           `json:"thermal"`
	KeepAwake         bool              `json:"keepAwake"`
	IdleUnloadMinutes int               `json:"idleUnloadMinutes"` // 0 は降ろさない
	Cloud             Cloud             `json:"cloud"`
	Apps              []AppSetting      `json:"apps"`
	Aliases           map[string]string `json:"aliases"`
	DefaultModel      string            `json:"defaultModel"`
	Remote            Remote            `json:"remote"`
}

// SettingsView は現在値と、変えると再起動が要る項目名。
type SettingsView struct {
	Settings
	RestartRequired []string `json:"restartRequired"`
}

// ModelDetail はモデル1つの詳細。
type ModelDetail struct {
	Name      string          `json:"name"`
	Where     string          `json:"where"`
	State     core.ModelState `json:"state"`
	VRAMMB    int             `json:"vramMB"`
	CtxSize   int             `json:"ctxSize"`
	LastError string          `json:"lastError"`
	ErrorCode string          `json:"errorCode,omitempty"`
	Aliases   []string        `json:"aliases"`
}

// CloudModel は接続先のモデルと価格(100万トークンあたり)。不明は null。
type CloudModel struct {
	Name     string   `json:"name"`
	Upstream string   `json:"upstream"`
	Input    *float64 `json:"input"`
	Output   *float64 `json:"output"`
	Currency string   `json:"currency"`
}

// Provider は接続先。鍵の値は含まない。
type Provider struct {
	Name       string       `json:"name"`
	Kind       string       `json:"kind"`
	Registered bool         `json:"registered"`
	Last4      string       `json:"last4"`
	Command    string       `json:"command"` // 鍵を登録するコマンドの案内
	Models     []CloudModel `json:"models"`
}

// CompareRequest はお試し比較の依頼。
type CompareRequest struct {
	BundleID   string `json:"bundleId"`
	CloudModel string `json:"cloudModel"`
	Samples    int    `json:"samples"`
}

// CompareSide は片方の結果。
type CompareSide struct {
	Done    bool     `json:"done"`
	Content string   `json:"content"`
	Error   string   `json:"error"`
	Ms      int64    `json:"ms"`
	Cost    *float64 `json:"cost"`
}

// CompareItem は比較の1件。
type CompareItem struct {
	ID    string      `json:"id"`
	Local CompareSide `json:"local"`
	Cloud CompareSide `json:"cloud"`
}

// Span は幅。
type Span struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// Compare はお試し比較。State は draft, running, done, expired。
type Compare struct {
	ID         string        `json:"id"`
	BundleID   string        `json:"bundleId"`
	LocalModel string        `json:"localModel"`
	CloudModel string        `json:"cloudModel"`
	State      string        `json:"state"`
	Estimate   *float64      `json:"estimate"` // 試し分のクラウドの見積もり
	Currency   string        `json:"currency"`
	Items      []CompareItem `json:"items"`
	Remaining  int           `json:"remaining"`
	LocalMs    *Span         `json:"localMs"` // 残り全部の見込み
	CloudMs    *Span         `json:"cloudMs"`
	CloudCost  *Span         `json:"cloudCost"`
	Choice     string        `json:"choice"`
}

// RemoteStatus はスマホの入口と Tailscale の状態。
type RemoteStatus struct {
	Enabled   bool   `json:"enabled"`
	Listening bool   `json:"listening"`
	Port      int    `json:"port"`
	Installed bool   `json:"installed"`
	LoggedIn  bool   `json:"loggedIn"`
	State     string `json:"state"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Error     string `json:"error"`
	Commands  struct {
		On     string `json:"on"`
		Status string `json:"status"`
		Off    string `json:"off"`
	} `json:"commands"`
}

func viewer(r *http.Request) Viewer {
	if p, ok := auth.FromContext(r.Context()); ok && p.Role != auth.RoleAdmin {
		return Viewer{Role: p.Role.String(), Device: p.Name}
	}
	return Viewer{Role: "admin"}
}

func apiReply[T any](w http.ResponseWriter, v T, err error) {
	if err == nil {
		reply(w, http.StatusOK, v)
		return
	}
	var e *Error
	if errors.As(err, &e) {
		reply(w, e.Status, map[string]*Error{"error": e})
		return
	}
	engineFail(w, err)
}

func readJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "リクエストが大きすぎます")
		return nil, false
	}
	return b, true
}

func (s *server) routes(mux *http.ServeMux, a API) {
	mux.HandleFunc("GET /admin/api/history", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 50
		}
		var before time.Time
		if v := r.URL.Query().Get("before"); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				fail(w, http.StatusBadRequest, "before は時刻(RFC3339)で指定してください")
				return
			}
			before = t
		}
		h, err := a.History(min(limit, 500), before)
		apiReply(w, h, err)
	})
	mux.HandleFunc("GET /admin/api/usage", func(w http.ResponseWriter, r *http.Request) {
		days, _ := strconv.Atoi(r.URL.Query().Get("days"))
		if days <= 0 {
			days = 30
		}
		u, err := a.Usage(min(days, 366))
		apiReply(w, u, err)
	})
	mux.HandleFunc("GET /admin/api/settings", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, a.Settings())
	})
	mux.HandleFunc("PATCH /admin/api/settings", func(w http.ResponseWriter, r *http.Request) {
		if b, ok := readJSONBody(w, r); ok {
			v, err := a.PatchSettings(b)
			apiReply(w, v, err)
		}
	})
	mux.HandleFunc("GET /admin/api/models", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"models": a.ModelList()})
	})
	model := func(op func(context.Context, string) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var q struct{}
			if !decode(w, r, &q) {
				return
			}
			err := op(r.Context(), r.PathValue("name"))
			apiReply(w, map[string]any{"models": a.ModelList()}, err)
		}
	}
	mux.HandleFunc("POST /admin/api/models/{name}/load", model(a.LoadModel))
	mux.HandleFunc("POST /admin/api/models/{name}/unload", model(a.UnloadModel))
	mux.HandleFunc("GET /admin/api/cloud/providers", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]any{"providers": a.Providers()})
	})
	mux.HandleFunc("POST /admin/api/compare", func(w http.ResponseWriter, r *http.Request) {
		var q CompareRequest
		if decode(w, r, &q) {
			v, err := a.CreateCompare(q)
			apiReply(w, v, err)
		}
	})
	mux.HandleFunc("POST /admin/api/compare/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		var q struct{}
		if decode(w, r, &q) {
			v, err := a.ApproveCompare(r.PathValue("id"))
			apiReply(w, v, err)
		}
	})
	mux.HandleFunc("GET /admin/api/compare/{id}", func(w http.ResponseWriter, r *http.Request) {
		// 本文を返すのはこのPCの画面だけ
		if viewer(r).Role != "admin" {
			fail(w, http.StatusForbidden, "このPCからだけ使えます")
			return
		}
		v, err := a.Compare(r.PathValue("id"))
		apiReply(w, v, err)
	})
	mux.HandleFunc("POST /admin/api/compare/{id}/choose", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Where string `json:"where"`
		}
		if decode(w, r, &q) {
			v, err := a.ChooseCompare(r.PathValue("id"), q.Where)
			apiReply(w, v, err)
		}
	})
	mux.HandleFunc("GET /admin/api/remote/status", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, a.RemoteStatus(r.Context()))
	})
}
