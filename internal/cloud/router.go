package cloud

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Policy は選び方の方針。
type Policy string

const (
	PolicySave    Policy = "save" // 節約(既定)
	PolicyFast    Policy = "fast"
	PolicyQuality Policy = "quality"
)

// Candidate は実行先の候補。
type Candidate struct {
	Model         string
	Cloud         bool // 外部に送る
	CtxSize       int  // 0 は不明
	Images, Tools bool
	ETA           time.Duration // 完了までの見込み
	Cost          *int64        // クラウドの今回の見積もり。nil は不明。ローカルは 0 とみなす
	Quality       int           // 大きいほど高品質
	Runs, Fails   int           // このアプリの同じ種類の仕事の実績
}

// RouteRequest は振り分ける仕事。
type RouteRequest struct {
	Model         string // アプリが指定した名前
	AutoApp       bool   // 利用者が自動選択を許可したアプリ
	AllowExternal bool   // 外部送信の許可
	PromptTokens  int
	OutputTokens  int
	NeedImages    bool
	NeedTools     bool
	Policy        Policy
	Pinned        string // この束・会話で使っている実行先。空は未定
	BudgetLeft    *int64 // nil は上限なし
}

// Decision は振り分けの結果。
type Decision struct {
	OK     bool
	Model  string
	Cloud  bool
	Reason string
}

// IsAuto は自動で選ぶ別名か。
func IsAuto(model string) bool {
	return model == "auto" || strings.HasPrefix(model, "auto-") || strings.HasPrefix(model, "auto:")
}

// unfit は必須条件に合わない理由を返す。
func unfit(r RouteRequest, c Candidate) string {
	switch {
	case c.Cloud && !r.AllowExternal:
		return "外部送信が許可されていない"
	case c.CtxSize > 0 && r.PromptTokens+r.OutputTokens > c.CtxSize:
		return "文脈の長さが足りない"
	case r.NeedImages && !c.Images:
		return "画像に対応していない"
	case r.NeedTools && !c.Tools:
		return "ツールに対応していない"
	case c.Cloud && r.BudgetLeft != nil && c.Cost == nil:
		return "価格が不明で費用の上限を守れない"
	case c.Cloud && r.BudgetLeft != nil && *c.Cost > *r.BudgetLeft:
		return "費用の残りが足りない"
	}
	return ""
}

// Route は実行先を選ぶ。入出力も時計も持たない。
// 必須条件 → 実績 → 方針の順に絞る。
func Route(r RouteRequest, candidates []Candidate) Decision {
	find := func(name string) (Candidate, bool) {
		// 同じ名前が2つあれば、安全側としてクラウドの方を見る。
		var found Candidate
		ok := false
		for _, c := range candidates {
			if c.Model == name && (!ok || c.Cloud) {
				found, ok = c, true
			}
		}
		return found, ok
	}
	fixed := func(name, why string) Decision {
		c, ok := find(name)
		if !ok {
			return Decision{Reason: fmt.Sprintf("%sの %q が見つかりません", why, name)}
		}
		if u := unfit(r, c); u != "" {
			return Decision{Reason: fmt.Sprintf("%sの %q は使えません: %s", why, name, u)}
		}
		return Decision{OK: true, Model: c.Model, Cloud: c.Cloud, Reason: why + "をそのまま使います"}
	}
	if !IsAuto(r.Model) && !r.AutoApp {
		if r.Pinned != "" && r.Pinned != r.Model {
			return fixed(r.Model, "アプリが指定したモデル(前回と異なる)")
		}
		return fixed(r.Model, "アプリが指定したモデル")
	}
	if r.Pinned != "" {
		return fixed(r.Pinned, "会話・束の途中で使っている実行先")
	}

	var fit []Candidate
	var rejected []string
	for _, c := range candidates {
		if IsAuto(c.Model) {
			continue
		}
		if x, _ := find(c.Model); x.Cloud != c.Cloud {
			continue
		}
		if u := unfit(r, c); u != "" {
			rejected = append(rejected, c.Model+": "+u)
		} else {
			fit = append(fit, c)
		}
	}
	if len(fit) == 0 {
		slices.Sort(rejected)
		return Decision{Reason: "条件に合う実行先がありません(" + strings.Join(rejected, " / ") + ")"}
	}
	good := slices.DeleteFunc(slices.Clone(fit), func(c Candidate) bool { return c.Runs >= 3 && c.Fails*5 > c.Runs })
	note := ""
	if len(good) == 0 {
		good, note = fit, "(どれも過去に失敗が多い)"
	} else if len(good) < len(fit) {
		note = "(過去に失敗が多い実行先は除外)"
	}
	cost := func(c Candidate) int64 {
		switch {
		case !c.Cloud:
			return 0
		case c.Cost == nil:
			return 1<<63 - 1
		}
		return *c.Cost
	}
	cmp := func(a, b int64) int {
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		}
		return 0
	}
	best := slices.MinFunc(good, func(a, b Candidate) int {
		byCost, byTime := cmp(cost(a), cost(b)), cmp(int64(a.ETA), int64(b.ETA))
		local := 0 // 同点なら外へ送らない方
		if a.Cloud != b.Cloud {
			local = 1
			if !a.Cloud {
				local = -1
			}
		}
		keys := []int{byCost, local, byTime}
		switch r.Policy {
		case PolicyFast:
			keys = []int{byTime, byCost, local}
		case PolicyQuality:
			keys = []int{cmp(int64(b.Quality), int64(a.Quality)), byCost, local, byTime}
		}
		for _, k := range keys {
			if k != 0 {
				return k
			}
		}
		return strings.Compare(a.Model, b.Model)
	})
	why := map[Policy]string{PolicyFast: "速さを優先し、完了が最も早い見込み", PolicyQuality: "品質を優先し、最も高性能"}[r.Policy]
	if why == "" {
		why = "節約を優先し、費用が最も小さい"
	}
	where := "このPC内"
	if best.Cloud {
		where = "クラウド"
	}
	return Decision{OK: true, Model: best.Model, Cloud: best.Cloud,
		Reason: fmt.Sprintf("%sため %q(%s)を選びました%s", why, best.Model, where, note)}
}

// Output は格上げ判定にかける出力。
type Output struct {
	Content      string
	FinishReason string
	ToolCalls    int
	WantJSON     bool
}

// CheckOutput は失敗とみなして上位でやり直すべきかを返す。
// 外部送信の可否は判断しない。やり直し先は Route で選ぶ。
func CheckOutput(o Output) (reason string, escalate bool) {
	s := strings.TrimSpace(o.Content)
	switch {
	case o.FinishReason == "length":
		return "出力が途中で切れました", true
	case o.ToolCalls > 0:
		return "", false
	case s == "":
		return "出力が空です", true
	case o.WantJSON && !json.Valid([]byte(s)):
		return "指定された形式(JSON)になっていません", true
	case repeats(s):
		return "同じ文が繰り返されています", true
	}
	return "", false
}

// repeats は同じ文か語句が末尾や途中で続けて繰り返されているか。
func repeats(s string) bool {
	parts := strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune("。！？\n.!?", r) })
	prev, n := "", 0
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == prev {
			n++
		} else {
			prev, n = p, 1
		}
		// 短い行(表や記号)の繰り返しは数えない。
		if n >= 4 && len([]rune(p)) >= 6 {
			return true
		}
	}
	// 句点のない繰り返し: 末尾が周期 d で60文字以上、6回以上続く。
	r := []rune(s)
	for d := 2; d <= 100 && d*6 <= len(r); d++ {
		run := 0
		for i := len(r) - 1; i >= d && r[i] == r[i-d]; i-- {
			run++
		}
		if run+d >= max(6*d, 60) && len(slices.Compact(slices.Sorted(slices.Values(r[len(r)-d:])))) > 2 {
			return true
		}
	}
	return false
}
