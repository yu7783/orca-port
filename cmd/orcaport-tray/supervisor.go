package main

import (
	"context"
	"sync"
	"time"
)

// child は見張る対象。Wait は終わるまで戻らず、理由を返す。
// Stop は正常な終了を頼み、終わらなければ強制的に止める。
type child interface {
	Wait() string
	Stop()
}

type runState int

const (
	stopped runState = iota
	running
	restarting // 間を置いて起動し直すのを待っている
	failed     // 続けて失敗したので、やめた
)

// supervisor は本体を起動し、落ちたら間隔を延ばしながら起動し直す。
type supervisor struct {
	start    func() (child, error)
	backoff  []time.Duration
	maxFails int
	stable   time.Duration // これより長く動けば、失敗の数え直し
	onChange func(runState, string)

	op     sync.Mutex // Start と Stop を順に行う
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	state  runState
	reason string
}

func newSupervisor(start func() (child, error), onChange func(runState, string)) *supervisor {
	return &supervisor{
		start:    start,
		backoff:  []time.Duration{time.Second, 3 * time.Second, 10 * time.Second, 30 * time.Second},
		maxFails: 5,
		stable:   time.Minute,
		onChange: onChange,
	}
}

func (s *supervisor) State() (runState, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.reason
}

func (s *supervisor) set(state runState, reason string) {
	s.mu.Lock()
	s.state, s.reason = state, reason
	s.mu.Unlock()
	if s.onChange != nil {
		s.onChange(state, reason)
	}
}

// Start は見張りを始める。動いていれば何もしない。失敗で止まった後は数え直す。
func (s *supervisor) Start() {
	s.op.Lock()
	defer s.op.Unlock()
	if s.done != nil {
		select {
		case <-s.done:
		default:
			return
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.done = cancel, make(chan struct{})
	go s.loop(ctx, s.done)
}

// Stop は本体を終わらせ、終わるまで待つ。
func (s *supervisor) Stop() {
	s.op.Lock()
	defer s.op.Unlock()
	if s.done == nil {
		return
	}
	s.cancel()
	<-s.done
	s.done = nil
}

func (s *supervisor) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	fails := 0
	for ctx.Err() == nil {
		began := time.Now()
		var reason string
		c, err := s.start()
		if err != nil {
			reason = err.Error()
		} else {
			s.set(running, "")
			exit := make(chan string, 1)
			go func() { exit <- c.Wait() }()
			select {
			case <-ctx.Done():
				c.Stop()
				<-exit
				s.set(stopped, "")
				return
			case reason = <-exit:
			}
		}
		if time.Since(began) >= s.stable {
			fails = 0
		}
		if fails++; fails >= s.maxFails {
			s.set(failed, reason)
			return
		}
		s.set(restarting, reason)
		select {
		case <-ctx.Done():
		case <-time.After(s.backoff[min(fails, len(s.backoff))-1]):
		}
	}
	s.set(stopped, "")
}
