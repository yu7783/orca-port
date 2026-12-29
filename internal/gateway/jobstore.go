package gateway

import (
	"cmp"
	"errors"
	"slices"
	"sync"
	"time"

	"orcaport/internal/store"
)

const (
	resultTTL = time.Hour
	resultMax = 200
)

// jobStore は受付番号方式の保存先。*store.Store か、指定がないときのメモリ版。
type jobStore interface {
	Accept(store.NewJob) error
	Start(id string) error
	Requeue(id string) error
	Finish(id string, result []byte) error
	Fail(id, reason string) error
	Cancel(id string) error
	Retry(id string) error
	Delete(id string) error
	Get(id string) (store.Job, bool)
	Jobs() []store.Job
	Request(id string) ([]byte, error)
	Result(id string) ([]byte, error)
	PutBundle(store.Bundle) error
	Bundles() []store.Bundle
	Persistent() bool
}

var _ jobStore = (*store.Store)(nil)

type memJob struct {
	store.Job
	req, res []byte
}

// memStore は保存先がないときの代わり。終了した仕事は1時間、200件まで。
type memStore struct {
	mu       sync.Mutex
	now      func() time.Time
	jobs     map[string]*memJob
	finished []string // 終了した順
	order    uint64
}

func newMemStore(now func() time.Time) *memStore {
	return &memStore{now: now, jobs: map[string]*memJob{}}
}

// sweep は期限切れと上限超えを捨てる。呼び出し側が mu を持つ。
func (s *memStore) sweep() {
	n := 0
	for n < len(s.finished) {
		j := s.jobs[s.finished[n]]
		if j != nil && len(s.finished)-n <= resultMax && s.now().Sub(j.Finished) < resultTTL {
			break
		}
		delete(s.jobs, s.finished[n])
		n++
	}
	s.finished = slices.Delete(s.finished, 0, n)
}

func (s *memStore) change(id string, edit func(*memJob), from ...store.State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil {
		return store.ErrNotFound
	}
	if !slices.Contains(from, j.State) {
		return store.ErrState
	}
	edit(j)
	if j.State.Finished() {
		j.Finished = s.now()
		s.finished = append(s.finished, id)
		s.sweep()
	}
	return nil
}

func (s *memStore) Accept(n store.NewJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	s.order++
	s.jobs[n.ID] = &memJob{Job: store.Job{ID: n.ID, BundleID: n.BundleID, App: n.App, Params: n.Params,
		State: store.Accepted, Order: s.order, Created: s.now()}, req: n.Request}
	return nil
}

func (s *memStore) Start(id string) error {
	return s.change(id, func(j *memJob) { j.State = store.Running }, store.Accepted)
}

func (s *memStore) Requeue(id string) error {
	return s.change(id, func(j *memJob) { j.State = store.Accepted }, store.Running)
}

func (s *memStore) Finish(id string, result []byte) error {
	return s.change(id, func(j *memJob) { j.State, j.res, j.req = store.Done, result, nil }, store.Accepted, store.Running)
}

func (s *memStore) Fail(id, reason string) error {
	return s.change(id, func(j *memJob) { j.State, j.Error = store.Failed, reason }, store.Accepted, store.Running)
}

func (s *memStore) Cancel(id string) error {
	return s.change(id, func(j *memJob) { j.State = store.Cancelled }, store.Accepted, store.Running)
}

func (s *memStore) Retry(id string) error {
	err := s.change(id, func(j *memJob) { j.State, j.Error, j.Finished = store.Accepted, "", time.Time{} }, store.Failed)
	if err == nil {
		s.mu.Lock()
		s.finished = slices.DeleteFunc(s.finished, func(f string) bool { return f == id })
		s.mu.Unlock()
	}
	return err
}

func (s *memStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, id)
	s.finished = slices.DeleteFunc(s.finished, func(f string) bool { return f == id })
	return nil
}

func (s *memStore) Get(id string) (store.Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	j := s.jobs[id]
	if j == nil {
		return store.Job{}, false
	}
	return j.Job, true
}

func (s *memStore) Jobs() []store.Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	var out []store.Job
	for _, j := range s.jobs {
		out = append(out, j.Job)
	}
	slices.SortFunc(out, func(a, b store.Job) int { return cmp.Compare(a.Order, b.Order) })
	return out
}

func (s *memStore) body(id string, result bool) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil {
		return nil, store.ErrNotFound
	}
	b := j.req
	if result {
		b = j.res
	}
	if b == nil {
		return nil, errors.New("本文がありません")
	}
	return b, nil
}

func (s *memStore) Request(id string) ([]byte, error) { return s.body(id, false) }
func (s *memStore) Result(id string) ([]byte, error)  { return s.body(id, true) }

// 束の状態は再起動をまたがないので残さない。
func (s *memStore) PutBundle(store.Bundle) error { return nil }
func (s *memStore) Bundles() []store.Bundle      { return nil }
func (s *memStore) Persistent() bool             { return false }
