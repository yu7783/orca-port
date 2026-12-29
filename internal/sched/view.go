package sched

import (
	"cmp"
	"fmt"
	"time"
)

var classNames = [...]string{"裏方", "通常", "対話", "最優先"}

// reasons は待機中の全仕事の理由を、実行順にまとめて求める。
func (s *scheduler) reasons(now time.Time) map[*job]Reason {
	r := s.usage()
	waiting := s.waitingByModel()
	stopping := map[string]bool{}
	for _, p := range s.stopping {
		stopping[p.id] = true
	}
	// 同じモデルの判定結果は変わらないので一度だけ求める
	fits := map[[2]int]placement{}
	out := map[*job]Reason{}
	var top [2]Class
	var ahead [2]bool
	chat, _ := s.chatRunning(now)
	for _, c := range s.queue(now, r, waiting) {
		j := c.j
		waitsChat := chat && s.chatRule(j) && !j.overdue && s.longInput(j)
		low := s.classOf(j) < Interactive
		key := [2]int{j.model, 0}
		if low {
			key[1] = 1
		}
		p, ok := fits[key]
		if !ok {
			p = s.fit(now, r, j.model, low, waiting)
			fits[key] = p
		}
		side := 0
		if s.remote(j.model) {
			side = 1
		}
		var v Reason
		switch {
		case s.paused:
			v = Reason{"paused", "一時停止中です"}
		case j.bundle.held:
			v = Reason{"held", "保留中です"}
		case s.gated(j):
			v = Reason{"gate", cmp.Or(s.gate.Detail, "外からの停止条件により待っています")}
		case stopping[j.req.JobID]:
			v = Reason{"stopping", "中断した処理の後始末を待っています"}
		case p.code == "vram":
			v = Reason{"vram", fmt.Sprintf("VRAMが%.1fGB空くのを待っています", p.shortMB/1024)}
		case p.code == "model_switch":
			v = Reason{"model_switch", "モデルの切替を待っています"}
		case waitsChat:
			v = Reason{"chat_active", "対話の返答中のため、長い入力の開始を待っています"}
		case p.reserved:
			v = Reason{"busy", "対話用の枠を空けて待っています"}
		case ahead[side] && top[side] > c.class:
			v = Reason{"priority", classNames[top[side]] + "の処理を優先しています"}
		case j.restarts > 0:
			v = Reason{"restart", "中断したため、最初からやり直すのを待っています"}
		case side == 0 && !r.loaded[j.model]:
			v = Reason{"model_switch", "モデルの切替を待っています"}
		case p.code == "busy":
			v = Reason{"busy", "空き枠を待っています"}
		default:
			v = Reason{"busy", "順番を待っています"}
		}
		out[j] = v
		if !j.bundle.held && !s.gated(j) {
			top[side], ahead[side] = max(top[side], c.class), true
		}
	}
	// 実行中の高優先度も「優先している」理由になる
	var high [2]Class
	for _, o := range s.active {
		if o.state == Running && s.cfg.Policy != PolicyFIFO {
			side := 0
			if s.remote(o.model) {
				side = 1
			}
			high[side] = max(high[side], s.classOf(o))
		}
	}
	for j, v := range out {
		side := 0
		if s.remote(j.model) {
			side = 1
		}
		if v.Code == "busy" && v.Detail != "対話用の枠を空けて待っています" && high[side] > s.classOf(j) {
			out[j] = Reason{"priority", classNames[high[side]] + "の処理を優先しています"}
		}
	}
	return out
}

func (s *scheduler) jobView(j *job, reasons map[*job]Reason) JobView {
	v := JobView{
		ID: j.req.JobID, BundleID: j.bundle.id, App: j.req.App, Model: j.req.Model,
		State: j.state, Class: s.classOf(j), Arrived: j.arrived,
		OutputTokens: j.outputTokens, Restarts: j.restarts,
	}
	if j.state == Running {
		t := j.started
		v.Started = &t
	}
	if r, ok := reasons[j]; ok {
		v.Reason = &r
	}
	return v
}

// Snapshot は現在の全体の写しを返す。
func (s *scheduler) Snapshot(now time.Time) Snapshot {
	s.tick(now)
	out := Snapshot{
		Version: s.version, Now: now, Policy: s.cfg.Policy, Paused: s.paused, Gate: s.gate,
		Loaded: []string{}, Bundles: []BundleView{}, Jobs: []JobView{},
	}
	for _, m := range s.models {
		if m.loaded {
			out.Loaded = append(out.Loaded, m.spec.Name)
		}
	}
	reasons := s.reasons(now)
	first := map[*bundle]Reason{}
	for _, j := range s.active {
		if j.state == Running {
			out.Jobs = append(out.Jobs, s.jobView(j, nil))
		}
	}
	for _, c := range s.queue(now, s.usage(), s.waitingByModel()) {
		out.Jobs = append(out.Jobs, s.jobView(c.j, reasons))
		if _, ok := first[c.j.bundle]; !ok {
			first[c.j.bundle] = reasons[c.j]
		}
	}
	order := s.bundleOrder(now)
	eta := s.eta(now, order)
	for _, b := range order {
		v := BundleView{
			ID: b.id, Label: b.label, App: b.app, Model: b.model, Class: b.class, Source: b.source,
			Held: b.held, Pinned: b.pinned, Waiting: b.waiting, Running: b.running,
			Done: b.done, Failed: b.failed, Total: b.total, LastSeen: b.last,
		}
		if r, ok := first[b]; ok {
			v.Reason = &r
		}
		if e, ok := eta[b]; ok {
			v.EtaEarly, v.EtaLate = &e[0], &e[1]
		}
		out.Bundles = append(out.Bundles, v)
	}
	return out
}
