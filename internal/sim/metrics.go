package sim

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"time"

	"orcaport/internal/sched"
)

// Policies は比べる規則。先頭が基準。
var Policies = []sched.PolicyKind{sched.PolicyFIFO, sched.PolicyPriority, sched.PolicyOrca}

// SeedMetrics は種1つ分の指標。時間は秒。該当がなければ -1。
type SeedMetrics struct {
	Seed       uint64  `json:"seed"`
	ChatCount  int     `json:"chatCount"`
	TTFTMedian float64 `json:"ttftMedian"`
	TTFTP95    float64 `json:"ttftP95"`
	TTFTMax    float64 `json:"ttftMax"`
	IdleRatio  float64 `json:"idleRatio"` // 95%値 / 空のPCでの95%値
	BatchTime  float64 `json:"batchTime"`
	BatchDelta float64 `json:"batchDeltaPct"` // fifo比の増減(%)
	Wasted     float64 `json:"wastedPct"`
	Loads      int     `json:"loads"`
	Preempts   int     `json:"preempts"`
	MaxWait    float64 `json:"maxWait"`
	Accuracy   float64 `json:"accuracyPct"`

	// やり直し上限の仕事の後ろで待ったチャット。
	Blocked     int     `json:"blockedChats"`
	BlockedSec  float64 `json:"blockedSec"`
	ChatWaitSec float64 `json:"chatWaitSec"` // チャットの到着から開始までの合計

	// 返答の途中の停止の最大と、チャットの完了まで。
	StallMax   float64 `json:"stallMax"`
	DoneMedian float64 `json:"doneMedian"`
	DoneP95    float64 `json:"doneP95"`

	ttft, idle []float64
	stall, end []float64
	blocked    []bool
	hasDelta   bool
}

// Stat は種ごとの値の中央値と範囲。
type Stat struct {
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	N      int     `json:"n"`
}

// Summary は並び×規則のまとめ。
type Summary struct {
	Scenario string           `json:"scenario"`
	Policy   sched.PolicyKind `json:"policy"`
	Explicit bool             `json:"explicit"`
	Parallel int              `json:"parallel"`
	Fixed    bool             `json:"fixedChats"`
	Stats    map[string]Stat  `json:"stats"`
	// 全種のチャットをまとめた値。
	PooledCount  int     `json:"pooledChatCount"`
	PooledMedian float64 `json:"pooledTtftMedian"`
	PooledP95    float64 `json:"pooledTtftP95"`
	PooledMax    float64 `json:"pooledTtftMax"`
	PooledRatio  float64 `json:"pooledIdleRatio"`
	// 診断値(全種の合計)。Tail は最初の1文字が全種まとめの95%値以上のチャット。
	Blocked          int     `json:"blockedChats"`
	BlockedSec       float64 `json:"blockedSec"`
	ChatWaitSec      float64 `json:"chatWaitSec"`
	PooledStallP95   float64 `json:"pooledStallP95"` // チャットごとの最大停止の95%値
	PooledStallMax   float64 `json:"pooledStallMax"`
	PooledDoneMedian float64 `json:"pooledDoneMedian"`
	PooledDoneP95    float64 `json:"pooledDoneP95"`

	TailCount   int           `json:"tailCount"`
	TailBlocked int           `json:"tailBlocked"`
	Seeds       []SeedMetrics `json:"seeds"`
}

// Percentile は最近順位法の百分位(p は 0〜1)。空なら -1。
func Percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return -1
	}
	s := slices.Clone(v)
	slices.Sort(s)
	i := int(math.Ceil(p*float64(len(s)))) - 1
	return s[min(max(i, 0), len(s)-1)]
}

func median(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	n := len(s)
	return (s[(n-1)/2] + s[n/2]) / 2
}

// Measure は1回の実行から指標を作る。
func Measure(r *RunResult, seed uint64) SeedMetrics {
	m := SeedMetrics{Seed: seed, Loads: r.Loads, Preempts: r.Preempts, BatchTime: -1, Accuracy: -1}
	first, last := time.Duration(math.MaxInt64), time.Duration(-1)
	correct := 0
	for _, j := range r.Jobs {
		if j.Chat {
			m.ttft = append(m.ttft, (j.FirstToken - j.Arrived).Seconds())
			m.idle = append(m.idle, j.IdleTTFT.Seconds())
			m.blocked = append(m.blocked, j.Blocked > 0)
			m.stall = append(m.stall, j.MaxStall.Seconds())
			m.end = append(m.end, (j.Finished - j.Arrived).Seconds())
			m.ChatWaitSec += (j.Started - j.Arrived).Seconds()
			m.BlockedSec += j.Blocked.Seconds()
			if j.Blocked > 0 {
				m.Blocked++
			}
		}
		if j.Batch {
			first, last = min(first, j.Arrived), max(last, j.Finished)
		}
		m.MaxWait = max(m.MaxWait, (j.Started - j.Arrived).Seconds())
		if j.Class == j.Want {
			correct++
		}
	}
	if last >= 0 {
		m.BatchTime = (last - first).Seconds()
	}
	if len(r.Jobs) > 0 {
		m.Accuracy = 100 * float64(correct) / float64(len(r.Jobs))
	}
	m.ChatCount = len(m.ttft)
	m.TTFTMedian = Percentile(m.ttft, 0.5)
	m.TTFTP95 = Percentile(m.ttft, 0.95)
	m.TTFTMax = Percentile(m.ttft, 1)
	m.StallMax = Percentile(m.stall, 1)
	m.DoneMedian = Percentile(m.end, 0.5)
	m.DoneP95 = Percentile(m.end, 0.95)
	m.IdleRatio = -1
	if m.ChatCount > 0 {
		m.IdleRatio = m.TTFTP95 / Percentile(m.idle, 0.95)
	}
	if t := r.UsefulWork + r.WastedWork; t > 0 {
		m.Wasted = 100 * r.WastedWork / t
	}
	return m
}

// EvalOptions は比較の条件。
type EvalOptions struct {
	Policies  []sched.PolicyKind
	Parallels []int
	Seeds     int
	Explicit  bool
	Physics   Physics
	// FixedChats は、継続アプリ(チャットを含む)の件数をそろえた比較も行う。
	// 件数は種ごとに、標準の実行で最も少なかった規則・枠数に合わせる。
	FixedChats bool
}

type cell struct {
	policy   sched.PolicyKind
	parallel int
}

// Evaluate は並びを全部の種で流し、規則×枠数ごとのまとめを返す。
// 全体時間の増減は同じ枠数の fifo が基準なので、fifo は指定になくても裏で流す。
func Evaluate(sc Scenario, newSched Factory, o EvalOptions) (std, fixed []Summary, err error) {
	run := slices.Clone(o.Policies)
	if !slices.Contains(run, sched.PolicyFIFO) {
		run = append(run, sched.PolicyFIFO)
	}
	var cells []cell
	for _, n := range o.Parallels {
		for _, p := range run {
			cells = append(cells, cell{p, n})
		}
	}
	all, counts, err := runCells(sc, newSched, cells, o, nil)
	if err != nil {
		return nil, nil, err
	}
	std = collect(sc.Name, cells, all, o, false)
	if !o.FixedChats {
		return std, nil, nil
	}
	limits := make([]map[string]int, o.Seeds)
	for s := range limits {
		limits[s] = map[string]int{}
		for _, a := range sc.Apps {
			if a.Count != 0 {
				continue
			}
			n := counts[0][s][a.Name]
			for c := range cells {
				n = min(n, counts[c][s][a.Name])
			}
			limits[s][a.Name] = n
		}
	}
	all, _, err = runCells(sc, newSched, cells, o, limits)
	if err != nil {
		return nil, nil, err
	}
	return std, collect(sc.Name, cells, all, o, true), nil
}

func runCells(sc Scenario, newSched Factory, cells []cell, o EvalOptions, limits []map[string]int) ([][]SeedMetrics, [][]map[string]int, error) {
	all := make([][]SeedMetrics, len(cells))
	counts := make([][]map[string]int, len(cells))
	errs := make([]error, len(cells)*o.Seeds)
	var wg sync.WaitGroup
	limit := make(chan struct{}, runtime.NumCPU())
	for c := range cells {
		all[c] = make([]SeedMetrics, o.Seeds)
		counts[c] = make([]map[string]int, o.Seeds)
		for s := range o.Seeds {
			wg.Add(1)
			limit <- struct{}{}
			go func() {
				defer func() { <-limit; wg.Done() }()
				opt := Options{Policy: cells[c].policy, Seed: uint64(s + 1), Explicit: o.Explicit, Physics: o.Physics}
				if limits != nil {
					opt.Limits = limits[s]
				}
				r, err := Run(sc.For(o.Physics, cells[c].parallel), newSched, opt)
				if err != nil {
					errs[c*o.Seeds+s] = fmt.Errorf("枠%d: %w", cells[c].parallel, err)
					return
				}
				all[c][s] = Measure(r, opt.Seed)
				counts[c][s] = map[string]int{}
				for _, j := range r.Jobs {
					counts[c][s][j.App]++
				}
			}()
		}
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, nil, err
		}
	}
	return all, counts, nil
}

func collect(name string, cells []cell, all [][]SeedMetrics, o EvalOptions, fixed bool) []Summary {
	var out []Summary
	for _, n := range o.Parallels {
		base := all[slices.Index(cells, cell{sched.PolicyFIFO, n})]
		for _, p := range o.Policies {
			ms := slices.Clone(all[slices.Index(cells, cell{p, n})])
			for s := range ms {
				if ms[s].BatchTime >= 0 && base[s].BatchTime > 0 {
					ms[s].BatchDelta = 100 * (ms[s].BatchTime/base[s].BatchTime - 1)
					ms[s].hasDelta = true
				}
			}
			sum := summarize(name, p, o.Explicit, ms)
			sum.Parallel, sum.Fixed = n, fixed
			out = append(out, sum)
		}
	}
	return out
}

func summarize(name string, p sched.PolicyKind, explicit bool, seeds []SeedMetrics) Summary {
	sum := Summary{Scenario: name, Policy: p, Explicit: explicit, Stats: map[string]Stat{}, Seeds: seeds}
	add := func(key string, get func(SeedMetrics) (float64, bool)) {
		var v []float64
		for _, m := range seeds {
			if x, ok := get(m); ok {
				v = append(v, x)
			}
		}
		if len(v) > 0 {
			sum.Stats[key] = Stat{median(v), slices.Min(v), slices.Max(v), len(v)}
		}
	}
	nonNeg := func(f func(SeedMetrics) float64) func(SeedMetrics) (float64, bool) {
		return func(m SeedMetrics) (float64, bool) { x := f(m); return x, x >= 0 }
	}
	add("ttftMedian", nonNeg(func(m SeedMetrics) float64 { return m.TTFTMedian }))
	add("ttftP95", nonNeg(func(m SeedMetrics) float64 { return m.TTFTP95 }))
	add("ttftMax", nonNeg(func(m SeedMetrics) float64 { return m.TTFTMax }))
	add("stallMax", nonNeg(func(m SeedMetrics) float64 { return m.StallMax }))
	add("doneMedian", nonNeg(func(m SeedMetrics) float64 { return m.DoneMedian }))
	add("doneP95", nonNeg(func(m SeedMetrics) float64 { return m.DoneP95 }))
	add("idleRatio", nonNeg(func(m SeedMetrics) float64 { return m.IdleRatio }))
	add("batchTime", nonNeg(func(m SeedMetrics) float64 { return m.BatchTime }))
	add("batchDelta", func(m SeedMetrics) (float64, bool) { return m.BatchDelta, m.hasDelta })
	add("wasted", nonNeg(func(m SeedMetrics) float64 { return m.Wasted }))
	add("loads", nonNeg(func(m SeedMetrics) float64 { return float64(m.Loads) }))
	add("preempts", nonNeg(func(m SeedMetrics) float64 { return float64(m.Preempts) }))
	add("maxWait", nonNeg(func(m SeedMetrics) float64 { return m.MaxWait }))
	add("accuracy", nonNeg(func(m SeedMetrics) float64 { return m.Accuracy }))

	var ttft, idle []float64
	for _, m := range seeds {
		ttft = append(ttft, m.ttft...)
		idle = append(idle, m.idle...)
	}
	sum.PooledCount = len(ttft)
	sum.PooledMedian = Percentile(ttft, 0.5)
	sum.PooledP95 = Percentile(ttft, 0.95)
	sum.PooledMax = Percentile(ttft, 1)
	sum.PooledRatio = -1
	if len(ttft) > 0 {
		sum.PooledRatio = sum.PooledP95 / Percentile(idle, 0.95)
	}
	var stall, end []float64
	for _, m := range seeds {
		stall = append(stall, m.stall...)
		end = append(end, m.end...)
	}
	sum.PooledStallP95 = Percentile(stall, 0.95)
	sum.PooledStallMax = Percentile(stall, 1)
	sum.PooledDoneMedian = Percentile(end, 0.5)
	sum.PooledDoneP95 = Percentile(end, 0.95)
	for _, m := range seeds {
		sum.Blocked += m.Blocked
		sum.BlockedSec += m.BlockedSec
		sum.ChatWaitSec += m.ChatWaitSec
		for i, t := range m.ttft {
			if t >= sum.PooledP95 {
				sum.TailCount++
				if m.blocked[i] {
					sum.TailBlocked++
				}
			}
		}
	}
	return sum
}

// GateScenarios は関門Aで見る並び。
var GateScenarios = []string{"batch-chat", "long-gen"}

// GateRow は関門Aの並び1つ分。名前の欄は比べた設定。
type GateRow struct {
	Scenario   string  `json:"scenario"`
	FIFOP95    float64 `json:"fifoP95"`
	PrioP95    float64 `json:"priorityP95"`
	OrcaP95    float64 `json:"orcaP95"`
	BatchDelta float64 `json:"batchDeltaPct"`
	Pass       bool    `json:"pass"`
	// 全枠数の比較で選ばれた枠数。FIFOBatch は全体時間の基準にした fifo の枠数。
	FIFOParallel  int `json:"fifoParallel"`
	PrioParallel  int `json:"priorityParallel"`
	OrcaParallel  int `json:"orcaParallel"`
	FIFOBatchSlot int `json:"fifoBatchParallel"`
}

func (r *GateRow) judge() {
	r.Pass = r.OrcaP95 < r.FIFOP95 && r.OrcaP95 < r.PrioP95 && r.BatchDelta <= 15
}

// pick は条件に合うまとめのうち、key が最小のものを返す。
func pick(sums []Summary, sc string, p sched.PolicyKind, parallel int, key func(*Summary) float64) *Summary {
	var best *Summary
	for i := range sums {
		s := &sums[i]
		if s.Scenario == sc && s.Policy == p && (parallel == 0 || s.Parallel == parallel) &&
			s.PooledCount > 0 && (best == nil || key(s) < key(best)) {
			best = s
		}
	}
	return best
}

// Gate は関門Aを判定する。95%値は全種をまとめた値、全体時間の増減は
// 種ごとの中央値を使う。parallel が0なら、規則ごとに全枠数で最も良い設定を選ぶ
// (チャットは95%値が最小のもの、全体時間の基準は最も速い fifo)。
// 必要な並びと規則がそろわなければ ok=false。
func Gate(sums []Summary, parallel int) (rows []GateRow, pass, ok bool) {
	p95 := func(s *Summary) float64 { return s.PooledP95 }
	batch := func(s *Summary) float64 { return s.Stats["batchTime"].Median }
	pass = true
	for _, sc := range GateScenarios {
		f := pick(sums, sc, sched.PolicyFIFO, parallel, p95)
		p := pick(sums, sc, sched.PolicyPriority, parallel, p95)
		o := pick(sums, sc, sched.PolicyOrca, parallel, p95)
		if f == nil || p == nil || o == nil {
			return nil, false, false
		}
		base := pick(sums, sc, sched.PolicyFIFO, parallel, batch)
		var delta []float64
		for i, m := range o.Seeds {
			delta = append(delta, 100*(m.BatchTime/base.Seeds[i].BatchTime-1))
		}
		r := GateRow{Scenario: sc, FIFOP95: f.PooledP95, PrioP95: p.PooledP95, OrcaP95: o.PooledP95,
			BatchDelta: median(delta), FIFOParallel: f.Parallel, PrioParallel: p.Parallel,
			OrcaParallel: o.Parallel, FIFOBatchSlot: base.Parallel}
		r.judge()
		pass = pass && r.Pass
		rows = append(rows, r)
	}
	return rows, pass, true
}
