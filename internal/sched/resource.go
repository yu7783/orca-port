package sched

import (
	"cmp"
	"slices"
	"time"
)

// resources は枠とVRAMの使用状況の写し。仮に置いてみる計算にも使う。
type resources struct {
	loaded []bool
	busy   []int // モデルごとの実行中と後始末中
	total  int
	low    []int // そのうち対話未満
	lows   int
	remote int // クラウドの実行中。total と lows には含めない
}

func (r resources) clone() resources {
	r.loaded, r.busy, r.low = slices.Clone(r.loaded), slices.Clone(r.busy), slices.Clone(r.low)
	return r
}

func (r *resources) add(m int, low bool, n int) {
	r.busy[m] += n
	r.total += n
	if low {
		r.low[m] += n
		r.lows += n
	}
}

func (r *resources) release(m int, low bool) { r.add(m, low, -1) }

func (s *scheduler) occupy(r *resources, m int, low bool) {
	if s.remote(m) {
		r.busy[m]++
		r.remote++
		return
	}
	r.add(m, low, 1)
}

func (s *scheduler) usage() resources {
	n := len(s.models)
	r := resources{loaded: make([]bool, n), busy: make([]int, n), low: make([]int, n)}
	for i, m := range s.models {
		r.loaded[i] = m.loaded
	}
	for _, j := range s.active {
		if j.state == Running {
			s.occupy(&r, j.model, s.classOf(j) < Interactive)
		}
	}
	for _, p := range s.stopping {
		r.add(p.model, true, 1) // 止めるのは対話未満だけ
	}
	return r
}

func (s *scheduler) budget() float64 {
	return float64(s.cfg.VRAMMB) * (1 - s.cfg.VRAMReserve)
}

func (s *scheduler) vram(i int) float64 { return float64(s.models[i].spec.VRAMMB) }

type placement struct {
	ok       bool
	reserved bool // 対話用の予約のために始められない
	unload   []int
	code     string // busy, vram, model_switch
	shortMB  float64
}

// reserveFull は、対話未満の仕事が予約分を除いた枠を使い切っているか。
// 予約で1件も動かなくならないように、最低1枠は残す。
func (s *scheduler) reserveFull(r resources, m int) bool {
	if !s.reserving {
		return false
	}
	keep := s.cfg.ReserveInteractive
	return r.lows >= max(1, s.cfg.MaxParallel-keep) || r.low[m] >= max(1, s.models[m].spec.Slots-keep)
}

// fit はモデル m の仕事を今始められるかを調べる。low は対話未満の仕事。
// 規則が orca 以外なら同居せず、常に1モデルだけを載せる。
// waiting はモデルごとの待機件数で、降ろす順を決めるのに使う。
func (s *scheduler) fit(now time.Time, r resources, m int, low bool, waiting []int) placement {
	if s.remote(m) {
		if r.remote >= s.cfg.MaxRemote || r.busy[m] >= s.models[m].spec.Slots {
			return placement{code: "busy"}
		}
		return placement{ok: true}
	}
	full := r.total >= s.cfg.MaxParallel || r.busy[m] >= s.models[m].spec.Slots
	reserved := !full && low && s.reserveFull(r, m)
	full = full || reserved
	busy := placement{code: "busy", reserved: reserved}
	var others []int
	used := 0.0
	for i := range s.models {
		if i != m && !s.remote(i) && (r.loaded[i] || r.busy[i] > 0) {
			others = append(others, i)
			used += s.vram(i)
		}
	}
	if s.cfg.Policy != PolicyOrca {
		var p placement
		for _, i := range others {
			if r.busy[i] > 0 {
				return placement{code: "model_switch"}
			}
			p.unload = append(p.unload, i)
		}
		if full {
			return busy
		}
		p.ok = true
		return p
	}

	need := used + s.vram(m) - s.budget()
	p := placement{ok: true}
	if need <= 0 {
		if full {
			return busy
		}
		return p
	}
	var idle []int
	for _, i := range others {
		if r.busy[i] == 0 {
			idle = append(idle, i)
		}
	}
	// 降ろすと次に困る度合いが小さいものから
	recent := func(i int) int {
		t := s.models[i].lastInteractive
		if !t.IsZero() && now.Sub(t) <= s.cfg.ModelStickMax {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(idle, func(a, b int) int {
		return cmp.Or(
			cmp.Compare(min(waiting[a], 1), min(waiting[b], 1)),
			cmp.Compare(recent(a), recent(b)),
			s.models[a].lastServed.Compare(s.models[b].lastServed),
		)
	})
	left := len(others)
	for _, i := range idle {
		if need <= 0 {
			break
		}
		p.unload = append(p.unload, i)
		need -= s.vram(i)
		left--
	}
	// 単独でも収まらないモデルは、他がすべて降りていれば許す
	if need > 0 && left > 0 {
		return placement{code: "vram", shortMB: need}
	}
	if full {
		return busy
	}
	return p
}

// keepsRoom は、m を始めても、待たされている blocked の場所が残るかを調べる。
func (s *scheduler) keepsRoom(r resources, m, blocked int) bool {
	sum := s.vram(blocked)
	only := true
	for i := range s.models {
		if i != blocked && !s.remote(i) && (i == m || r.busy[i] > 0) {
			sum += s.vram(i)
			only = false
		}
	}
	return only || sum <= s.budget()
}

func (s *scheduler) place(r *resources, m int, low bool, p placement) {
	for _, i := range p.unload {
		r.loaded[i] = false
	}
	if !s.remote(m) {
		r.loaded[m] = true
	}
	s.occupy(r, m, low)
}
