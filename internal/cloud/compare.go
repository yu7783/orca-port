package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"
)

type sinkKey struct{}

// WithUsageSink は、この ctx で実行した Do の使用量と費用を fn に渡す。
// すでに渡し先があれば、両方に渡す。
func WithUsageSink(ctx context.Context, fn func(UsageReport)) context.Context {
	if prev, ok := ctx.Value(sinkKey{}).(func(UsageReport)); ok {
		next := fn
		fn = func(r UsageReport) { prev(r); next(r) }
	}
	return context.WithValue(ctx, sinkKey{}, fn)
}

// Exec は1件を実行する。順番待ちに通す側が用意し、ctx の値を Backend.Do まで引き継ぐこと。
type Exec func(ctx context.Context, model string, body []byte) (*http.Response, error)

// CompareConfig はお試し比較の条件。
type CompareConfig struct {
	App, Bundle            string
	LocalModel, CloudModel string
	Items                  int           // 両方で試す件数。既定 3
	Total                  int           // 束の全件数。0 は不明
	TTL                    time.Duration // 本文を残す時間。既定 1時間
	// Estimate はクラウドの1件の見積もり。false は価格が不明。
	Estimate func(model string, body []byte) (int64, bool)
	Now      func() time.Time
}

// Side は片方の実行結果。
type Side struct {
	Done      bool
	Content   string // 期限が過ぎると消える
	ToolCalls string
	Err       string
	Elapsed   time.Duration
	Cost      *int64 // ローカルは 0。nil は不明
}

// TrialItem は1件の比較。
type TrialItem struct {
	ID           string
	Local, Cloud Side
}

// Range は幅。
type Range struct{ Min, Max int64 }

// CompareReport は比較の一覧と、残り全件の見込み。
type CompareReport struct {
	Items     []TrialItem
	Remaining int // 見込みの対象の件数。0 は不明か残りなし
	// 残り全件を順に1件ずつ実行した場合の幅。実績がなければ nil。
	LocalTime, CloudTime *Range // 単位は time.Duration
	CloudCost            *Range // 通貨の100万分の1
	Expired              bool
}

type trial struct {
	TrialItem
	body          []byte
	local, remote bool // 開始済み
}

// Compare は束の最初の数件をローカルとクラウドで試して比べる。本文はメモリだけに置く。
type Compare struct {
	mu       sync.Mutex
	cfg      CompareConfig
	items    []*trial
	approved bool
	expired  bool
	expires  time.Time
	timer    *time.Timer
}

// Estimate は CompareConfig.Estimate にそのまま使える、予約と同じ式の見積もり。
func (b *Backend) Estimate(model string, body []byte) (int64, bool) {
	m, ok := b.models[model]
	if !ok {
		return 0, false
	}
	price, ok := b.opt.Prices.Lookup(b.providers[m.Provider].Provider, m.Upstream, b.opt.Now())
	if !ok {
		return 0, false
	}
	out := m.MaxOutput
	if f, err := parseObject(body); err == nil {
		if v := max(f.int("max_tokens"), f.int("max_completion_tokens")); v > 0 {
			out = v
		}
	}
	return price.estimate(estimateTokens(body), out), true
}

// NewCompare は比較を始める。
func NewCompare(cfg CompareConfig) *Compare {
	if cfg.Items <= 0 {
		cfg.Items = 3
	}
	if cfg.TTL <= 0 {
		cfg.TTL = time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	c := &Compare{cfg: cfg, expires: cfg.Now().Add(cfg.TTL)}
	c.timer = time.AfterFunc(cfg.TTL, c.Clear)
	return c
}

var (
	ErrNotApproved = errors.New("利用者の許可がないため、クラウドへは送りません")
	ErrTrialGone   = errors.New("この比較は使えません(期限切れ、実行済み、または対象外)")
)

// Add は試す対象を加える。件数が埋まっていれば false。
func (c *Compare) Add(id string, body []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone() || c.approved || len(c.items) >= c.cfg.Items || c.find(id) != nil {
		return false
	}
	f, err := parseObject(body)
	if err != nil {
		return false
	}
	f.set("stream", json.RawMessage("false"))
	f.del("stream_options")
	c.items = append(c.items, &trial{TrialItem: TrialItem{ID: id}, body: f.bytes()})
	return true
}

// CloudEstimate は許可の画面に出す、試し分のクラウドの見積もり合計。
func (c *Compare) CloudEstimate() (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.estimate()
}

func (c *Compare) estimate() (sum int64, ok bool) {
	if c.cfg.Estimate == nil {
		return 0, false
	}
	for _, t := range c.items {
		v, ok := c.cfg.Estimate(c.cfg.CloudModel, t.body)
		if !ok {
			return 0, false
		}
		sum += v
	}
	return sum, true
}

// Approve は利用者の許可を記録する。budgetLeft(Ledger.Remaining の値、上限なしは nil)に
// 試し分が収まらなければ許可しない。実際の確保は Do が1件ごとに Ledger で行う。
func (c *Compare) Approve(budgetLeft *int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone() || len(c.items) == 0 {
		return ErrTrialGone
	}
	if budgetLeft != nil {
		sum, ok := c.estimate()
		if !ok {
			return &LimitError{"価格が不明なため、費用の上限を守れません"}
		}
		if sum > *budgetLeft {
			return &LimitError{"費用の残りが試し比較の見積もりに足りません"}
		}
	}
	c.approved = true
	return nil
}

// Run は1件を片側で実行する。同じ件の同じ側は1回だけ。
func (c *Compare) Run(ctx context.Context, id string, cloudSide bool, exec Exec) error {
	c.mu.Lock()
	t := c.find(id)
	switch {
	case c.gone() || t == nil:
		c.mu.Unlock()
		return ErrTrialGone
	case cloudSide && !c.approved:
		c.mu.Unlock()
		return ErrNotApproved
	case cloudSide && t.remote || !cloudSide && t.local:
		c.mu.Unlock()
		return ErrTrialGone
	}
	model := c.cfg.LocalModel
	if cloudSide {
		t.remote, model = true, c.cfg.CloudModel
	} else {
		t.local = true
	}
	body := slices.Clone(t.body)
	c.mu.Unlock()

	side := Side{Done: true}
	if f, err := parseObject(body); err == nil {
		f.set("model", marshal(model))
		body = f.bytes()
	}
	if cloudSide {
		ctx = WithCaller(ctx, Caller{App: c.cfg.App, Bundle: c.cfg.Bundle, AllowExternal: true})
		ctx = WithUsageSink(ctx, func(r UsageReport) { side.Cost = r.Cost })
	} else {
		side.Cost = new(int64)
	}
	start := c.cfg.Now()
	res, err := exec(ctx, model, body)
	if err == nil {
		var raw []byte
		raw, err = io.ReadAll(io.LimitReader(res.Body, maxBody))
		res.Body.Close()
		var v struct {
			Choices []struct {
				Message struct {
					Content string          `json:"content"`
					Calls   json.RawMessage `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		switch {
		case err != nil:
		case res.StatusCode != 200:
			err = errors.New(errorMessage(raw))
		case json.Unmarshal(raw, &v) != nil || len(v.Choices) == 0:
			err = errors.New("応答を読み取れません")
		default:
			side.Content, side.ToolCalls = v.Choices[0].Message.Content, string(v.Choices[0].Message.Calls)
		}
	}
	side.Elapsed = c.cfg.Now().Sub(start)
	if err != nil {
		side.Err = err.Error()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone() {
		return ErrTrialGone
	}
	if cloudSide {
		t.Cloud = side
	} else {
		t.Local = side
	}
	return err
}

func errorMessage(raw []byte) string {
	var v struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &v) == nil && v.Error.Message != "" {
		return v.Error.Message
	}
	return "実行に失敗しました"
}

// Report は比較の結果と残りの見込み。
func (c *Compare) Report() CompareReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := CompareReport{Expired: c.gone()}
	if c.cfg.Total > 0 {
		r.Remaining = max(c.cfg.Total-len(c.items), 0)
	}
	add := func(g **Range, v int64) {
		if *g == nil {
			*g = &Range{v, v}
		}
		(*g).Min, (*g).Max = min((*g).Min, v), max((*g).Max, v)
	}
	unknownCost := false
	for _, t := range c.items {
		r.Items = append(r.Items, t.TrialItem)
		if t.Local.Done && t.Local.Err == "" {
			add(&r.LocalTime, int64(t.Local.Elapsed))
		}
		if t.Cloud.Done && t.Cloud.Err == "" {
			add(&r.CloudTime, int64(t.Cloud.Elapsed))
			if t.Cloud.Cost == nil {
				unknownCost = true
			} else {
				add(&r.CloudCost, *t.Cloud.Cost)
			}
		}
	}
	if unknownCost {
		r.CloudCost = nil
	}
	for _, g := range []*Range{r.LocalTime, r.CloudTime, r.CloudCost} {
		if g != nil {
			g.Min, g.Max = g.Min*int64(r.Remaining), g.Max*int64(r.Remaining)
		}
	}
	return r
}

// find は mu を持って呼ぶ。
func (c *Compare) find(id string) *trial {
	for _, t := range c.items {
		if t.ID == id {
			return t
		}
	}
	return nil
}

// gone は期限切れを調べ、過ぎていれば本文を消す。mu を持って呼ぶ。
func (c *Compare) gone() bool {
	if !c.expired && !c.cfg.Now().Before(c.expires) {
		c.wipe()
	}
	return c.expired
}

func (c *Compare) wipe() {
	c.expired = true
	for _, t := range c.items {
		t.body = nil
		t.Local.Content, t.Local.ToolCalls, t.Cloud.Content, t.Cloud.ToolCalls = "", "", "", ""
	}
}

// Clear は本文をすぐ消す。
func (c *Compare) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer.Stop()
	c.wipe()
}
