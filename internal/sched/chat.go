package sched

// 対話の返答中に別の仕事の入力処理が走ると、返答はほぼ止まる
// (docs/実機特性.md 3章)。ここではその間の開始を抑える。

import "time"

// prefillCleanup は入力処理の途中で止めた枠が空くまでの時間(実測2.6〜2.8秒)。
const prefillCleanup = 3 * time.Second

// chatRunning はローカルで対話以上の仕事が実行中かと、その残りの見込み。
func (s *scheduler) chatRunning(now time.Time) (bool, time.Duration) {
	on, remain := false, time.Duration(0)
	for _, j := range s.active {
		if j.state == Running && !s.remote(j.model) && s.classOf(j) >= Interactive {
			d, _ := s.remaining(now, j)
			on, remain = true, max(remain, d)
		}
	}
	return on, remain
}

// prefillTime はキャッシュにない入力を処理する時間の見込み。
func (s *scheduler) prefillTime(j *job) time.Duration {
	return seconds(float64(max(j.req.PromptTokens-j.cached, 0)) / s.models[j.model].prefill)
}

// longInput は返答を目に見えて止める長さの入力か。
func (s *scheduler) longInput(j *job) bool {
	tokens := j.req.PromptTokens
	if tokens <= 0 {
		if j.bundle.samples == 0 {
			return true // 分からないものは長いとみなす
		}
		tokens = int(j.bundle.promptEMA)
	}
	return seconds(float64(max(tokens-j.cached, 0))/s.models[j.model].prefill) > s.cfg.ChatPrefillMax
}

// chatRule は、対話の返答中なら j の開始を後回しにする対象か。
func (s *scheduler) chatRule(j *job) bool {
	return s.cfg.Policy == PolicyOrca && s.cfg.ChatPrefillMax > 0 &&
		!s.remote(j.model) && s.classOf(j) < Interactive
}

// overdueAt は後回しにした j を返答中でも始めてよくなる時刻。
// 上限に達した仕事が一斉に始まらないよう、前回からも同じ間隔をあける。
func (s *scheduler) overdueAt(j *job) time.Time {
	at := j.heldSince.Add(s.cfg.ChatDeferMax)
	if t := s.forcedAt.Add(s.cfg.ChatDeferMax); !s.forcedAt.IsZero() && t.After(at) {
		at = t
	}
	return at
}

// generating は実行中の仕事が入力処理を終えたと言えるか。進み具合の報告がない
// 場合は、混雑で入力が2倍遅い実測を見込み、その時間が過ぎるまで終えたとみなさない。
func (s *scheduler) generating(now time.Time, j *job) bool {
	if j.outputTokens > 0 {
		return true
	}
	return j.req.PromptTokens > 0 && elapsed(now, j) >= 2*s.prefillTime(j)
}

// loss は j を止めると失う計算。モデルが載ったままなら入力はキャッシュから戻る。
func (s *scheduler) loss(now time.Time, j *job, unloads bool) time.Duration {
	e := elapsed(now, j)
	if unloads || !s.generating(now, j) {
		return e
	}
	return max(e-s.prefillTime(j), 0)
}

// dropCache はモデルを降ろすと入力のキャッシュが消えることを反映する。
func (s *scheduler) dropCache(m int) {
	for _, j := range s.active {
		if j.model == m {
			j.cached = 0
		}
	}
}
