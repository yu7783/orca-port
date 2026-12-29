package cloud

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"time"
)

// Rates は100万トークンあたりの価格。
type Rates struct {
	Input        float64 `json:"input"`
	CacheRead    float64 `json:"cacheRead"`
	CacheWrite   float64 `json:"cacheWrite"`
	CacheWrite1h float64 `json:"cacheWrite1h,omitempty"` // 0 なら CacheWrite と同じ
	Output       float64 `json:"output"`
}

// Price は1モデルの価格。
type Price struct {
	Provider string `json:"provider"` // 接続先の名前か種類
	Model    string `json:"model"`    // 提供元のモデル ID
	Rates
	Currency string `json:"currency"`
	Checked  string `json:"checked"` // 確認した日
	Source   string `json:"source"`
	// LongOver を超える入力の要求は、全体が Long の価格になる。
	LongOver int    `json:"longOver,omitempty"`
	Long     *Rates `json:"long,omitempty"`
	// 期限(YYYY-MM-DD、両端を含む)。範囲外は価格不明。
	ValidFrom  string `json:"validFrom,omitempty"`
	ValidUntil string `json:"validUntil,omitempty"`
	// UncachedIsWrite は書き込み量が報告されない提供元向け。
	// キャッシュから読まれなかった入力をすべて書き込みの価格で数える。
	UncachedIsWrite bool `json:"uncachedIsWrite,omitempty"`
}

// PriceTable は価格表。
type PriceTable []Price

//go:embed prices.json
var bundledPrices []byte

// DefaultPrices は同梱の prices.json(公式の価格ページで確認した値)。
func DefaultPrices() (PriceTable, error) { return ParsePrices(bundledPrices) }

// LoadPrices は価格の設定ファイルを読む。
func LoadPrices(path string) (PriceTable, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePrices(b)
}

// ParsePrices は価格表を検査して読む。
func ParsePrices(b []byte) (PriceTable, error) {
	var t PriceTable
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("価格表を読めません: %w", err)
	}
	for _, p := range t {
		r := []Rates{p.Rates}
		if p.Long != nil {
			r = append(r, *p.Long)
		}
		for _, x := range r {
			// 0 や書き忘れを無料と扱わない。
			if x.Input <= 0 || x.Output <= 0 || x.CacheRead <= 0 || x.CacheWrite <= 0 || x.CacheWrite1h < 0 {
				return nil, fmt.Errorf("価格表の %s/%s に0以下か未記入の価格があります", p.Provider, p.Model)
			}
		}
		if p.Currency == "" || p.Checked == "" || p.Provider == "" || p.Model == "" {
			return nil, fmt.Errorf("価格表の %s/%s に通貨か確認日がありません", p.Provider, p.Model)
		}
	}
	return t, nil
}

// Lookup は今の価格を返す。接続先の名前の行を、種類の行より優先する。
// 互換サーバーは名前の行だけを使う。
func (t PriceTable) Lookup(p Provider, model string, now time.Time) (Price, bool) {
	day := now.UTC().Format("2006-01-02")
	for _, want := range []string{p.Name, string(p.Kind)} {
		// 公式の口ではない URL に、公式の価格を当てない。
		if want == string(p.Kind) && want != p.Name && (p.Kind == Compatible || p.BaseURL != "" && p.BaseURL != defaultBase[p.Kind]) {
			continue
		}
		for _, x := range t {
			if x.Provider == want && x.Model == model && (x.ValidFrom == "" || day >= x.ValidFrom) && (x.ValidUntil == "" || day <= x.ValidUntil) {
				return x, true
			}
		}
	}
	return Price{}, false
}

func (p Price) rates(input int) Rates {
	if p.Long != nil && p.LongOver > 0 && input > p.LongOver {
		return *p.Long
	}
	return p.Rates
}

// estimate は予約する額(通貨の100万分の1)。入力は最も高い単価で数える。
func (p Price) estimate(input, output int) int64 {
	r := p.rates(input)
	in := max(r.Input, r.CacheRead, r.CacheWrite, r.CacheWrite1h)
	return int64(math.Ceil(float64(input)*in + float64(output)*r.Output))
}

// Usage は実績のトークン数。Input はキャッシュの読み書きを含む全入力。
type Usage struct {
	Input, CacheRead, CacheWrite, CacheWrite1h, Output int
}

// Cost は実績の費用(通貨の100万分の1)。
func (p Price) Cost(u Usage) int64 {
	r := p.rates(u.Input)
	read := max(u.CacheRead, 0)
	write := max(u.CacheWrite, 0)
	plain := max(u.Input-read-write, 0)
	if p.UncachedIsWrite && write == 0 {
		write, plain = plain, 0
	}
	h1 := min(max(u.CacheWrite1h, 0), write)
	w1 := r.CacheWrite1h
	if w1 == 0 {
		w1 = r.CacheWrite
	}
	v := float64(plain)*r.Input + float64(read)*r.CacheRead + float64(write-h1)*r.CacheWrite +
		float64(h1)*w1 + float64(max(u.Output, 0))*r.Output
	return int64(math.Ceil(v - 1e-6))
}

// wireUsage は OpenAI 互換の usage。
type wireUsage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Total      int `json:"total_tokens"`
	Details    struct {
		Cached int `json:"cached_tokens"`
		Write  int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
}

func (w *wireUsage) usage() *Usage {
	if w == nil || w.Prompt == 0 && w.Completion == 0 && w.Total == 0 {
		return nil
	}
	// 思考のトークンが completion に含まれない提供元があっても、少なく数えない。
	return &Usage{Input: w.Prompt, CacheRead: w.Details.Cached, CacheWrite: w.Details.Write,
		Output: max(w.Completion, w.Total-w.Prompt)}
}

// UsageReport は1回の実行の記録。本文は含めない。
type UsageReport struct {
	App, Bundle, Model, Provider string
	Usage                        *Usage // nil は実績が分からない
	Cost                         *int64 // 通貨の100万分の1。nil は不明(0 ではない)
	Currency                     string
	Estimated                    bool // Cost が実績ではなく見積もり
}

// meter は1回の実行の費用を精算する。2回目以降の精算は無視する。
type meter struct {
	b        *Backend
	id       string
	key      string
	price    Price
	priced   bool
	estimate int64
	report   UsageReport
	closed   bool
	pending  bool
	sink     func(UsageReport)
}

func (m *meter) release() {
	if m.closed {
		return
	}
	m.closed = true
	if m.id != "" {
		m.b.opt.Ledger.Release(m.id)
	}
}

func (m *meter) settle(u *Usage) *int64 {
	defer m.notify()
	if m.closed {
		return m.report.Cost
	}
	m.closed, m.pending = true, true
	r := &m.report
	r.Usage = u
	if m.priced {
		v := m.estimate
		if u != nil {
			v = m.price.Cost(*u)
		} else {
			r.Estimated = true
		}
		r.Cost, r.Currency = &v, m.price.Currency
	}
	if m.id != "" {
		var v int64
		if r.Cost != nil {
			v = *r.Cost
		}
		// 書けなかった場合、予約が残るので少なく数えることはない。
		m.b.opt.Ledger.Settle(m.id, v)
	}
	return r.Cost
}

func (m *meter) notify() {
	if !m.pending {
		return
	}
	m.pending = false
	if m.b.opt.OnUsage != nil {
		m.b.opt.OnUsage(m.report)
	}
	if m.sink != nil {
		m.sink(m.report)
	}
}
