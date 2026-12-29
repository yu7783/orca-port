// Package sim はGPUを使わずにキューの規則を比べるシミュレーター。
// 仮想時間のイベント駆動で、同じ種なら必ず同じ結果になる。
package sim

import (
	"container/heap"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"orcaport/internal/sched"
)

// Factory は規則の実装を作る。
type Factory func(sched.Config) (sched.Scheduler, error)

// ErrViolation は sched の返答が契約に反したことを示す。
var ErrViolation = errors.New("契約違反")

const (
	unloadTime   = 300 * time.Millisecond // モデル1つの解放
	tickEvery    = time.Second            // Progress を伝える間隔
	stallLimit   = time.Hour              // 待ちがあるのに何も動かない時間の上限
	cpuPenalty   = 8.0                    // VRAMにあふれた割合に対する減速の強さ
	maxNextCalls = 10000
	maxEvents    = 5_000_000
)

// Epoch は仮想時間の開始時刻。
var Epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// throughput は同時実行時の合計処理量(単独を1とする)。
// GPUを分け合うので、合計は少し増える程度で、1件あたりは遅くなる。
func throughput(n int) float64 {
	switch {
	case n <= 1:
		return 1
	case n == 2:
		return 1.15
	case n == 3:
		return 1.25
	}
	return 1.3
}

// cpuFactor は単独でもVRAMに入らないモデルをCPU併用で動かすときの速度の倍率。
func cpuFactor(vram int, budget float64) float64 {
	if float64(vram) <= budget {
		return 1
	}
	return 1 / (1 + cpuPenalty*(float64(vram)-budget)/float64(vram))
}

// Options は1回の実行の条件。
type Options struct {
	Policy   sched.PolicyKind
	Seed     uint64
	Physics  Physics // 並びは Scenario.For で同じ条件にしておく
	Explicit bool    // 正しい優先度をリクエストで与える
	// Limits は継続アプリの送信件数。nil なら件数のあるアプリが終わるまで送る。
	// 指定した場合は、全体の終了後でもその件数まで送る(仕事量をそろえる)。
	Limits map[string]int
}

// JobRecord は仕事1件の記録。時刻は開始からの経過。
type JobRecord struct {
	ID, App     string
	Chat, Batch bool
	Arrived     time.Duration
	Started     time.Duration // 最後(成功した回)の開始
	FirstToken  time.Duration
	Finished    time.Duration
	IdleTTFT    time.Duration // 空のPC(モデル読み込み済み)での最初の1文字まで
	Class, Want sched.Class
	// Blocked は、全枠が埋まり、その中にやり直し上限に達した仕事があって待った時間(チャットのみ)。
	Blocked time.Duration
	// MaxStall は返答の途中で、他の入力処理のため次の文字が出なかった最大の時間(チャットのみ)。
	MaxStall time.Duration
}

// RunResult は1回の実行の結果。
type RunResult struct {
	Jobs       []JobRecord
	Loads      int
	Preempts   int
	UsefulWork float64 // 単独実行に換算した計算秒
	WastedWork float64
	Elapsed    time.Duration
}

type jobStatus int

const (
	stWaiting   jobStatus = iota
	stRunning             // 枠を持つ(読み込み待ちを含む)
	stReleasing           // 割り込みの後始末中。枠は使用中
	stDone
)

type job struct {
	rec      JobRecord
	app      int
	it       item
	status   jobStatus
	restarts int
	sent     bool

	// 実行中の状態。残りは単独実行に換算した秒。
	inPrefill    bool
	prefillLeft  float64 // 最初の1文字を出すまで
	genLeft      float64
	prefillTotal float64
	genTotal     float64
	done         float64 // この回で済んだ計算
	eval, cached int     // この回に処理する入力と、前の回から残った入力(トークン)
	stall        float64 // 続けて止まっている秒
	runFrom      time.Duration
	genFrom      time.Duration
}

type evKind int

const (
	evArrive evKind = iota
	evReleased
	evLoaded
	evWake
	evTick
)

type event struct {
	at    time.Duration
	seq   int
	kind  evKind
	app   int
	job   *job
	model string
	gen   int // 古くなった読み込み・起床の予定を捨てるための番号
	took  time.Duration
}

type eventHeap []event

func (h eventHeap) Len() int { return len(h) }
func (h eventHeap) Less(i, j int) bool {
	if h[i].at != h[j].at {
		return h[i].at < h[j].at
	}
	return h[i].seq < h[j].seq
}
func (h eventHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *eventHeap) Push(x any)   { *h = append(*h, x.(event)) }
func (h *eventHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	return e
}

type appState struct {
	sent, done int
	next       item
}

type resident struct {
	loading bool
	gen     int
}

type engine struct {
	sc     Scenario
	opt    Options
	s      sched.Scheduler
	cfg    sched.Config
	budget float64
	phys   Physics

	now    time.Duration
	events eventHeap
	seq    int

	apps    []appState
	rands   []func(first bool) item
	specs   map[string]sched.ModelSpec
	truths  map[string]truth
	models  map[string]*resident
	jobs    map[string]*job
	order   []*job
	holders []*job // 枠を持つ仕事(開始順)
	chatQ   []*job // 待機中のチャット

	arrivals   int // 予定中の到着
	waiting    int
	finiteLeft int
	loadGen    int
	wakeGen    int
	ticking    bool
	idleSince  time.Duration

	res RunResult
}

// Run は並びを1回流す。
func Run(sc Scenario, newSched Factory, opt Options) (*RunResult, error) {
	e, err := newEngine(sc, newSched, opt)
	if err != nil {
		return nil, err
	}
	if err := e.run(); err != nil {
		return nil, fmt.Errorf("%s/%s/seed %d (%v 時点): %w", sc.Name, opt.Policy, opt.Seed, e.now.Round(time.Millisecond), err)
	}
	for _, j := range e.order {
		e.res.Jobs = append(e.res.Jobs, j.rec)
	}
	e.res.Elapsed = e.now
	return &e.res, nil
}

// Config は並びに対して sched に渡す設定を返す。
func Config(sc Scenario, p sched.PolicyKind) sched.Config {
	cfg := sched.DefaultConfig()
	cfg.Policy = p
	cfg.Models = slices.Clone(sc.Models)
	cfg.VRAMMB = sc.VRAMMB
	cfg.MaxParallel = sc.MaxParallel
	return cfg
}

func newEngine(sc Scenario, newSched Factory, opt Options) (*engine, error) {
	phys, err := opt.Physics.Normalize()
	if err != nil {
		return nil, err
	}
	cfg := Config(sc, opt.Policy)
	e := &engine{
		sc: sc, opt: opt, cfg: cfg, phys: phys,
		budget: float64(cfg.VRAMMB) * (1 - cfg.VRAMReserve),
		specs:  map[string]sched.ModelSpec{},
		truths: map[string]truth{},
		models: map[string]*resident{},
		jobs:   map[string]*job{},
	}
	for _, m := range sc.Models {
		e.specs[m.Name] = m
		e.truths[m.Name] = phys.truth(opt.Seed, m)
	}
	s, err := newSched(Config(sc, opt.Policy))
	if err != nil {
		return nil, err
	}
	e.s = s
	for i := range sc.Apps {
		a := &sc.Apps[i]
		g := newRand(opt.Seed, "app:"+a.Name)
		e.rands = append(e.rands, func(first bool) item { return a.draw(g, first) })
		e.apps = append(e.apps, appState{})
		if a.Count > 0 {
			e.finiteLeft++
		}
	}
	if e.finiteLeft == 0 {
		return nil, errors.New("件数のあるアプリがない並びは終わりません")
	}
	for i := range sc.Apps {
		for range max(1, sc.Apps[i].Concurrency) {
			e.scheduleArrival(i, sc.Apps[i].Start != Range{})
		}
	}
	return e, nil
}

func (e *engine) push(ev event) {
	e.seq++
	ev.seq = e.seq
	heap.Push(&e.events, ev)
}

func (e *engine) at() time.Time { return Epoch.Add(e.now) }

// scheduleArrival はアプリの次の1件を予定する。
func (e *engine) scheduleArrival(app int, first bool) {
	a, st := &e.sc.Apps[app], &e.apps[app]
	if a.Count > 0 && st.sent >= a.Count {
		return
	}
	if a.Count == 0 && e.opt.Limits != nil && st.sent >= e.opt.Limits[a.Name] {
		return
	}
	it := e.rands[app](first)
	st.sent++
	e.arrivals++
	j := &job{app: app, it: it}
	j.rec = JobRecord{ID: fmt.Sprintf("%s-%04d", a.Name, st.sent), App: a.Name,
		Chat: a.Chat, Batch: a.Batch, Want: a.Class}
	e.push(event{at: e.now + it.gap, kind: evArrive, app: app, job: j})
}

func (e *engine) finished() bool {
	return e.arrivals == 0 && e.waiting == 0 && len(e.holders) == 0
}

func (e *engine) active(j *job) bool {
	if j.status != stRunning {
		return false
	}
	m := e.models[e.sc.Apps[j.app].Model]
	return m != nil && !m.loading
}

func (e *engine) activeJobs() []*job {
	var out []*job
	for _, j := range e.holders {
		if e.active(j) {
			out = append(out, j)
		}
	}
	return out
}

func (e *engine) run() error {
	for n := 0; !e.finished(); n++ {
		if n > maxEvents {
			return fmt.Errorf("%w: イベントが多すぎます(進んでいません)", ErrViolation)
		}
		act := e.activeJobs()
		rates, blockUnit := e.rates(act)
		next := time.Duration(math.MaxInt64)
		var ending *job
		for i, j := range act {
			left := j.genLeft
			if j.inPrefill {
				left = j.prefillLeft
			}
			t := e.now + time.Duration(math.Ceil(left/rates[i]*1e9))
			if t < next {
				next, ending = t, j
			}
		}
		if len(e.events) > 0 && e.events[0].at < next {
			next, ending = e.events[0].at, nil
		}
		if next == math.MaxInt64 {
			return fmt.Errorf("%w: 待ちが%d件あるのに何も起きません", ErrViolation, e.waiting)
		}
		e.advance(next, act, rates, blockUnit)
		if len(e.holders) > 0 || e.waiting == 0 {
			e.idleSince = e.now
		} else if e.now-e.idleSince > stallLimit {
			return fmt.Errorf("%w: 待ちが%d件あるのに%v何も実行されません", ErrViolation, e.waiting, stallLimit)
		}

		var err error
		if ending != nil {
			err = e.phaseEnd(ending)
		} else {
			err = e.handle(heap.Pop(&e.events).(event))
		}
		if err != nil {
			return err
		}
		if err := e.dispatch(); err != nil {
			return err
		}
		if !e.ticking && len(e.activeJobs()) > 0 {
			e.ticking = true
			e.push(event{at: e.now + tickEvery, kind: evTick})
		}
	}
	if left := e.s.Snapshot(e.at()).Jobs; len(left) != 0 {
		return fmt.Errorf("%w: すべて終わったのに sched に%d件残っています", ErrViolation, len(left))
	}
	return nil
}

func (e *engine) advance(to time.Duration, act []*job, rates []float64, blockUnit float64) {
	dt := (to - e.now).Seconds()
	for i, j := range act {
		if dt > 0 && e.sc.Apps[j.app].Chat {
			if blockUnit > 0 && !j.inPrefill {
				// 止まっている間も計算1回ごとに1トークン進むので、空白は1回分が上限。
				j.stall += dt
				j.rec.MaxStall = max(j.rec.MaxStall, seconds(min(j.stall, blockUnit)))
			} else {
				j.stall = 0
			}
		}
		w := dt * rates[i]
		if j.inPrefill {
			w = min(w, j.prefillLeft)
			j.prefillLeft -= w
		} else {
			w = min(w, j.genLeft)
			j.genLeft -= w
		}
		j.done += w
	}
	if len(e.chatQ) > 0 && len(e.holders) >= e.cfg.MaxParallel &&
		slices.ContainsFunc(e.holders, func(h *job) bool {
			return !e.sc.Apps[h.app].Chat && e.cfg.PreemptMaxRestarts > 0 && h.restarts >= e.cfg.PreemptMaxRestarts
		}) {
		for _, j := range e.chatQ {
			j.rec.Blocked += to - e.now
		}
	}
	e.now = to
}

func (e *engine) outTokens(j *job) int {
	if j.inPrefill {
		return 0
	}
	if j.genTotal <= 0 {
		return j.it.out
	}
	return 1 + int(float64(j.it.out-1)*(1-j.genLeft/j.genTotal))
}

const eps = 1e-6

func (e *engine) phaseEnd(j *job) error {
	if j.inPrefill {
		if j.prefillLeft > eps {
			return nil
		}
		j.inPrefill, j.prefillLeft = false, 0
		j.genFrom = e.now
		j.rec.FirstToken = e.now
		if e.sc.Apps[j.app].Stream {
			j.sent = true
		}
		if j.genLeft > eps {
			e.s.Progress(e.at(), j.rec.ID, 1, j.sent)
			return nil
		}
	}
	if j.genLeft > eps {
		return nil
	}
	a := &e.sc.Apps[j.app]
	res := sched.Result{
		State: sched.Done, PromptTokens: j.it.prompt, OutputTokens: j.it.out,
		PrefillTime: j.genFrom - j.runFrom, GenerateTime: e.now - j.genFrom,
	}
	// 本番の中継と同じく、キャッシュが効いた回は入力時間を渡さない。
	if j.eval < j.it.prompt {
		res.PrefillTime = 0
	}
	err := e.s.Finish(e.at(), j.rec.ID, res)
	if err != nil {
		return fmt.Errorf("%w: Finish(%s): %v", ErrViolation, j.rec.ID, err)
	}
	j.status = stDone
	j.rec.Finished = e.now
	e.res.UsefulWork += j.done
	e.drop(j)

	st := &e.apps[j.app]
	st.done++
	if a.Count > 0 && st.done == a.Count {
		e.finiteLeft--
		if e.finiteLeft == 0 && e.opt.Limits == nil {
			e.stopContinuous()
		}
	}
	if a.Count > 0 || e.opt.Limits != nil || e.finiteLeft > 0 {
		e.scheduleArrival(j.app, false)
	}
	return nil
}

// stopContinuous は継続アプリの未到着の予定を取り消す。
func (e *engine) stopContinuous() {
	e.events = slices.DeleteFunc(e.events, func(ev event) bool {
		if ev.kind == evArrive && e.sc.Apps[ev.app].Count == 0 {
			e.arrivals--
			return true
		}
		return false
	})
	heap.Init(&e.events)
}

func (e *engine) drop(j *job) {
	e.holders = slices.DeleteFunc(e.holders, func(x *job) bool { return x == j })
}

func (e *engine) handle(ev event) error {
	switch ev.kind {
	case evArrive:
		return e.submit(ev.app, ev.job)
	case evReleased:
		if err := e.s.Released(e.at(), ev.job.rec.ID); err != nil {
			return fmt.Errorf("%w: Released(%s): %v", ErrViolation, ev.job.rec.ID, err)
		}
		e.drop(ev.job)
		ev.job.status = stWaiting
		e.waiting++
		if e.sc.Apps[ev.job.app].Chat {
			e.chatQ = append(e.chatQ, ev.job)
		}
	case evLoaded:
		m := e.models[ev.model]
		if m == nil || m.gen != ev.gen {
			return nil
		}
		m.loading = false
		e.s.ModelLoaded(e.at(), ev.model, ev.took)
		for _, j := range e.holders {
			if j.status == stRunning && e.sc.Apps[j.app].Model == ev.model {
				j.runFrom = e.now
			}
		}
	case evWake:
		// 起床は dispatch で Next を呼ぶだけ。
	case evTick:
		e.ticking = false
		for _, j := range e.activeJobs() {
			if !j.inPrefill {
				e.s.Progress(e.at(), j.rec.ID, e.outTokens(j), j.sent)
			}
		}
	}
	return nil
}

func (e *engine) submit(app int, j *job) error {
	a := &e.sc.Apps[app]
	e.arrivals--
	j.rec.Arrived = e.now
	tr := e.truths[a.Model]
	idle := float64(j.it.prompt)/tr.prefill*j.it.noiseIn + j.it.noiseOut/tr.gen
	j.genTotal = float64(j.it.out-1) / tr.gen * j.it.noiseOut
	j.rec.IdleTTFT = seconds(idle / cpuFactor(e.specs[a.Model].VRAMMB, e.budget))

	r := sched.Request{
		JobID: j.rec.ID, App: a.Name, Model: a.Model, Stream: a.Stream,
		PromptTokens: int(float64(j.it.prompt) * j.it.estNoise), MaxTokens: a.MaxTokens,
	}
	if e.opt.Explicit {
		c := a.Class
		r.Class = &c
	}
	v, err := e.s.Submit(e.at(), r)
	if err != nil {
		return fmt.Errorf("Submit(%s): %w", r.JobID, err)
	}
	j.rec.Class = v.Class
	e.jobs[r.JobID] = j
	e.order = append(e.order, j)
	e.waiting++
	if a.Chat {
		e.chatQ = append(e.chatQ, j)
	}
	return nil
}

func (e *engine) dispatch() error {
	for range maxNextCalls {
		a := e.s.Next(e.at())
		var err error
		switch a.Kind {
		case sched.ActWait:
			e.wakeGen++
			e.events = slices.DeleteFunc(e.events, func(ev event) bool { return ev.kind == evWake })
			heap.Init(&e.events)
			if !a.WakeAt.IsZero() {
				// 過去や現在の指定は、空回りを避けて少し後にする。
				at := max(a.WakeAt.Sub(Epoch), e.now+100*time.Millisecond)
				e.push(event{at: at, kind: evWake})
			}
			return nil
		case sched.ActUnload:
			err = e.unload(a.Unload)
		case sched.ActStart:
			err = e.start(a)
		case sched.ActPreempt:
			err = e.preempt(a)
		default:
			err = fmt.Errorf("%w: 未知の動作 %q", ErrViolation, a.Kind)
		}
		if err != nil {
			return err
		}
	}
	return fmt.Errorf("%w: Next が ActWait を返しません", ErrViolation)
}

func (e *engine) unload(names []string) error {
	for _, u := range names {
		if e.models[u] == nil {
			return fmt.Errorf("%w: 読み込まれていない %q の解放", ErrViolation, u)
		}
		if slices.ContainsFunc(e.holders, func(h *job) bool { return e.sc.Apps[h.app].Model == u }) {
			return fmt.Errorf("%w: 使用中の %q の解放", ErrViolation, u)
		}
		delete(e.models, u)
		// モデルを降ろすと入力キャッシュは失われる。
		for _, j := range e.order {
			if e.sc.Apps[j.app].Model == u {
				j.cached = 0
			}
		}
		e.s.ModelUnloaded(e.at(), u)
	}
	return nil
}

func (e *engine) start(a sched.Action) error {
	j := e.jobs[a.JobID]
	if j == nil {
		return fmt.Errorf("%w: 未知の仕事 %q の開始", ErrViolation, a.JobID)
	}
	if j.status != stWaiting {
		return fmt.Errorf("%w: %s は待機中でないのに開始(二重開始)", ErrViolation, a.JobID)
	}
	name := e.sc.Apps[j.app].Model
	if a.Model != name {
		return fmt.Errorf("%w: %s のモデルは %s なのに %q を指定", ErrViolation, a.JobID, name, a.Model)
	}
	if err := e.unload(a.Unload); err != nil {
		return err
	}
	delay := time.Duration(len(a.Unload)) * unloadTime
	if e.models[name] == nil {
		if !a.Load {
			return fmt.Errorf("%w: %q は未読み込みなのに Load=false", ErrViolation, name)
		}
		e.loadGen++
		e.models[name] = &resident{loading: true, gen: e.loadGen}
		took := e.truths[name].load
		if e.phys.measured() && e.res.Loads == 0 && !unmeasured(name) {
			took = firstLoad
		}
		e.push(event{at: e.now + delay + took, kind: evLoaded, model: name, gen: e.loadGen, took: took})
		e.res.Loads++
	}

	total := 0
	for m := range e.models {
		total += e.specs[m].VRAMMB
	}
	if float64(total) > e.budget+0.5 && len(e.models) > 1 {
		return fmt.Errorf("%w: VRAM超過 %dMB > %.0fMB", ErrViolation, total, e.budget)
	}
	same := 1
	for _, h := range e.holders {
		if e.sc.Apps[h.app].Model == name {
			same++
		}
	}
	if len(e.holders)+1 > e.cfg.MaxParallel || same > e.specs[name].Slots {
		return fmt.Errorf("%w: 枠超過 (全体 %d/%d, %s %d/%d)", ErrViolation,
			len(e.holders)+1, e.cfg.MaxParallel, name, same, e.specs[name].Slots)
	}

	j.status = stRunning
	j.sent = false
	j.inPrefill = true
	j.eval = j.it.prompt
	if j.cached > 0 {
		j.eval = max(min(recomputeTokens, j.it.prompt), j.it.prompt-j.cached)
	}
	tr := e.truths[name]
	j.prefillTotal = float64(j.eval)/tr.prefill*j.it.noiseIn + j.it.noiseOut/tr.gen
	j.prefillLeft, j.genLeft, j.done, j.stall = j.prefillTotal, j.genTotal, 0, 0
	j.runFrom = e.now
	j.rec.Started = e.now
	e.holders = append(e.holders, j)
	e.chatQ = slices.DeleteFunc(e.chatQ, func(x *job) bool { return x == j })
	e.waiting--
	return nil
}

func (e *engine) preempt(a sched.Action) error {
	j := e.jobs[a.JobID]
	if j == nil || j.status != stRunning {
		return fmt.Errorf("%w: 実行中でない %q への割り込み", ErrViolation, a.JobID)
	}
	if j.sent {
		return fmt.Errorf("%w: 返し始めた %s への割り込み", ErrViolation, a.JobID)
	}
	// 外からの停止条件による中断は、やり直し回数に数えない。
	if !a.Gated {
		if j.restarts >= e.cfg.PreemptMaxRestarts {
			return fmt.Errorf("%w: %s のやり直しが上限を超えます", ErrViolation, a.JobID)
		}
		j.restarts++
	}
	cleanup, reused := e.cancel(j)
	j.status = stReleasing
	e.res.Preempts++
	reused = min(reused, j.done)
	e.res.UsefulWork += reused
	e.res.WastedWork += j.done - reused
	e.push(event{at: e.now + cleanup, kind: evReleased, job: j})
	return nil
}
