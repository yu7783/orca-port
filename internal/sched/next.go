package sched

import (
	"math"
	"slices"
	"time"
)

// Next は次の動作を1つ決める。
func (s *scheduler) Next(now time.Time) Action {
	s.tick(now)
	if a, ok := s.stopForGate(now); ok {
		return a
	}
	if a, ok := s.unloadIdle(now); ok {
		return a
	}
	if s.paused {
		return Action{Kind: ActWait, WakeAt: s.wakeAt(now, false)}
	}
	r := s.usage()
	waiting := s.waitingByModel()
	list := s.queue(now, r, waiting)
	eligible := s.eligibility()
	orca := s.cfg.Policy == PolicyOrca

	var blocked []candidate // モデルごとに最初の1件で足りる
	var high []candidate    // 始められない対話以上
	var pick *candidate
	var place placement
	seen := map[[3]int]bool{}
	var stuck [2]bool // 追い越さない規則で止まった側(ローカル, クラウド)
	chat, _ := s.chatRunning(now)
	forced, borrowed := false, false
	for i := range list {
		c := &list[i]
		side := 0
		if s.remote(c.j.model) {
			side = 1
		}
		if !eligible(c.j) || stuck[side] {
			continue
		}
		// 後回しにするのは長い入力の仕事だけ。後ろの短い仕事やキャッシュ済みの
		// 仕事は、空いた枠を使ってよい(応答の順番は HTTP では保証されない)
		force := false
		if chat && s.chatRule(c.j) && s.longInput(c.j) {
			if !c.j.overdue {
				if c.j.heldSince.IsZero() {
					c.j.heldSince = now
				}
				continue
			}
			force = true
		}
		p := s.fit(now, r, c.j.model, s.classOf(c.j) < Interactive, waiting)
		borrow := p.reserved && s.fillable(c.j)
		if borrow {
			p = s.fit(now, r, c.j.model, false, waiting)
		}
		if p.ok && s.allowed(r, c, blocked) {
			pick, place, forced, borrowed = c, p, force, borrow
			break
		}
		if !orca {
			stuck[side] = true // 追い越さない
			continue
		}
		if side == 1 {
			continue // クラウドの待ちはローカルに影響しない
		}
		if c.class >= Interactive {
			high = append(high, *c)
		}
		protected := 0
		if s.protected(c) {
			protected = 1
		}
		key := [3]int{c.j.model, int(c.class), protected}
		if !seen[key] {
			seen[key] = true
			blocked = append(blocked, *c)
		}
	}

	if orca && (pick == nil || pick.class < Interactive) {
		if a, ok := s.preempt(now, r, waiting, high); ok {
			return a
		}
	}
	if pick != nil {
		if orca && pick.class >= Interactive && !s.remote(pick.j.model) {
			if a, ok := s.stopStalling(now); ok {
				return a
			}
		}
		if forced {
			s.forcedAt = now
		}
		pick.j.forced, pick.j.borrowed = forced, borrowed
		return s.start(now, pick.j, place)
	}
	return Action{Kind: ActWait, WakeAt: s.wakeAt(now, len(high) > 0)}
}

func (s *scheduler) protected(c *candidate) bool {
	return c.pin > 0 || c.class >= Interactive || c.starving
}

// allowed は、先に並ぶ始められない仕事を、この開始が後回しにしないかを調べる。
func (s *scheduler) allowed(r resources, c *candidate, blocked []candidate) bool {
	for i := range blocked {
		b := &blocked[i]
		if !s.remote(c.j.model) && (s.protected(b) || c.class < b.class) && !s.keepsRoom(r, c.j.model, b.j.model) {
			return false
		}
	}
	return true
}

func (s *scheduler) start(now time.Time, j *job, p placement) Action {
	m := s.models[j.model]
	remote := m.spec.Remote
	a := Action{Kind: ActStart, JobID: j.req.JobID, Model: m.spec.Name, Load: !m.loaded && !remote, Remote: remote}
	for _, i := range p.unload {
		if s.models[i].loaded {
			s.models[i].loaded = false
			s.dropCache(i)
			a.Unload = append(a.Unload, s.models[i].spec.Name)
		}
	}
	m.loaded = !remote
	m.lastServed, m.lastUsed, m.askedAt = now, now, time.Time{}
	if s.classOf(j) >= Interactive {
		m.lastInteractive = now
	}
	s.startSeq++
	b := j.bundle
	b.served = s.startSeq
	b.waiting--
	b.running++
	j.state = Running
	j.starved, j.overdue, j.heldSince = false, false, time.Time{}
	j.started, j.computeStart = now, now
	j.loading = a.Load
	if a.Load {
		j.computeStart = now.Add(seconds(m.load))
	}
	j.outputTokens, j.sent = 0, false
	s.version++
	return a
}

const (
	// 捨てる計算は、対話が短縮できる待ち時間の lossPerSaved 倍まで。
	// 人の待ち1秒とGPUの計算1秒を同じ重さとみなす(これより悪い交換はしない)。
	lossPerSaved = 1
	// 束が割り込みで失ってよい計算は、累計の計算時間の lossShare まで。
	// 一括処理の全体時間の増加を15%以内にする目標(設計書10章)に合わせる。
	lossShare = 0.15
	// 実績の少ない束は割合だけでは一度も割り込めないため、この分は認める。
	// 対話が待てる長さの上限の目安でもある。
	lossFloor = 30 * time.Second
	// 見分けの付いていない仕事を止めてよいとみなす長さ。
	// 人が完成を待つ道具の返事は、通常これより短い。
	longRun = 60 * time.Second
)

// elapsed は読み込みを除いて計算に使った時間。
func elapsed(now time.Time, j *job) time.Duration {
	return max(now.Sub(j.computeStart), 0)
}

// victimable は止めてよい仕事か。裏方に加え、対話の根拠がない長い生成
// (設定も指定もなく推定で通常、逐次表示なし)も含める。まだ裏方と
// 見分けられない1件目の長い生成で、対話が待たされないようにするため。
func (s *scheduler) victimable(j *job, total time.Duration) bool {
	switch s.classOf(j) {
	case Background:
		return true
	case Normal:
		return !j.aged && j.bundle.source == ByInference && !j.req.Stream && total >= longRun
	}
	return false
}

// fillable は、予約枠を一時的に使わせてよい仕事か。対話が届けば止めて返す
// ことが前提になる。対話の返答中の長い入力は chatRule が先に除く。届く間隔の平均を g、仕事の長さを t とすると、
// 途中で届く確率は約 t/g、そのとき捨てるのは平均で半分なので、捨てる割合の
// 期待値は約 t/(2g)。これが損失の上限(lossShare)に収まる短い仕事だけ入れる。
func (s *scheduler) fillable(j *job) bool {
	if s.highGaps == 0 || j.req.Stream || s.classOf(j) != Background || j.restarts >= s.cfg.PreemptMaxRestarts {
		return false
	}
	// 入力はキャッシュに残るので、失うのは出力の分だけ
	t := s.expected(j) - s.prefillTime(j)
	b := j.bundle
	return t.Seconds() <= 2*lossShare*s.highGap &&
		b.lost+t/2 <= max(lossFloor, time.Duration(lossShare*float64(b.ran)))
}

// affordable は、束の損失の上限を超えずに j を止められるか。
func (s *scheduler) affordable(now time.Time, j *job, cost time.Duration) bool {
	b := j.bundle
	ran := b.ran
	for _, o := range s.active {
		if o.bundle == b && o.state == Running {
			ran += elapsed(now, o)
		}
	}
	return b.lost+cost <= max(lossFloor, time.Duration(lossShare*float64(ran)))
}

// preempt は対話以上の仕事のために、仕事を1つ止める。
// high は空き枠でも同居でも始められなかった対話以上の仕事。
func (s *scheduler) preempt(now time.Time, r resources, waiting []int, high []candidate) (Action, bool) {
	if len(high) == 0 {
		return Action{}, false
	}
	after := r.clone() // 後始末が済んだ後の状態
	for _, p := range s.stopping {
		after.release(p.model, true)
	}
	for _, w := range high {
		if p := s.fit(now, after, w.j.model, false, waiting); p.ok {
			s.place(&after, w.j.model, false, p) // 止めた枠で足りる
			continue
		}
		id := w.j.req.JobID
		if slices.ContainsFunc(s.stopping, func(p stop) bool { return p.forJob == id }) {
			continue
		}
		var victim *job
		var cost, cleanup time.Duration      // victim を止めて失う計算と、枠が空くまで
		wait := time.Duration(math.MaxInt64) // 止めずに待った場合の見込み
		for _, j := range s.active {
			if j.state != Running || s.remote(j.model) {
				continue
			}
			without := after.clone()
			without.release(j.model, s.classOf(j) < Interactive)
			p := s.fit(now, without, w.j.model, false, waiting)
			if !p.ok {
				continue
			}
			remain, progress := s.remaining(now, j)
			wait = min(wait, remain)
			lost := s.loss(now, j, slices.Contains(p.unload, j.model))
			if !s.victimable(j, elapsed(now, j)+remain) || j.sent || j.restarts >= s.cfg.PreemptMaxRestarts ||
				progress >= s.cfg.PreemptMaxProgress || !s.affordable(now, j, lost) {
				continue
			}
			// 失う計算が最も少ないもの。同じなら後から来たもの
			// 予約枠の借り手を先に返させる
			if victim == nil || j.borrowed && !victim.borrowed ||
				j.borrowed == victim.borrowed && (lost < cost || lost == cost && !j.computeStart.Before(victim.computeStart)) {
				victim, cost, cleanup = j, lost, 0
				if !s.generating(now, j) {
					cleanup = prefillCleanup
				}
			}
		}
		// 借り手は返す約束で始めたので、損得を比べない
		if victim != nil && wait > s.cfg.PreemptMinRemain && (victim.borrowed || cost <= lossPerSaved*(wait-cleanup)) {
			return s.stopJob(now, victim, id, cost, false), true
		}
	}
	return Action{}, false
}

// stopStalling は、対話を始める直前に、隣の枠で長い入力を処理中の仕事を
// 1つ止める。残りの入力時間の間は返答がほぼ止まるため、止めて空くまでの時間を
// 除いた短縮分が、捨てる計算に見合う場合に限る。上限で始めた仕事は止めない
// (止めると裏方が永久に進まなくなる)。
func (s *scheduler) stopStalling(now time.Time) (Action, bool) {
	if s.cfg.ChatPrefillMax <= 0 {
		return Action{}, false
	}
	for _, j := range s.active {
		if j.state != Running || s.remote(j.model) || j.forced || j.sent ||
			s.classOf(j) >= Interactive || j.restarts >= s.cfg.PreemptMaxRestarts || s.generating(now, j) {
			continue
		}
		rest := s.prefillTime(j) - elapsed(now, j)
		remain, _ := s.remaining(now, j)
		cost := elapsed(now, j) // 入力の途中なので全部失うと数える
		if rest > s.cfg.ChatPrefillMax && cost <= lossPerSaved*(rest-prefillCleanup) &&
			s.victimable(j, cost+remain) && s.affordable(now, j, cost) {
			return s.stopJob(now, j, "", cost, false), true
		}
	}
	return Action{}, false
}

// stopForGate は、ローカルの停止中に、まだ何も返していない実行を1つ止める。
func (s *scheduler) stopForGate(now time.Time) (Action, bool) {
	if !s.gate.LocalStopped {
		return Action{}, false
	}
	for _, j := range s.active {
		if j.state == Running && !j.sent && !s.remote(j.model) {
			return s.stopJob(now, j, "", 0, true), true
		}
	}
	return Action{}, false
}

const unloadRetry = 10 * time.Second // 降ろせなかったモデルに次の指示を出すまで

// unloadAt は使っていないモデルを降ろす時刻。降ろさないなら false。
func (s *scheduler) unloadAt(i int, r resources, wanted []bool) (time.Time, bool) {
	m := s.models[i]
	if !m.loaded || r.busy[i] > 0 {
		return time.Time{}, false
	}
	var at time.Time
	if !s.gate.LocalStopped {
		if s.cfg.IdleUnload < 0 || wanted[i] {
			return time.Time{}, false
		}
		at = m.lastUsed.Add(s.cfg.IdleUnload)
	}
	if t := m.askedAt.Add(unloadRetry); !m.askedAt.IsZero() && t.After(at) {
		at = t
	}
	return at, true
}

// wanted はモデルごとに、今にも始まりうる待機があるか。
func (s *scheduler) wanted() []bool {
	out := make([]bool, len(s.models))
	if s.paused {
		return out
	}
	eligible := s.eligibility()
	for _, j := range s.active {
		if j.state == Waiting && eligible(j) {
			out[j.model] = true
		}
	}
	return out
}

func (s *scheduler) unloadIdle(now time.Time) (Action, bool) {
	r, wanted := s.usage(), s.wanted()
	a := Action{Kind: ActUnload}
	for i, m := range s.models {
		if at, ok := s.unloadAt(i, r, wanted); ok && !at.After(now) {
			m.loaded, m.askedAt = false, now
			s.dropCache(i)
			a.Unload = append(a.Unload, m.spec.Name)
		}
	}
	if len(a.Unload) == 0 {
		return Action{}, false
	}
	s.version++
	return a, true
}

// stopJob の cost は、束が割り込みで失った分に数える計算。
func (s *scheduler) stopJob(now time.Time, j *job, forJob string, cost time.Duration, gated bool) Action {
	j.bundle.ran += elapsed(now, j)
	if s.generating(now, j) {
		j.cached = j.req.PromptTokens
	}
	j.heldSince, j.overdue, j.forced, j.borrowed = time.Time{}, false, false, false
	if !gated {
		j.bundle.lost += cost
		j.restarts++
	}
	s.stopping = append(s.stopping, stop{id: j.req.JobID, forJob: forJob, model: j.model, bundle: j.bundle, seq: j.seq})
	j.state = Waiting
	j.outputTokens, j.sent, j.loading = 0, false, false
	j.started, j.computeStart = time.Time{}, time.Time{}
	j.bundle.running--
	j.bundle.waiting++
	s.version++
	return Action{Kind: ActPreempt, JobID: j.req.JobID, Model: s.models[j.model].spec.Name, Gated: gated}
}

// wakeAt は、時刻が進むだけで結論が変わりうる最も早い時刻を返す。
func (s *scheduler) wakeAt(now time.Time, high bool) time.Time {
	var at time.Time
	add := func(t time.Time) {
		if t.After(now) && (at.IsZero() || t.Before(at)) {
			at = t
		}
	}
	r, wanted := s.usage(), s.wanted()
	for i := range s.models {
		if t, ok := s.unloadAt(i, r, wanted); ok {
			add(t)
		}
	}
	if s.cfg.Policy != PolicyOrca || s.paused {
		return at
	}
	for _, j := range s.active {
		if s.reserving && j.state == Waiting && !j.bundle.held {
			add(s.lastHigh.Add(s.cfg.ReserveWindow + 1))
		}
		if j.state == Waiting && !j.heldSince.IsZero() && !j.overdue {
			add(s.overdueAt(j))
		}
		switch {
		case j.state == Waiting && !j.bundle.held:
			if !j.aged && j.bundle.class == Background {
				add(j.arrived.Add(s.cfg.AgingAfter + 1))
			}
			since := j.arrived
			if t := s.models[j.model].lastServed; t.After(since) {
				since = t
			}
			add(since.Add(s.cfg.ModelStickMax + 1))
		case j.state == Running && high:
			// 見込みを超えると残りを見積もり直すため、判断が変わりうる
			add(j.computeStart.Add(s.expected(j) + 1))
			add(j.computeStart.Add(longRun / 2))
			add(j.computeStart.Add(2 * s.prefillTime(j)))
		}
	}
	return at
}
