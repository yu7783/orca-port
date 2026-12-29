package sched

import (
	"math"
	"slices"
	"time"
)

func (s *scheduler) target(version int64, bundleID string) (*bundle, error) {
	if version != 0 && version != s.version {
		return nil, ErrConflict
	}
	b := s.findBundle(bundleID)
	if b == nil {
		return nil, ErrNotFound
	}
	return b, nil
}

// SetClass は利用者が束の優先度を決める。最優先以外はアプリの次の束にも引き継ぐ。
func (s *scheduler) SetClass(now time.Time, version int64, bundleID string, c Class) error {
	if c < Background || c > Urgent {
		return ErrInvalid
	}
	b, err := s.target(version, bundleID)
	if err != nil {
		return err
	}
	s.setClass(b, c, ByUser)
	b.pinned, b.rank = false, 0
	if c != Urgent {
		v := c
		s.appFor(b.app).userClass = &v
	}
	s.version++
	s.tick(now)
	return nil
}

// ResetClass は束の優先度を自動の判定に戻す。
func (s *scheduler) ResetClass(now time.Time, version int64, bundleID string) error {
	b, err := s.target(version, bundleID)
	if err != nil {
		return err
	}
	a := s.appFor(b.app)
	a.userClass = nil
	a.lastSeen = now
	// 覚えた既定を使っていた同じアプリの束も戻す
	for _, o := range s.bundles {
		if o != b && !(o.app == b.app && o.source == ByApp) {
			continue
		}
		if o.reqClass != nil {
			s.setClass(o, *o.reqClass, ByRequest)
		} else if c, ok := s.cfg.AppClass[o.app]; ok {
			s.setClass(o, c, ByApp)
		} else {
			s.setClass(o, a.inferred, ByInference)
		}
	}
	b.pinned, b.rank = false, 0
	s.version++
	s.tick(now)
	return nil
}

// Hold は束を保留にする。実行中の仕事は止めない。
func (s *scheduler) Hold(now time.Time, version int64, bundleID string, held bool) error {
	b, err := s.target(version, bundleID)
	if err != nil {
		return err
	}
	if b.held != held {
		b.held = held
		s.version++
	}
	s.tick(now)
	return nil
}

// MoveBundle は手動の並べ替え。
func (s *scheduler) MoveBundle(now time.Time, version int64, m Move) error {
	b, err := s.target(version, m.BundleID)
	if err != nil {
		return err
	}
	other, after, err := s.moveTarget(m)
	if err != nil {
		return err
	}
	if other == b {
		return nil
	}
	s.applyMove(now, b, other, after, m.Top)
	s.version++
	s.tick(now)
	return nil
}

// moveTarget は移動先の相手の束と、その直後かどうかを返す。
func (s *scheduler) moveTarget(m Move) (*bundle, bool, error) {
	if (m.Top && (m.Before != "" || m.After != "")) || (m.Before != "" && m.After != "") {
		return nil, false, ErrInvalid
	}
	id := m.Before + m.After
	if id == "" {
		return nil, false, nil
	}
	o := s.findBundle(id)
	if o == nil {
		return nil, false, ErrNotFound
	}
	return o, m.After != "", nil
}

// applyMove の other は相手の束。after ならその直後、そうでなければ直前に置く。
func (s *scheduler) applyMove(now time.Time, b, other *bundle, after, top bool) {
	offset := 0
	if after {
		offset = 1
	}
	switch {
	case top:
		s.setClass(b, Urgent, ByUser)
		b.rank = 0
		s.pinSeq++
		b.pinned, b.pinSeq = true, s.pinSeq
	case other != nil && other.pinned:
		s.setClass(b, other.class, ByUser)
		b.pinned, b.rank = true, 0
		var list []*bundle
		for _, o := range s.bundles {
			if o.pinned && o != b {
				list = append(list, o)
			}
		}
		slices.SortStableFunc(list, func(x, y *bundle) int { return int(y.pinSeq - x.pinSeq) })
		list = slices.Insert(list, slices.Index(list, other)+offset, b)
		for i := len(list) - 1; i >= 0; i-- {
			s.pinSeq++
			list[i].pinSeq = s.pinSeq
		}
	default:
		class := b.class
		if other != nil {
			class = other.class
		}
		// 現在の実行見込みの順を手動の順番として固定する
		var list []*bundle
		for _, o := range s.bundleOrder(now) {
			if o != b && !o.pinned && o.class == class {
				list = append(list, o)
			}
		}
		at := len(list)
		if other != nil {
			at = slices.Index(list, other) + offset
		}
		list = slices.Insert(list, at, b)
		if b.class != class || other != nil {
			s.setClass(b, class, ByUser)
		}
		b.pinned = false
		for i, o := range list {
			o.rank, o.rankClass = i+1, class
		}
	}
}

func rankOf(b *bundle, c Class) int {
	if b.rank > 0 && b.rankClass == c {
		return b.rank
	}
	return math.MaxInt
}

// Pause は新しい開始と割り込みを止める。
func (s *scheduler) Pause(now time.Time, paused bool) {
	if s.paused != paused {
		s.paused = paused
		s.version++
	}
	s.tick(now)
}
