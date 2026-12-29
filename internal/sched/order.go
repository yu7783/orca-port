package sched

import (
	"cmp"
	"math"
	"slices"
	"time"
)

type candidate struct {
	j        *job
	class    Class
	pin      int64
	rank     int
	starving bool
	affinity int
}

func (s *scheduler) waitingByModel() []int {
	n := make([]int, len(s.models))
	for _, j := range s.active {
		if j.state == Waiting {
			n[j.model]++
		}
	}
	return n
}

// starving は、同居や親和の都合で長く後回しになっているか。
// モデルが最後に使われた時刻からも測り、切替が往復し続けないようにする。
func (s *scheduler) starving(now time.Time, j *job) bool {
	since := j.arrived
	if t := s.models[j.model].lastServed; t.After(since) {
		since = t
	}
	return now.Sub(since) > s.cfg.ModelStickMax
}

// queue は待機中の全仕事を実行したい順に並べる。保留や後始末中も含む。
func (s *scheduler) queue(now time.Time, r resources, waiting []int) []candidate {
	var list []candidate
	affinity := make([]int, len(s.models))
	if s.cfg.Policy == PolicyOrca {
		used := 0.0
		for i := range s.models {
			if !s.remote(i) && (r.loaded[i] || r.busy[i] > 0) {
				used += s.vram(i)
			}
		}
		for i := range s.models {
			switch {
			case r.loaded[i] || s.remote(i):
			case used+s.vram(i) <= s.budget():
				affinity[i] = 1
			default:
				affinity[i] = 2
			}
		}
	}
	for _, j := range s.active {
		if j.state != Waiting {
			continue
		}
		c := candidate{j: j, rank: math.MaxInt}
		if s.cfg.Policy != PolicyFIFO {
			c.class = s.classOf(j)
			c.rank = rankOf(j.bundle, c.class)
			if j.bundle.pinned {
				c.pin = j.bundle.pinSeq
			}
		}
		if s.cfg.Policy == PolicyOrca {
			c.starving = j.starved
			c.affinity = affinity[j.model]
		}
		list = append(list, c)
	}
	orca := s.cfg.Policy == PolicyOrca
	slices.SortFunc(list, func(a, b candidate) int {
		n := cmp.Or(
			cmp.Compare(b.pin, a.pin),
			cmp.Compare(b.class, a.class),
			cmp.Compare(a.rank, b.rank),
		)
		if n != 0 || !orca {
			return cmp.Or(n, cmp.Compare(a.j.seq, b.j.seq))
		}
		if a.starving != b.starving {
			if a.starving {
				return -1
			}
			return 1
		}
		if !a.starving {
			n = cmp.Or(cmp.Compare(a.affinity, b.affinity), cmp.Compare(a.j.bundle.served, b.j.bundle.served))
		}
		return cmp.Or(n, cmp.Compare(a.j.seq, b.j.seq))
	})
	return list
}

// eligibility は開始してよい仕事かを判定する関数を返す。
func (s *scheduler) eligibility() func(*job) bool {
	first := map[*bundle]int64{} // 後始末中の仕事より後の仕事は、順番を保つため待たせる
	ids := map[string]bool{}
	for _, p := range s.stopping {
		ids[p.id] = true
		if v, ok := first[p.bundle]; !ok || p.seq < v {
			first[p.bundle] = p.seq
		}
	}
	return func(j *job) bool {
		if j.bundle.held || ids[j.req.JobID] {
			return false
		}
		v, ok := first[j.bundle]
		return (!ok || j.seq < v) && !s.gated(j)
	}
}

// gated は外からの停止条件で始められないか。
func (s *scheduler) gated(j *job) bool {
	return s.gate.LocalStopped && !s.remote(j.model) || s.gate.BackgroundStopped && j.bundle.class == Background
}

// bundleOrder は束を実行される見込みの順に並べる。
func (s *scheduler) bundleOrder(now time.Time) []*bundle {
	seen := map[*bundle]bool{}
	var out []*bundle
	add := func(b *bundle) {
		if !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	for _, j := range s.active {
		if j.state == Running {
			add(j.bundle)
		}
	}
	for _, c := range s.queue(now, s.usage(), s.waitingByModel()) {
		if !c.j.bundle.held {
			add(c.j.bundle)
		}
	}
	for _, b := range s.bundles {
		add(b)
	}
	return out
}
