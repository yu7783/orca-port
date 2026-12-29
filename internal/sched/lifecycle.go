package sched

import (
	"fmt"
	"slices"
	"time"
)

// Submit は仕事を待ち行列に入れる。
func (s *scheduler) Submit(now time.Time, r Request) (JobView, error) {
	if r.JobID == "" || (r.Class != nil && (*r.Class < Background || *r.Class > Urgent)) {
		return JobView{}, ErrInvalid
	}
	m, ok := s.byName[r.Model]
	if !ok {
		return JobView{}, fmt.Errorf("%w: %q", ErrModel, r.Model)
	}
	if s.jobs[r.JobID] != nil || s.done[r.JobID] || s.stopIndex(r.JobID) >= 0 {
		return JobView{}, ErrDuplicate
	}
	r.PromptTokens = max(r.PromptTokens, 0)
	r.MaxTokens = max(r.MaxTokens, 0)
	if r.Class != nil {
		c := *r.Class // 呼び出し側の変数と切り離す
		r.Class = &c
	}
	s.tick(now)

	a := s.appFor(r.App)
	inferred := a.infer(now, r.Stream)
	a.active++
	b := s.bundleFor(r)
	s.classify(b, a, r, inferred)

	s.jobSeq++
	j := &job{req: r, seq: s.jobSeq, bundle: b, model: m, state: Waiting, arrived: now}
	s.jobs[r.JobID] = j
	s.active = append(s.active, j)
	b.waiting++
	b.last = now
	if s.classOf(j) >= Interactive && !s.remote(m) {
		s.noteHigh(now)
	}
	s.version++
	s.markReserve(now)
	return s.jobView(j, s.reasons(now)), nil
}

// noteHigh は対話以上の依頼が届く間隔を覚える。
func (s *scheduler) noteHigh(now time.Time) {
	if !s.highAt.IsZero() {
		s.highGap = ema(s.highGap, max(now.Sub(s.highAt).Seconds(), 0), s.highGaps)
		s.highGaps++
	}
	s.highAt = now
}

// SetGate は外からの停止条件を置き換える。
func (s *scheduler) SetGate(now time.Time, g Gate) {
	if s.gate != g {
		s.gate = g
		s.version++
	}
	s.tick(now)
}

// Progress は進み具合を記録する。実行中でない仕事への通知は無視する。
func (s *scheduler) Progress(_ time.Time, jobID string, outputTokens int, sent bool) {
	j := s.jobs[jobID]
	if j == nil || j.state != Running {
		return
	}
	j.outputTokens = max(j.outputTokens, outputTokens)
	j.sent = j.sent || sent
}

// Finish は実行中の仕事を終える。
func (s *scheduler) Finish(now time.Time, jobID string, r Result) error {
	j := s.jobs[jobID]
	if j == nil {
		return ErrNotFound
	}
	if j.state != Running {
		return errNotRunning
	}
	if r.State != Done && r.State != Failed && r.State != Cancelled {
		return ErrInvalid
	}
	s.learn(j, r)
	b := j.bundle
	b.running--
	b.ran += elapsed(now, j)
	s.models[j.model].lastUsed = now
	if s.classOf(j) >= Interactive && !s.remote(j.model) {
		s.lastHigh = now
	}
	switch r.State {
	case Done:
		b.done++
	case Failed:
		b.failed++
	}
	b.last = now
	if a := s.apps[b.app]; a != nil && r.State != Cancelled {
		a.lastReply = now
	}
	s.remove(j, r.State)
	s.tick(now)
	return nil
}

// Released は割り込んだ仕事の枠を空ける。
func (s *scheduler) Released(now time.Time, jobID string) error {
	i := s.stopIndex(jobID)
	if i < 0 {
		return ErrNotFound
	}
	s.models[s.stopping[i].model].lastUsed = now
	s.stopping = slices.Delete(s.stopping, i, i+1)
	s.version++
	s.tick(now)
	return nil
}

func (s *scheduler) stopIndex(id string) int {
	return slices.IndexFunc(s.stopping, func(p stop) bool { return p.id == id })
}

func (s *scheduler) remove(j *job, state JobState) {
	j.state = state
	delete(s.jobs, j.req.JobID)
	if i := slices.Index(s.active, j); i >= 0 {
		s.active = slices.Delete(s.active, i, i+1)
	}
	if a := s.apps[j.bundle.app]; a != nil {
		a.active--
	}
	s.remember(j.req.JobID)
	s.version++
}

// ModelLoaded は読み込みの完了を受け取る。
func (s *scheduler) ModelLoaded(now time.Time, name string, took time.Duration) {
	i, ok := s.byName[name]
	if !ok || s.remote(i) {
		return
	}
	m := s.models[i]
	if !m.loaded || took > 0 {
		m.lastUsed = now
	}
	if took > 0 {
		m.load = ema(m.load, took.Seconds(), m.loads)
		m.loads++
	}
	for _, j := range s.active {
		if j.state == Running && j.model == i && j.loading {
			j.loading = false
			j.computeStart = now
		}
	}
	if !m.loaded {
		m.loaded = true
		s.version++
	}
}

// ModelUnloaded はモデルが降りたことを受け取る。
func (s *scheduler) ModelUnloaded(_ time.Time, name string) {
	if i, ok := s.byName[name]; ok && s.models[i].loaded {
		s.models[i].loaded = false
		s.dropCache(i)
		s.version++
	}
}

// CancelJob は待機中の仕事を取り消す。実行中なら呼び出し側が止めて Finish する。
func (s *scheduler) CancelJob(now time.Time, jobID string) (bool, error) {
	j := s.jobs[jobID]
	if j == nil {
		return false, ErrNotFound
	}
	if j.state == Running {
		return true, nil
	}
	j.bundle.waiting--
	s.remove(j, Cancelled)
	s.tick(now)
	return false, nil
}

// CancelBundle は束の待機中をすべて取り消す。
func (s *scheduler) CancelBundle(now time.Time, version int64, bundleID string) ([]string, error) {
	b, err := s.target(version, bundleID)
	if err != nil {
		return nil, err
	}
	var running []string
	for _, j := range slices.Clone(s.active) {
		if j.bundle != b {
			continue
		}
		if j.state == Running {
			running = append(running, j.req.JobID)
			continue
		}
		b.waiting--
		s.remove(j, Cancelled)
	}
	s.tick(now)
	return running, nil
}
