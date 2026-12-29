package rpac

import (
	"math"
	"time"
)

// Rates は通常の入力1トークンを1としたクラウドの料金倍率。
type Rates struct {
	CacheRead  float64
	CacheWrite float64
	Output     float64
}

// BreakEven は、キャッシュが有効な会話を before トークンから after トークンへ
// 切り替えたとき、切り替えの依頼の後に何回続けば元が取れるかを返す。
// summary は要約の長さ。cloudSummary なら要約作成の料金(before の読み込みと出力)も含む。
// 元が取れないときは math.MaxInt。
func BreakEven(before, after, summary int, r Rates, cloudSummary bool) int {
	gain := r.CacheRead * float64(before-after)
	if gain <= 0 {
		return math.MaxInt
	}
	extra := r.CacheWrite*float64(after) - r.CacheRead*float64(before)
	if cloudSummary {
		extra += r.CacheRead*float64(before) + r.Output*float64(summary)
	}
	return max(int(math.Ceil(extra/gain-1e-9)), 0)
}

// CloudPolicy はクラウドで使うときの判断材料。提供元ごとに呼び出し側が与える。
type CloudPolicy struct {
	Rates        Rates
	CacheTTL     time.Duration
	Idle         time.Duration // 前回の依頼からの時間。不明なら0
	Remaining    int           // この後続きそうな回数。不明なら0
	NearLimit    float64       // 上限接近とみなす割合(初期値0.9)
	CloudSummary bool          // 要約をクラウドで作ったか
}

// 切り替える理由。
const (
	ReasonExpired   = "cache-expired"
	ReasonNearLimit = "near-limit"
	ReasonPaysOff   = "pays-off"
)

// ShouldSwitch はまだ使っていない要約に切り替えてよいかを判定する。空なら切り替えない。
func ShouldSwitch(p CloudPolicy, before, after, summary, limit int) string {
	near := p.NearLimit
	if near <= 0 {
		near = 0.9
	}
	switch {
	case p.CacheTTL > 0 && p.Idle > p.CacheTTL && after < before:
		return ReasonExpired
	case float64(before) >= near*float64(limit):
		return ReasonNearLimit
	case p.Remaining > 0 && p.Remaining >= BreakEven(before, after, summary, p.Rates, p.CloudSummary):
		return ReasonPaysOff
	}
	return ""
}
