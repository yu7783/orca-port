package sched

import (
	"errors"
	"time"
)

// Manual は画面からの手動の操作。New が返す Scheduler はこれも実装する。
type Manual interface {
	// Reserve は手動の読み込みの前に、VRAMに収まることを確かめて載っている扱いにする。
	Reserve(now time.Time, model string) error
	// Evict は使っていないモデルを降りた扱いにする。実際に降ろすのは呼び出し側。
	Evict(now time.Time, model string) error
	// SetIdleUnload は使わないモデルを降ろすまでの時間を変える。0以下は降ろさない。
	SetIdleUnload(now time.Time, d time.Duration)
}

var (
	// ErrBusy は使用中のため操作できない。
	ErrBusy = errors.New("使用中のモデルは操作できません")
	// ErrNoRoom はVRAMが足りない。
	ErrNoRoom = errors.New("VRAMが足りません。先に他のモデルを降ろしてください")
)

var _ Manual = (*scheduler)(nil)

func (s *scheduler) Reserve(now time.Time, name string) error {
	i, ok := s.byName[name]
	if !ok || s.remote(i) {
		return ErrModel
	}
	if s.gate.LocalStopped {
		return errors.New("このPCでの実行を停止しています: " + s.gate.Detail)
	}
	m := s.models[i]
	if !m.loaded {
		used, others := 0.0, 0
		r := s.usage()
		for k := range s.models {
			if k != i && !s.remote(k) && (r.loaded[k] || r.busy[k] > 0) {
				used += s.vram(k)
				others++
			}
		}
		// 単独でも収まらないモデルは、他がなければ許す(自動の読み込みと同じ)
		if others > 0 && (s.cfg.Policy != PolicyOrca || used+s.vram(i) > s.budget()) {
			return ErrNoRoom
		}
		m.loaded = true
		s.version++
	}
	m.lastUsed = now
	s.tick(now)
	return nil
}

func (s *scheduler) Evict(now time.Time, name string) error {
	i, ok := s.byName[name]
	if !ok || s.remote(i) {
		return ErrModel
	}
	if s.usage().busy[i] > 0 {
		return ErrBusy
	}
	if m := s.models[i]; m.loaded {
		m.loaded, m.askedAt = false, now
		s.version++
	}
	s.tick(now)
	return nil
}

func (s *scheduler) SetIdleUnload(now time.Time, d time.Duration) {
	if d <= 0 {
		d = -1
	}
	s.cfg.IdleUnload = d
	s.tick(now)
}
