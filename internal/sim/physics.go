package sim

import (
	"fmt"
	"math"
	"slices"
	"time"

	"orcaport/internal/sched"
)

// Physics は実行の模型の条件。ゼロ値は measured / quiet / batch 512。
type Physics struct {
	Profile string `json:"profile"` // measured(実測) か assumed(実測前の仮定)
	Load    string `json:"load"`    // quiet か busy。measured だけで使う
	Batch   int    `json:"batch"`   // llama-server の -b。measured だけで使う
}

const (
	Measured = "measured"
	Assumed  = "assumed"
)

// 値は docs/実機特性.md(GTX 1660 SUPER、Gemma-4-E4B Q4)の中央値。
// 混雑時の速度は「シミュレーターに入れる値」の範囲(入力70〜110、生成14〜24)の中央。
// code-7b と writer-8b は未計測で、同じ値を当てる。
const (
	quietPrefill, quietGen = 150.0, 28.0
	busyPrefill, busyGen   = 90.0, 19.0
	measuredLoad           = 3200 * time.Millisecond
	firstLoad              = 18 * time.Second // 最初の起動だけ(1回の観測)
	recomputeTokens        = 5                // やり直しで入力キャッシュが効いても再計算する量
)

// measuredCtxMB は2枠目のVRAM(1枠8192)。このモデルの値で、他のモデルは未計測。
// embed は未計測のため仮定の値を残す。
var measuredCtxMB = map[string]int{"chat-7b": 120, "code-7b": 120, "writer-8b": 120, "embed": 50}

// 埋め込み用モデルは計測していないので、見積もりも速度も仮定のまま使う。
func unmeasured(name string) bool { return name == "embed" }

// Normalize は省略した項目を埋め、指定を確かめる。
func (p Physics) Normalize() (Physics, error) {
	if p.Profile == "" {
		p.Profile = Measured
	}
	if p.Load == "" {
		p.Load = "quiet"
	}
	if p.Batch == 0 {
		p.Batch = 512
	}
	if (p.Profile != Measured && p.Profile != Assumed) || (p.Load != "quiet" && p.Load != "busy") || p.Batch < 1 {
		return p, fmt.Errorf("模型の指定が不正です: %+v", p)
	}
	return p, nil
}

func (p Physics) measured() bool { return p.Profile != Assumed }

// For は模型の条件と枠数を反映した並びを返す。sched に渡す初期の見積もりは、
// 混雑時でも静かな実測値にする(sched は混み具合を知らないため)。
func (sc Scenario) For(p Physics, parallel int) Scenario {
	if p.measured() {
		sc.Models = slices.Clone(sc.Models)
		for i := range sc.Models {
			if m := &sc.Models[i]; !unmeasured(m.Name) {
				m.LoadTime, m.PrefillTPS, m.GenerateTPS = measuredLoad, quietPrefill, quietGen
			}
		}
		sc.CtxMB = measuredCtxMB
	}
	return sc.With(parallel)
}

func (p Physics) truth(seed uint64, m sched.ModelSpec) truth {
	if !p.measured() {
		return modelTruth(seed, m)
	}
	t := truth{prefill: quietPrefill, gen: quietGen, load: measuredLoad}
	if unmeasured(m.Name) {
		t = truth{prefill: m.PrefillTPS, gen: m.GenerateTPS, load: m.LoadTime}
	}
	if p.Load == "busy" {
		t.prefill *= busyPrefill / quietPrefill
		t.gen *= busyGen / quietGen
	}
	return t
}

// rates は実行中の各仕事が、1秒に進む「単独実行の秒」を返す。
// blockUnit は入力処理が生成を止めている場合の、計算1回の長さ(秒)。止めていなければ0。
func (e *engine) rates(act []*job) (r []float64, blockUnit float64) {
	r = make([]float64, len(act))
	prefilling, prefillTPS := 0, 0.0
	for _, j := range act {
		if j.inPrefill {
			prefilling++
			prefillTPS = e.truths[e.sc.Apps[j.app].Model].prefill
		}
	}
	for i, j := range act {
		name := e.sc.Apps[j.app].Model
		cpu := cpuFactor(e.specs[name].VRAMMB, e.budget)
		switch n := len(act); {
		case !e.phys.measured():
			r[i] = throughput(n) / float64(n) * cpu
		case j.inPrefill:
			// 入力側は全速。同時の入力どうしは分け合う(未計測)。
			r[i] = cpu / float64(prefilling)
		case prefilling > 0:
			// 計算1回に入力 batch 個と生成1個が相乗りする。
			r[i] = prefillTPS / float64(e.phys.Batch) / e.truths[name].gen * cpu
		default:
			total := 1.0
			if n >= 2 {
				total = 1.55 // 2件の実測。3件以上は未計測で、同じ値に頭打ちとする
			}
			r[i] = total / float64(n) * cpu
		}
	}
	if e.phys.measured() && prefilling > 0 {
		blockUnit = float64(e.phys.Batch) / prefillTPS
	}
	return r, blockUnit
}

// cancel は割り込みで止める仕事の後始末の時間と、次の回に残る入力の計算量を返す。
func (e *engine) cancel(j *job) (cleanup time.Duration, reused float64) {
	if !e.phys.measured() {
		return j.it.cleanup, 0
	}
	// 生成中の切断は0.05〜0.15秒。乱数は仮定の後始末(0.2〜0.5秒)と同じ列を使う。
	cleanup = 50*time.Millisecond + (j.it.cleanup-200*time.Millisecond)/3
	if !e.active(j) {
		return cleanup, 0
	}
	name := e.sc.Apps[j.app].Model
	tps := e.truths[name].prefill / j.it.noiseIn
	if !j.inPrefill {
		j.cached = max(0, j.it.prompt-recomputeTokens)
		return cleanup, float64(max(0, j.eval-recomputeTokens)) / tps
	}
	// 入力の途中: 計算中の1回が終わるまで枠は空かず、残るのは batch 単位の分だけ。
	batch := float64(e.phys.Batch)
	done := min((j.prefillTotal-j.prefillLeft)*tps, float64(j.eval))
	kept := math.Floor(done/batch+1e-6) * batch
	rest := min(batch-math.Mod(done, batch), float64(j.eval)-done)
	j.cached += int(kept)
	return seconds(max(0, rest) / tps), kept / tps
}
