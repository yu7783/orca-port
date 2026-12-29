package core

import (
	"context"
	"errors"
	"time"

	"orcaport/internal/sched"
)

// Manual は画面からの手動の操作。New が返す Engine はこれも実装する。
type Manual interface {
	LoadModel(ctx context.Context, model string) error
	UnloadModel(ctx context.Context, model string) error
	SetIdleUnload(d time.Duration) // 0以下は降ろさない
}

var _ Manual = (*engine)(nil)

var errNoManual = errors.New("この順番待ちは手動の操作に対応していません")

func (e *engine) LoadModel(ctx context.Context, name string) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return ErrClosed
	}
	s, ok := e.s.(sched.Manual)
	if !ok {
		e.mu.Unlock()
		return errNoManual
	}
	if err := s.Reserve(e.now(), name); err != nil {
		e.mu.Unlock()
		return err
	}
	m := e.model(name)
	prev, seq := m.lastUnload, m.unloadSeq
	e.pump()
	e.mu.Unlock()
	if prev != nil {
		select {
		case <-prev.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.mu.Lock()
	if e.closed || m.unloadSeq != seq {
		e.mu.Unlock()
		return ErrCancelled
	}
	f := m.loading
	if f == nil {
		f = &flight{done: make(chan struct{})}
		m.loading = f
		e.wg.Add(1)
		go e.fly(m, name, f, seq)
	}
	e.mu.Unlock()
	// 読み込みは画面が切れても続ける
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *engine) UnloadModel(ctx context.Context, name string) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return ErrClosed
	}
	s, ok := e.s.(sched.Manual)
	if !ok {
		e.mu.Unlock()
		return errNoManual
	}
	if err := s.Evict(e.now(), name); err != nil {
		e.mu.Unlock()
		return err
	}
	e.unload(name)
	t := e.model(name).lastUnload
	e.pump()
	e.mu.Unlock()
	select {
	case <-t.done:
		return t.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *engine) SetIdleUnload(d time.Duration) {
	_ = e.op(func(now time.Time) error {
		if s, ok := e.s.(sched.Manual); ok {
			s.SetIdleUnload(now, d)
		}
		return nil
	})
}
