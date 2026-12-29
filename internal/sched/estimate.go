package sched

import "time"

const emaAlpha = 0.3

type model struct {
	spec ModelSpec

	loaded          bool
	lastServed      time.Time
	lastInteractive time.Time
	lastUsed        time.Time // 最後に実行か読み込みがあった時刻
	askedAt         time.Time // 降ろすよう指示した時刻

	load, prefill, generate, out                 float64 // 秒、トークン/秒、トークン
	loads, prefillSamples, genSamples, outSample int
}

func newModel(spec ModelSpec) *model {
	or := func(v, d float64) float64 {
		if v > 0 {
			return v
		}
		return d
	}
	return &model{
		spec:     spec,
		load:     or(spec.LoadTime.Seconds(), 5),
		prefill:  or(spec.PrefillTPS, 150),
		generate: or(spec.GenerateTPS, 30),
		out:      or(float64(spec.DefaultOutTk), 256),
	}
}

// ema は指数移動平均。最初の実測は初期値を置き換える。
func ema(old, v float64, n int) float64 {
	if n == 0 {
		return v
	}
	return old + emaAlpha*(v-old)
}

func seconds(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }

func (s *scheduler) learn(j *job, r Result) {
	m, b := s.models[j.model], j.bundle
	if r.PromptTokens > 0 && r.PrefillTime > 0 {
		m.prefill = ema(m.prefill, float64(r.PromptTokens)/r.PrefillTime.Seconds(), m.prefillSamples)
		m.prefillSamples++
	}
	if r.OutputTokens > 0 && r.GenerateTime > 0 {
		m.generate = ema(m.generate, float64(r.OutputTokens)/r.GenerateTime.Seconds(), m.genSamples)
		m.genSamples++
	}
	if r.State != Done {
		return
	}
	prompt := r.PromptTokens
	if prompt <= 0 {
		prompt = j.req.PromptTokens
	}
	if r.OutputTokens > 0 {
		m.out = ema(m.out, float64(r.OutputTokens), m.outSample)
		m.outSample++
		b.outEMA = ema(b.outEMA, float64(r.OutputTokens), b.samples)
		b.promptEMA = ema(b.promptEMA, float64(prompt), b.samples)
		b.samples++
	}
}

// outTokens は出力量の見込み。
func (s *scheduler) outTokens(j *job) float64 {
	v := s.models[j.model].out
	if j.bundle.samples > 0 {
		v = j.bundle.outEMA
	}
	if j.req.MaxTokens > 0 {
		v = min(v, float64(j.req.MaxTokens))
	}
	return max(v, 1)
}

// expected は読み込みを除いた所要の見込み。
func (s *scheduler) expected(j *job) time.Duration {
	m := s.models[j.model]
	return s.prefillTime(j) + seconds(s.outTokens(j)/m.generate)
}

// remaining は実行中の仕事の残り時間と進み具合の見込み。
// 見込みを超えた場合は、出力上限まで、不明なら同じ量が残るとみなす。
func (s *scheduler) remaining(now time.Time, j *job) (time.Duration, float64) {
	m := s.models[j.model]
	elapsed := max(now.Sub(j.computeStart), 0)
	over := func(done float64) float64 {
		if j.req.MaxTokens > 0 {
			return max(float64(j.req.MaxTokens), done)
		}
		return 2 * done
	}
	if j.outputTokens > 0 {
		done, total := float64(j.outputTokens), s.outTokens(j)
		if done >= total {
			total = over(done)
		}
		return seconds((total - done) / m.generate), done / total
	}
	total := s.expected(j)
	if total <= 0 {
		return 0, 1
	}
	if elapsed >= total {
		if j.req.MaxTokens > 0 {
			total = max(s.prefillTime(j)+seconds(float64(j.req.MaxTokens)/m.generate), elapsed)
		} else {
			total = 2 * elapsed
		}
	}
	if total <= 0 {
		return 0, 1
	}
	return total - elapsed, float64(elapsed) / float64(total)
}
