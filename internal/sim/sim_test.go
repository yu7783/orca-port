package sim

import (
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"orcaport/internal/sched"
)

// simple は動作確認用の到着順の実装。
type simple struct {
	sched.Scheduler // 使わない操作は未実装
	cfg             sched.Config
	queue           []sched.Request
	jobs            map[string]sched.Request
	running         map[string]bool
	loaded          []string
}

func newSimple(cfg sched.Config) (sched.Scheduler, error) {
	return &simple{cfg: cfg, jobs: map[string]sched.Request{}, running: map[string]bool{}}, nil
}

func (s *simple) Submit(now time.Time, r sched.Request) (sched.JobView, error) {
	s.queue = append(s.queue, r)
	s.jobs[r.JobID] = r
	return sched.JobView{ID: r.JobID, Class: sched.Normal}, nil
}

func (s *simple) Next(time.Time) sched.Action {
	wait := sched.Action{Kind: sched.ActWait}
	if len(s.running) >= s.cfg.MaxParallel || len(s.queue) == 0 {
		return wait
	}
	r := s.queue[0]
	s.queue = s.queue[1:]
	a := sched.Action{Kind: sched.ActStart, JobID: r.JobID, Model: r.Model}
	if !slices.Contains(s.loaded, r.Model) {
		a.Load, a.Unload = true, s.loaded
		s.loaded = []string{r.Model}
	}
	s.running[r.JobID] = true
	return a
}

func (s *simple) Progress(time.Time, string, int, bool)        {}
func (s *simple) ModelLoaded(time.Time, string, time.Duration) {}
func (s *simple) ModelUnloaded(time.Time, string)              {}
func (s *simple) Finish(_ time.Time, id string, _ sched.Result) error {
	delete(s.running, id)
	return nil
}
func (s *simple) Released(time.Time, string) error { return nil }
func (s *simple) Snapshot(time.Time) sched.Snapshot {
	return sched.Snapshot{}
}

func oneApp(count int) Scenario {
	return Scenario{Name: "t", VRAMMB: 6144, MaxParallel: 1, Models: small6GB(), Apps: []App{{
		Name: "a", Model: "chat-7b", Chat: true, Batch: true, Stream: true, Count: count, Concurrency: 1,
		Gap: Range{1, 1}, Prompt: Range{700, 700}, Out: Range{101, 101},
	}}}
}

func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func TestHandCalculatedTimes(t *testing.T) {
	sc := oneApp(2)
	e, err := newEngine(sc, newSimple, Options{Seed: 1, Physics: Physics{Profile: Assumed}})
	if err != nil {
		t.Fatal(err)
	}
	// 実際の速度を固定し、ぶれをなくして手計算と比べる。
	e.truths["chat-7b"] = truth{prefill: 350, gen: 25, load: 8 * time.Second}
	e.rands[0] = func(bool) item {
		return item{gap: time.Second, prompt: 700, out: 101, noiseIn: 1, noiseOut: 1, estNoise: 1}
	}
	e.events, e.arrivals, e.apps[0].sent = nil, 0, 0
	e.scheduleArrival(0, false)
	if err := e.run(); err != nil {
		t.Fatal(err)
	}
	a, b := e.order[0].rec, e.order[1].rec
	// 到着1秒、読み込み8秒、入力2秒+最初の1文字0.04秒、残り100文字で4秒。
	near(t, "first", a.FirstToken.Seconds(), 11.04)
	near(t, "finish", a.Finished.Seconds(), 15.04)
	near(t, "second arrive", b.Arrived.Seconds(), 16.04)
	near(t, "second first", b.FirstToken.Seconds(), 18.08) // モデルは読み込み済み
	near(t, "idle", a.IdleTTFT.Seconds(), 2.04)
}

func TestSharingAndCPU(t *testing.T) {
	near(t, "2並列", throughput(2)/2, 0.575)
	near(t, "収まる", cpuFactor(5000, 5529.6), 1)
	near(t, "あふれ", cpuFactor(8000, 6000), 1/(1+8*0.25))
}

func TestIdleBaseline(t *testing.T) {
	r, err := Run(oneApp(20), newSimple, Options{Seed: 3})
	if err != nil {
		t.Fatal(err)
	}
	// 1件目だけは読み込みを含む。以後は空のPCの基準値と一致する。
	for _, j := range r.Jobs[1:] {
		near(t, j.ID, (j.FirstToken - j.Arrived).Seconds(), j.IdleTTFT.Seconds())
	}
}

func TestReproducible(t *testing.T) {
	for _, sc := range Scenarios() {
		if sc.MaxParallel > 1 {
			continue
		}
		a, err := Run(sc, newSimple, Options{Seed: 7})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := Run(sc, newSimple, Options{Seed: 7})
		c, _ := Run(sc, newSimple, Options{Seed: 8})
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s: 同じ種で結果が違う", sc.Name)
		}
		if reflect.DeepEqual(a, c) {
			t.Errorf("%s: 種を変えても同じ", sc.Name)
		}
	}
}

// 12GBの並びは到着順の実装でも、入れ替えながら最後まで流れる。
func TestModelSwapRuns(t *testing.T) {
	r, err := Run(Scenarios()[3], newSimple, Options{Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r.Loads < 4 {
		t.Errorf("loads = %d", r.Loads)
	}
}

// bad は simple の返答を書き換えて違反を作る。
type bad struct {
	*simple
	mod  func(*bad, sched.Action) sched.Action
	last sched.Action
}

func (b *bad) Next(now time.Time) sched.Action { return b.mod(b, b.simple.Next(now)) }

func TestViolations(t *testing.T) {
	two := oneApp(3)
	two.Apps[0].Concurrency = 2
	two.Apps[0].Gap = Range{0.1, 0.1}
	big := oneApp(3)
	big.Models = []sched.ModelSpec{
		model("chat-7b", 5000, time.Second, 350, 25),
		model("other", 4000, time.Second, 350, 25),
	}
	big.Apps = append(big.Apps, big.Apps[0])
	big.Apps[1].Name, big.Apps[1].Model = "b", "other"

	cases := []struct {
		name string
		sc   Scenario
		mod  func(*bad, sched.Action) sched.Action
	}{
		{"未知の仕事", oneApp(2), func(_ *bad, a sched.Action) sched.Action {
			if a.Kind == sched.ActStart {
				a.JobID = "x"
			}
			return a
		}},
		{"二重開始", oneApp(2), func(b *bad, a sched.Action) sched.Action {
			if a.Kind == sched.ActStart {
				b.last = a
				return a
			}
			if len(b.running) > 0 {
				return b.last
			}
			return a
		}},
		{"枠超過", two, func(b *bad, a sched.Action) sched.Action {
			if a.Kind == sched.ActWait && len(b.queue) > 0 {
				r := b.queue[0]
				b.queue = b.queue[1:]
				return sched.Action{Kind: sched.ActStart, JobID: r.JobID, Model: r.Model}
			}
			return a
		}},
		{"VRAM超過", big, func(_ *bad, a sched.Action) sched.Action {
			a.Unload = nil
			return a
		}},
		{"取りこぼし", oneApp(2), func(_ *bad, a sched.Action) sched.Action {
			return sched.Action{Kind: sched.ActWait}
		}},
		{"進まない", oneApp(2), func(b *bad, a sched.Action) sched.Action {
			return sched.Action{Kind: sched.ActWait, WakeAt: Epoch.Add(1000000 * time.Hour)}
		}},
		{"起こし続けて進まない", oneApp(2), func(b *bad, a sched.Action) sched.Action {
			return sched.Action{Kind: sched.ActWait, WakeAt: Epoch}
		}},
	}
	for _, c := range cases {
		_, err := Run(c.sc, func(cfg sched.Config) (sched.Scheduler, error) {
			s, _ := newSimple(cfg)
			return &bad{simple: s.(*simple), mod: c.mod}, nil
		}, Options{Seed: 1})
		if !errors.Is(err, ErrViolation) {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
}

func TestEvaluateAndGate(t *testing.T) {
	var all, fixed []Summary
	for _, sc := range Scenarios()[:2] {
		s, f, err := Evaluate(sc, newSimple, EvalOptions{Policies: Policies, Parallels: []int{1}, Seeds: 3, FixedChats: true})
		if err != nil {
			t.Fatal(err)
		}
		all, fixed = append(all, s...), append(fixed, f...)
	}
	// 3規則とも同じ実装なので、差は出ず不合格になる。
	for _, n := range []int{1, 0} {
		rows, pass, ok := Gate(all, n)
		if !ok || pass || len(rows) != 2 || rows[0].FIFOP95 != rows[0].OrcaP95 || rows[0].BatchDelta != 0 {
			t.Errorf("rows=%+v pass=%v ok=%v", rows, pass, ok)
		}
	}
	if fixed[0].PooledCount == 0 || fixed[0].PooledCount != fixed[2].PooledCount {
		t.Errorf("件数がそろっていない: %d %d", fixed[0].PooledCount, fixed[2].PooledCount)
	}
	near(t, "p95", Percentile([]float64{5, 1, 4, 2, 3}, 0.95), 5)
}

// 以下は docs/実機特性.md の表の主な行を模型だけで再現する。期待値は
// 「シミュレーターに入れる値」から手計算したもので、実測との差はログに出す。

// scripted は指定の時刻に victim を一度だけ止める。
type scripted struct {
	*simple
	victim string
	when   time.Duration
	done   bool
}

func (s *scripted) Next(now time.Time) sched.Action {
	if s.victim != "" && !s.done && now.Sub(Epoch) >= s.when && s.running[s.victim] {
		s.done = true
		return sched.Action{Kind: sched.ActPreempt, JobID: s.victim}
	}
	return s.simple.Next(now)
}

func (s *scripted) Released(_ time.Time, id string) error {
	delete(s.running, id)
	s.queue = append(s.queue, s.jobs[id])
	return nil
}

// pair は a(時刻0)と b(時刻 bAt)を流した記録を返す。最初の読み込みは済んだものとする。
func pair(t *testing.T, batch, slots int, aIn, aOut, bIn, bOut int, bAt time.Duration, preemptA bool) (a, b JobRecord, res RunResult) {
	t.Helper()
	app := func(name string) App {
		return App{Name: name, Model: "chat-7b", Chat: name == "a", Batch: true, Count: 1,
			Gap: Range{1, 1}, Prompt: Range{1, 1}, Out: Range{1, 1}}
	}
	sc := Scenario{Name: "pair", VRAMMB: 6144, MaxParallel: 1, Models: small6GB(), Apps: []App{app("a"), app("b")}}
	ph := Physics{Batch: batch}
	var s *scripted
	e, err := newEngine(sc.For(ph, slots), func(cfg sched.Config) (sched.Scheduler, error) {
		base, _ := newSimple(cfg)
		s = &scripted{simple: base.(*simple), when: bAt}
		return s, nil
	}, Options{Seed: 1, Physics: ph})
	if err != nil {
		t.Fatal(err)
	}
	if preemptA {
		s.victim = "a-0001"
	}
	e.res.Loads = 1
	fixed := func(in, out int, gap time.Duration) func(bool) item {
		return func(bool) item {
			return item{gap: gap, prompt: in, out: out, noiseIn: 1, noiseOut: 1, estNoise: 1, cleanup: 350 * time.Millisecond}
		}
	}
	e.rands[0], e.rands[1] = fixed(aIn, aOut, 0), fixed(bIn, bOut, bAt)
	e.events, e.arrivals = nil, 0
	for i := range e.apps {
		e.apps[i].sent = 0
		e.scheduleArrival(i, false)
	}
	if err := e.run(); err != nil {
		t.Fatal(err)
	}
	for _, j := range e.order {
		if j.rec.App == "a" {
			a = j.rec
		} else {
			b = j.rec
		}
	}
	return a, b, e.res
}

func TestMeasuredStall(t *testing.T) {
	// batch、Bの入力、模型の期待値、文書の実測(静か)。
	for _, c := range []struct {
		batch, in int
		want, doc float64
	}{
		{512, 200, 200.0/150 + 1.0/28, 1.44}, {512, 1500, 512.0 / 150, 2.72}, {512, 4000, 512.0 / 150, 3.12},
		{128, 200, 128.0 / 150, 0.97}, {128, 1500, 128.0 / 150, 0.82}, {128, 4000, 128.0 / 150, 0.98},
	} {
		a, b, _ := pair(t, c.batch, 2, 200, 2000, c.in, 30, 20*time.Second, false)
		got := a.MaxStall.Seconds()
		ttft := (b.FirstToken - b.Arrived).Seconds()
		near(t, "stall", got, c.want)
		if math.Abs(ttft-(float64(c.in)/150+1.0/28)) > 1e-6 {
			t.Errorf("入力側は全速のはず: %v", ttft)
		}
		t.Logf("batch %d 入力%d: 停止 %.2f秒 (実測%.2f、差%+.0f%%)、Bの1文字目 %.1f秒", c.batch, c.in, got, c.doc, 100*(got/c.doc-1), ttft)
	}
}

func TestMeasuredTwoGenerations(t *testing.T) {
	a, _, _ := pair(t, 512, 2, 150, 2001, 150, 2001, 0, false)
	// 同じ長さを同時に生成するので、合計は 4000 トークン / 生成時間。
	total := 4000 / (a.Finished - a.FirstToken).Seconds()
	if math.Abs(total-28*1.55) > 0.05 {
		t.Errorf("合計 %v", total)
	}
	t.Logf("2件の合計 %.1f t/s、単独比 %.2f (実測 50.4、単独31.8の1.58倍)", total, total/28)
}

func TestMeasuredRestart(t *testing.T) {
	ttft := func(j JobRecord) float64 { return (j.FirstToken - j.Started).Seconds() }
	// 生成中に切る: 0.1秒で枠が空き、入力は5トークンだけ再計算する。
	a, b, res := pair(t, 512, 1, 1500, 300, 30, 1, 16*time.Second, true)
	near(t, "cleanup", (b.Started - b.Arrived).Seconds(), 0.1)
	near(t, "やり直し", ttft(a), 5.0/150+1.0/28)
	if res.Preempts != 1 || res.WastedWork <= 0 {
		t.Errorf("%+v", res)
	}
	t.Logf("生成中: 後始末 %.2f秒 (実測0.09)、やり直しの1文字目 %.2f秒 (実測0.10〜0.33)", (b.Started - b.Arrived).Seconds(), ttft(a))
	// 入力の途中(読み込み3.2秒+6秒=900トークン)で切る: 計算中の1回が終わるまで待ち、512だけ残る。
	a, b, _ = pair(t, 512, 1, 1500, 300, 30, 1, 9200*time.Millisecond, true)
	near(t, "cleanup(入力中)", (b.Started - b.Arrived).Seconds(), (1024-900)/150.0)
	near(t, "やり直し(入力中)", ttft(a), 988.0/150+1.0/28)
	t.Logf("入力中: 後始末 %.2f秒 (実測2.7、最大3.4)、やり直しの1文字目 %.1f秒 (実測10.6)", (b.Started - b.Arrived).Seconds(), ttft(a))
}

func TestSlotsCostVRAM(t *testing.T) {
	sc := Scenarios()[0].With(2)
	if m := sc.Models[0]; m.Slots != 2 || m.VRAMMB != 5500 || sc.MaxParallel != 2 {
		t.Errorf("%+v", m)
	}
	if m := Scenarios()[0].For(Physics{}, 2).Models[0]; m.VRAMMB != 5120 || m.PrefillTPS != 150 || m.GenerateTPS != 28 {
		t.Errorf("%+v", m)
	}
	if Scenarios()[0].Models[0].VRAMMB != 5000 {
		t.Error("元の並びが変わった")
	}
}

// 本物の規則が、全並び・両方の枠数・全部の模型で契約を守り、結果が再現すること。
func TestRealSchedulerContract(t *testing.T) {
	for _, ph := range []Physics{{}, {Load: "busy", Batch: 128}, {Profile: Assumed}} {
		for _, sc := range Scenarios() {
			for _, n := range []int{1, 2} {
				for _, p := range Policies {
					for seed := range uint64(3) {
						opt := Options{Policy: p, Seed: seed + 1, Physics: ph}
						a, err := Run(sc.For(ph, n), sched.New, opt)
						if err != nil {
							t.Errorf("%+v 枠%d: %v", ph, n, err)
							continue
						}
						if seed == 0 {
							if b, _ := Run(sc.For(ph, n), sched.New, opt); !reflect.DeepEqual(a, b) {
								t.Errorf("%+v %s/%s 枠%d: 再現しない", ph, sc.Name, p, n)
							}
						}
					}
				}
			}
		}
	}
}
