package rpac

// Config は圧縮の設定。ゼロ値の項目には初期値を使う。
type Config struct {
	Layers       int     // RAC の層の数(初期値3)
	RACFraction  float64 // 要約全体に使う割合(文脈長比、初期値0.15)
	FactFraction float64 // 重要語句の一覧の割合(初期値0.05)
	NCFraction   float64 // 直近の原文の目安(文脈長比、0.3〜0.5、初期値0.35)
	NCMin        int     // 直近の原文の下限(初期値4000)
	Trigger      float64 // 裏で圧縮を始める割合(上限比、初期値0.7)
	MinMove      float64 // 一度に動かす最小量(上限比、初期値0.1)
	SearchTokens int     // 検索で添える量の上限(初期値は文脈長の1割、最大2000)
	SearchHits   int     // 検索で添える件数の上限(初期値5)
	NoSearch     bool
}

func (c Config) defaults(ctxTokens int) Config {
	def := func(p *float64, v float64) {
		if *p <= 0 {
			*p = v
		}
	}
	def(&c.RACFraction, 0.15)
	def(&c.FactFraction, 0.05)
	def(&c.NCFraction, 0.35)
	def(&c.Trigger, 0.7)
	def(&c.MinMove, 0.1)
	c.NCFraction = min(max(c.NCFraction, 0.3), 0.5)
	if c.Layers <= 0 {
		c.Layers = 3
	}
	if c.NCMin <= 0 {
		c.NCMin = 4000
	}
	if c.SearchTokens <= 0 {
		c.SearchTokens = min(ctxTokens/10, 2000)
	}
	if c.SearchHits <= 0 {
		c.SearchHits = 5
	}
	return c
}

// budgets は1回の依頼で使う量の割り当て。
type budgets struct {
	limit, rac, layer, block, facts, ncTarget, ncMin, ncMax int
}

const recordOverhead = 200 // 記録の枠と注意書きの分

func (c Config) budgets(ctxTokens, reserve, pac int) budgets {
	b := budgets{limit: ctxTokens - reserve}
	b.rac = int(c.RACFraction * float64(ctxTokens))
	b.layer = max(b.rac/c.Layers, 40)
	b.block = b.layer / 2
	b.facts = int(c.FactFraction * float64(ctxTokens))
	search := c.SearchTokens
	if c.NoSearch {
		search = 0
	}
	b.ncMax = max(b.limit-pac-b.layer*c.Layers-b.facts-search-recordOverhead, 0)
	b.ncTarget = min(max(int(c.NCFraction*float64(ctxTokens)), c.NCMin), b.ncMax)
	b.ncMin = min(c.NCMin, b.ncMax)
	return b
}

// unitStarts は切ってよい位置(各まとまりの先頭の添字)を返す。
// ツールの呼び出しと結果は同じまとまりになる。
func unitStarts(msgs []Message) []int {
	first := make([]int, len(msgs)) // このメッセージが一緒にいるべき最も前の添字
	calls := map[string]int{}
	for i, m := range msgs {
		first[i] = i
		for _, id := range m.CallIDs {
			calls[id] = i
		}
		if m.isResult() {
			if j, ok := calls[m.ToolCallID]; ok {
				first[i] = j
			} else if i > 0 {
				first[i] = i - 1
			}
		}
	}
	var starts []int
	low := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		low = min(low, first[i])
		if low >= i {
			starts = append(starts, i)
		}
	}
	for l, r := 0, len(starts)-1; l < r; l, r = l+1, r-1 {
		starts[l], starts[r] = starts[r], starts[l]
	}
	return starts
}

// Partition は会話の分け方。添字は入力の messages を指す。
type Partition struct {
	PAC []int // system / developer。どこにあっても変えずに送る
	Old []int // 要約に回す分
	NC  []int // 原文のまま残す分
	Cut int   // NC が始まる添字
}

// Split は messages を PAC・要約対象・NC に分ける。副作用はない。
// ctxTokens はモデルの文脈長、reserve は返答用に空ける量、toolTokens はツール定義の量。
func Split(msgs []Message, toolTokens, ctxTokens, reserve int, cfg Config) Partition {
	cfg = cfg.defaults(ctxTokens)
	pac := toolTokens
	for _, m := range msgs {
		if m.pinned() {
			pac += m.Tokens()
		}
	}
	cut := cutPoint(msgs, cfg.budgets(ctxTokens, reserve, pac))
	p := Partition{Cut: cut}
	for i, m := range msgs {
		switch {
		case m.pinned():
			p.PAC = append(p.PAC, i)
		case i < cut:
			p.Old = append(p.Old, i)
		default:
			p.NC = append(p.NC, i)
		}
	}
	return p
}

// cutPoint は NC の先頭の添字を返す。最後のまとまりは必ず NC に残す。
func cutPoint(msgs []Message, b budgets) int {
	starts := unitStarts(msgs)
	if len(starts) == 0 {
		return 0
	}
	tail := make([]int, len(msgs)+1) // tail[i] = i 以降の固定でない分の量
	for i := len(msgs) - 1; i >= 0; i-- {
		tail[i] = tail[i+1]
		if !msgs[i].pinned() {
			tail[i] += msgs[i].Tokens()
		}
	}
	k := len(starts) - 1
	for k > 0 && tail[starts[k-1]] <= b.ncTarget {
		k--
	}
	// 下限に届かなければ、入る範囲で1まとまり戻す。
	if k > 0 && tail[starts[k]] < b.ncMin && tail[starts[k-1]] <= b.ncMax {
		return starts[k-1]
	}
	// できれば利用者の発言から始める(半分より減らさない)。
	for j := k; j < len(starts) && tail[starts[j]] >= tail[starts[k]]/2; j++ {
		if msgs[starts[j]].Role == "user" && tail[starts[j]] >= b.ncMin {
			return starts[j]
		}
	}
	return starts[k]
}

// splits は cut が呼び出しと結果を分けるかを返す。
func splits(msgs []Message, cut int) bool {
	if cut >= len(msgs) {
		return false
	}
	for _, s := range unitStarts(msgs) {
		if s == cut {
			return false
		}
	}
	return true
}
