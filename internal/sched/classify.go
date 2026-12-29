package sched

import "time"

const (
	quickGap  = 2 * time.Second // これ以内の次の依頼は機械的とみなす
	humanGap  = 3 * time.Second // これ以上空けば人の操作とみなす
	quickRuns = 3
	manyAtOne = 3
)

type app struct {
	active    int // 待機と実行中
	lastReply time.Time
	lastSeen  time.Time
	streak    int
	inferred  Class
	seen      bool
	userClass *Class // 利用者の修正。次の束から効く
}

func (s *scheduler) appFor(name string) *app {
	a := s.apps[name]
	if a == nil {
		a = &app{inferred: Normal}
		s.apps[name] = a
	}
	return a
}

// infer は新しい依頼を数える前に呼ぶ。
func (a *app) infer(now time.Time, stream bool) Class {
	human := false
	if a.active == 0 && !a.lastReply.IsZero() {
		gap := now.Sub(a.lastReply)
		if gap <= quickGap {
			a.streak++
		} else {
			a.streak = 0
			human = gap >= humanGap
		}
	}
	switch {
	case a.active+1 >= manyAtOne || a.streak >= quickRuns:
		a.inferred = Background
	case !a.seen || human:
		a.inferred = Normal
		if stream {
			a.inferred = Interactive
		}
	}
	a.seen = true
	a.lastSeen = now
	return a.inferred
}

// classify は束の優先度を ByUser > ByRequest > ByApp > ByInference で決める。
func (s *scheduler) classify(b *bundle, a *app, r Request, inferred Class) {
	// 推定は同じアプリの推定に頼る束すべてに反映する
	for _, o := range s.bundles {
		if o.app == r.App && o.source == ByInference && o != b {
			s.setClass(o, inferred, ByInference)
		}
	}
	if r.Class != nil {
		c := min(*r.Class, Interactive)
		b.reqClass = &c
	}
	if b.source == ByUser {
		return
	}
	if r.Class != nil {
		s.setClass(b, min(*r.Class, Interactive), ByRequest)
		return
	}
	if a.userClass != nil {
		s.setClass(b, *a.userClass, ByApp)
		return
	}
	if c, ok := s.cfg.AppClass[r.App]; ok {
		s.setClass(b, c, ByApp)
		return
	}
	s.setClass(b, inferred, ByInference)
}
