package main

import (
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeChild struct {
	exit    chan string
	mu      sync.Mutex
	stopped bool
}

func (c *fakeChild) Wait() string { return <-c.exit }
func (c *fakeChild) Stop() {
	c.mu.Lock()
	c.stopped = true
	c.mu.Unlock()
	c.exit <- "stopped"
}

func quick(start func() (child, error), on func(runState, string)) *supervisor {
	s := newSupervisor(start, on)
	s.backoff = []time.Duration{time.Millisecond, 2 * time.Millisecond}
	s.maxFails = 3
	return s
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("時間切れ")
		}
	}
}

func TestGivesUpAfterRepeatedFailures(t *testing.T) {
	var mu sync.Mutex
	starts := 0
	count := func() int { mu.Lock(); defer mu.Unlock(); return starts }
	s := quick(func() (child, error) {
		mu.Lock()
		defer mu.Unlock()
		if starts++; starts == 1 {
			return nil, errors.New("起動できない")
		}
		c := &fakeChild{exit: make(chan string, 1)}
		c.exit <- "落ちた"
		return c, nil
	}, nil)
	s.Start()
	waitFor(t, func() bool { st, _ := s.State(); return st == failed })
	if st, reason := s.State(); st != failed || reason != "落ちた" || count() != 3 {
		t.Fatal(st, reason, count())
	}
	s.Start() // やり直せる
	waitFor(t, func() bool { st, _ := s.State(); return st == failed && count() == 6 })
	s.Stop()
}

func TestStopAsksChild(t *testing.T) {
	c := &fakeChild{exit: make(chan string, 1)}
	s := quick(func() (child, error) { return c, nil }, nil)
	s.Start()
	s.Start()
	waitFor(t, func() bool { st, _ := s.State(); return st == running })
	s.Stop()
	s.Stop()
	if st, _ := s.State(); st != stopped || !c.stopped {
		t.Fatal(st, c.stopped)
	}
}

func TestLongRunResetsFailures(t *testing.T) {
	var mu sync.Mutex
	starts := 0
	s := quick(func() (child, error) {
		mu.Lock()
		starts++
		mu.Unlock()
		c := &fakeChild{exit: make(chan string, 1)}
		go func() { time.Sleep(20 * time.Millisecond); c.exit <- "x" }()
		return c, nil
	}, nil)
	s.stable = 5 * time.Millisecond
	s.Start()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return starts > 4 })
	s.Stop()
}
