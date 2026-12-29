package sched

import (
	"slices"
	"time"
)

const (
	previewJobs  = 300 // 先送りで1件ずつ追う待機の上限
	previewSteps = 1000
)

// eta は実行順に仕事量を積み上げて、束ごとの完了予定を幅で出す。
func (s *scheduler) eta(now time.Time, order []*bundle) map[*bundle][2]time.Time {
	work := map[*bundle]float64{}
	for _, j := range s.active {
		par := s.parallel(j.model)
		d := s.expected(j)
		if j.state == Running {
			d, _ = s.remaining(now, j)
		}
		work[j.bundle] += d.Seconds() / par
	}
	out := map[*bundle][2]time.Time{}
	var ahead [2]float64 // ローカルとクラウドは並んで進む
	last := -1
	for i, m := range s.models {
		if m.loaded {
			last = i
			break
		}
	}
	// 対話の返答中は、長い入力の仕事は返答が終わるか上限まで始まらない
	chat, chatLeft := s.chatRunning(now)
	for _, b := range order {
		base := b.class == Background && s.gate.BackgroundStopped
		if b.held || base || (s.gate.LocalStopped && !s.remote(s.byName[b.model])) {
			continue
		}
		i := s.byName[b.model]
		m := s.models[i]
		rest := 0
		if b.total > 0 {
			rest = max(b.total-b.done-b.failed-b.waiting-b.running, 0)
		}
		w := work[b]
		if w == 0 && rest == 0 {
			continue
		}
		side := 0
		if m.spec.Remote {
			side = 1
		} else {
			if !m.loaded && i != last {
				ahead[side] += m.load
			}
			last = i
		}
		if chat && slices.ContainsFunc(s.active, func(j *job) bool {
			return j.bundle == b && j.state == Waiting && !j.overdue && s.chatRule(j) && s.longInput(j)
		}) {
			ahead[side] = max(ahead[side], min(chatLeft, s.cfg.ChatDeferMax).Seconds())
		}
		w += float64(rest) * (b.promptEMA/m.prefill + b.outEMA/m.generate) / s.parallel(i)
		ahead[side] += w
		if b.total > 0 && b.samples >= 3 && !s.paused {
			out[b] = [2]time.Time{now.Add(seconds(ahead[side] * 0.8)), now.Add(seconds(ahead[side] * 1.3))}
		}
	}
	return out
}

// pairGain は2件を同時に生成したときの合計速度(1件比、実測約1.55)。
// 3件以上は測っていないので同じ値にする。
const pairGain = 1.55

// parallel はモデル m の仕事を同時に進めたときの合計速度(1件比)。
func (s *scheduler) parallel(m int) float64 {
	n := s.cfg.MaxParallel
	if s.remote(m) {
		n = s.cfg.MaxRemote
	}
	n = max(1, min(n, s.models[m].spec.Slots))
	if s.remote(m) || n == 1 {
		return float64(n)
	}
	return pairGain
}

// fork は先送り用の複製を作る。件数が多い束は先頭だけを残し、残りの分を重みに含める。
func (s *scheduler) fork() *scheduler {
	c := *s
	c.paused, c.gate = false, Gate{}
	c.cfg.IdleUnload = -1
	c.done, c.doneRing, c.doneNext = map[string]bool{}, nil, 0
	c.stopping = nil // 後始末はすぐ済むとみなす
	c.models = make([]*model, len(s.models))
	for i, m := range s.models {
		v := *m
		c.models[i] = &v
	}
	copies := map[*bundle]*bundle{}
	c.bundles = make([]*bundle, len(s.bundles))
	c.keys = map[string]*bundle{}
	for i, b := range s.bundles {
		v := *b
		c.bundles[i], copies[b], c.keys[v.key] = &v, &v, &v
	}
	c.apps = map[string]*app{}
	for k, a := range s.apps {
		v := *a
		c.apps[k] = &v
	}
	limit := max(1, previewJobs/max(1, len(s.bundles)))
	kept := map[*bundle]int{}
	c.active, c.jobs = nil, map[string]*job{}
	for _, j := range s.active {
		v := *j
		v.bundle = copies[j.bundle]
		if v.state == Waiting {
			if kept[v.bundle] >= limit {
				v.bundle.waiting--
				continue
			}
			kept[v.bundle]++
		}
		c.active = append(c.active, &v)
		c.jobs[v.req.JobID] = &v
	}
	total := map[*bundle]int{}
	for _, j := range s.active {
		if j.state == Waiting {
			total[copies[j.bundle]]++
		}
	}
	for _, j := range c.active {
		if j.state == Waiting {
			j.weight = float64(total[j.bundle]) / float64(kept[j.bundle])
		}
	}
	return &c
}

// run は見積もりどおりに進むと仮定して、束ごとの完了時刻を求める。
func (s *scheduler) run(now time.Time) map[string]time.Time {
	type ev struct {
		at time.Time
		id string
	}
	var running []ev
	for _, j := range s.active {
		if j.state == Running {
			d, _ := s.remaining(now, j)
			running = append(running, ev{now.Add(d), j.req.JobID})
		}
	}
	end := map[string]time.Time{}
	t := now
	for step := 0; step < previewSteps; step++ {
		a := s.Next(t)
		switch a.Kind {
		case ActStart:
			j := s.jobs[a.JobID]
			d := s.expected(j)
			if j.weight > 1 {
				d = time.Duration(float64(d) * j.weight)
			}
			if a.Load {
				d += seconds(s.models[j.model].load)
			}
			j.loading = false
			running = append(running, ev{t.Add(d), a.JobID})
			continue
		case ActPreempt:
			running = slices.DeleteFunc(running, func(e ev) bool { return e.id == a.JobID })
			_ = s.Released(t, a.JobID)
			continue
		}
		if len(running) == 0 {
			break // 残りは保留だけ
		}
		first := 0
		for i := range running {
			if running[i].at.Before(running[first].at) {
				first = i
			}
		}
		e := running[first]
		if !a.WakeAt.IsZero() && a.WakeAt.Before(e.at) {
			t = a.WakeAt
			continue
		}
		t = e.at
		running = slices.Delete(running, first, first+1)
		j := s.jobs[e.id]
		b := j.bundle
		b.running--
		s.remove(j, Done)
		b.last = t
		if b.waiting == 0 && b.running == 0 {
			end[b.id] = t
		}
	}
	return end
}

// PreviewMove は並べ替えた場合としない場合を先送りして、束ごとの差を返す。
func (s *scheduler) PreviewMove(now time.Time, m Move) ([]Impact, error) {
	b := s.findBundle(m.BundleID)
	if b == nil {
		return nil, ErrNotFound
	}
	if _, _, err := s.moveTarget(m); err != nil {
		return nil, err
	}
	base, moved := s.fork(), s.fork()
	other, after, _ := moved.moveTarget(m)
	if o := moved.findBundle(m.BundleID); o != other {
		moved.applyMove(now, o, other, after, m.Top)
	}
	x, y := base.run(now), moved.run(now)
	out := []Impact{}
	for _, o := range s.bundles {
		a, ok1 := x[o.id]
		c, ok2 := y[o.id]
		if ok1 && ok2 {
			out = append(out, Impact{BundleID: o.id, Delta: c.Sub(a)})
		}
	}
	return out, nil
}
