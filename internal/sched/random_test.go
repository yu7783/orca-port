package sched

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

type world struct {
	t        *testing.T
	s        *scheduler
	rng      *rand.Rand
	now      time.Time
	ids      []string
	state    map[string]JobState // 呼び出し側から見た状態
	stopping []string
	restarts map[string]int
	sent     map[string]bool
	unloads  int
	gated    int
	filled   int
	forced   time.Time
	forces   int
	reserved int // 予約中に対話未満を開始した回数
	log      strings.Builder
}

func (w *world) fail(format string, a ...any) {
	w.t.Helper()
	w.t.Fatalf(format+"\n%s", append(a, tail(w.log.String()))...)
}

func tail(s string) string {
	if len(s) > 2000 {
		return s[len(s)-2000:]
	}
	return s
}

func (w *world) pick(state JobState) string {
	var l []string
	for _, id := range w.ids {
		if w.state[id] == state {
			l = append(l, id)
		}
	}
	if len(l) == 0 {
		return ""
	}
	return l[w.rng.IntN(len(l))]
}

func (w *world) bundle() string {
	if len(w.s.bundles) == 0 {
		return "none"
	}
	return w.s.bundles[w.rng.IntN(len(w.s.bundles))].id
}

func (w *world) next() Action {
	a := w.s.Next(w.now)
	fmt.Fprintf(&w.log, "next %+v\n", a)
	switch a.Kind {
	case ActStart:
		if w.state[a.JobID] != Waiting || slices.Contains(w.stopping, a.JobID) {
			w.fail("二重実行 %s", a.JobID)
		}
		if w.s.paused || w.s.jobs[a.JobID].bundle.held {
			w.fail("停止・保留中の開始 %s", a.JobID)
		}
		j := w.s.jobs[a.JobID]
		if w.s.gate.LocalStopped && !w.s.remote(j.model) || w.s.gate.BackgroundStopped && j.bundle.class == Background {
			w.fail("停止条件中の開始 %s", a.JobID)
		}
		w.checkChat(a.JobID)
		w.state[a.JobID] = Running
		w.sent[a.JobID] = false
		w.checkLimits(a.Model)
		w.checkReserve(a.JobID)
	case ActPreempt:
		if !a.Gated && w.s.cfg.Policy != PolicyOrca || w.state[a.JobID] != Running {
			w.fail("不正な割り込み %s", a.JobID)
		}
		if w.sent[a.JobID] {
			w.fail("sent後の割り込み %s", a.JobID)
		}
		if w.s.remote(w.s.byName[a.Model]) {
			w.fail("クラウドへの割り込み %s", a.JobID)
		}
		if a.Gated {
			if !w.s.gate.LocalStopped || w.s.jobs[a.JobID].restarts != w.restarts[a.JobID] {
				w.fail("停止条件の割り込み %s", a.JobID)
			}
			w.gated++
		} else {
			w.restarts[a.JobID]++
			if w.restarts[a.JobID] > w.s.cfg.PreemptMaxRestarts {
				w.fail("再開回数 %s", a.JobID)
			}
			w.checkLoss(a.JobID)
		}
		w.state[a.JobID] = Waiting
		w.stopping = append(w.stopping, a.JobID)
	case ActUnload:
		for _, name := range a.Unload {
			m := w.s.byName[name]
			if w.s.usage().busy[m] > 0 || w.s.remote(m) {
				w.fail("使用中かクラウドのモデルを降ろした %s", name)
			}
		}
		w.unloads++
	case ActWait:
		if !a.WakeAt.IsZero() && !a.WakeAt.After(w.now) {
			w.fail("過去のWakeAt")
		}
	}
	return a
}

func (w *world) checkLimits(started string) {
	r := w.s.usage()
	if r.total > w.s.cfg.MaxParallel {
		w.fail("全体の枠超過")
	}
	sum, n := 0.0, 0
	for i, m := range w.s.models {
		if r.busy[i] > m.spec.Slots {
			w.fail("モデルの枠超過")
		}
		if r.busy[i] > 0 && !w.s.remote(i) {
			sum += w.s.vram(i)
			n++
		}
	}
	if r.remote > w.s.cfg.MaxRemote {
		w.fail("クラウドの枠超過")
	}
	if n > 1 && sum > w.s.budget() {
		w.fail("VRAM超過 %v (%s)", sum, started)
	}
}

// checkChat は、返答中に始めた長い入力が上限による開始で、間隔が空いていることを調べる。
func (w *world) checkChat(id string) {
	s := w.s
	j := s.jobs[id]
	if !s.chatRule(j) || !s.longInput(j) {
		return
	}
	chat := false
	for _, o := range s.active {
		chat = chat || o != j && o.state == Running && !s.remote(o.model) && s.classOf(o) >= Interactive
	}
	if !chat {
		return
	}
	if !s.forcedAt.Equal(w.now) || !w.forced.IsZero() && w.now.Sub(w.forced) < s.cfg.ChatDeferMax {
		w.fail("返答中の長い入力の開始 %s", id)
	}
	w.forced = w.now
	w.forces++
}

// checkReserve は、対話未満の開始が予約枠を侵していないかを調べる。
func (w *world) checkReserve(id string) {
	s := w.s
	j := s.jobs[id]
	if s.cfg.Policy != PolicyOrca || s.cfg.MaxParallel < 2 || s.lastHigh.IsZero() ||
		w.now.Sub(s.lastHigh) > s.cfg.ReserveWindow || s.classOf(j) >= Interactive {
		return
	}
	r := s.usage()
	keep := s.cfg.ReserveInteractive
	if s.remote(j.model) {
		return
	}
	// 予約を超えて入れてよいのは、後で止められる短い裏方だけ
	if r.lows > max(1, s.cfg.MaxParallel-keep) || r.low[j.model] > max(1, s.models[j.model].spec.Slots-keep) {
		if j.req.Stream || s.classOf(j) != Background || !j.borrowed || (s.expected(j)-s.prefillTime(j)).Seconds() > 2*lossShare*s.highGap {
			w.fail("予約枠の侵害 %s", id)
		}
		w.filled++
	}
	w.reserved++
}

// checkLoss は、束が割り込みで失った計算の累計の上限を調べる。
func (w *world) checkLoss(id string) {
	b := w.s.jobs[id].bundle
	ran := b.ran
	for _, j := range w.s.active {
		if j.bundle == b && j.state == Running {
			ran += elapsed(w.now, j)
		}
	}
	if b.lost > max(lossFloor, time.Duration(lossShare*float64(ran))) {
		w.fail("損失の上限超過 %v / %v", b.lost, ran)
	}
}

func (w *world) check() {
	for id, st := range w.state {
		j := w.s.jobs[id]
		if (st == Waiting || st == Running) != (j != nil) || (j != nil && j.state != st) {
			w.fail("取りこぼし %s %s", id, st)
		}
	}
	v := w.s.Snapshot(w.now)
	for _, j := range v.Jobs {
		if j.State == Waiting && (j.Reason == nil || j.Reason.Detail == "") {
			w.fail("理由なし %s", j.ID)
		}
	}
	for _, b := range v.Bundles {
		if b.Label == "" || (b.Waiting > 0 && b.Reason == nil) || b.Waiting < 0 || b.Running < 0 {
			w.fail("束の表示 %+v", b)
		}
	}
}

func (w *world) step() {
	r := w.rng
	d := time.Duration(r.IntN(3000)) * time.Millisecond
	if r.IntN(40) == 0 {
		d = time.Duration(r.IntN(2400)) * time.Second
	}
	w.now = w.now.Add(d)
	op := r.IntN(24)
	fmt.Fprintf(&w.log, "op %d at %v\n", op, w.now.Sub(t0))
	switch op {
	case 0, 1, 2, 3:
		id := fmt.Sprint("j", len(w.ids))
		req := Request{JobID: id, App: fmt.Sprint("app", r.IntN(4)), Model: []string{"a", "b", "s", "huge", "cloud", "cloud2"}[r.IntN(6)],
			Stream: r.IntN(2) == 0, PromptTokens: r.IntN(2000), MaxTokens: r.IntN(3) * 500}
		if r.IntN(3) == 0 {
			req.Class = class(Class(r.IntN(4)))
		}
		if r.IntN(5) == 0 {
			req.BundleKey, req.BundleTotal = "k", 20
		}
		if _, err := w.s.Submit(w.now, req); err != nil {
			w.fail("%v", err)
		}
		w.ids = append(w.ids, id)
		w.state[id] = Waiting
	case 4, 5, 6, 7:
		w.next()
	case 8, 9:
		if id := w.pick(Running); id != "" {
			st := []JobState{Done, Done, Failed}[r.IntN(3)]
			res := Result{State: st, OutputTokens: r.IntN(800), GenerateTime: time.Duration(r.IntN(20)) * time.Second}
			if err := w.s.Finish(w.now, id, res); err != nil {
				w.fail("%v", err)
			}
			w.state[id] = st
			if w.s.Finish(w.now, id, res) == nil {
				w.fail("二重Finish")
			}
		}
	case 10:
		if len(w.stopping) > 0 {
			i := r.IntN(len(w.stopping))
			if err := w.s.Released(w.now, w.stopping[i]); err != nil {
				w.fail("%v", err)
			}
			w.stopping = slices.Delete(w.stopping, i, i+1)
		}
	case 11:
		if id := w.pick(Running); id != "" {
			sent := r.IntN(4) == 0
			w.s.Progress(w.now, id, r.IntN(700), sent)
			w.sent[id] = w.sent[id] || sent
		}
	case 12:
		id := w.pick([]JobState{Waiting, Running}[r.IntN(2)])
		if id == "" {
			return
		}
		running, err := w.s.CancelJob(w.now, id)
		if err != nil || running != (w.state[id] == Running) {
			w.fail("取消 %v %v", running, err)
		}
		if !running {
			w.state[id] = Cancelled
		}
	case 13:
		b := w.bundle()
		var want []string
		for _, id := range w.ids {
			if j := w.s.jobs[id]; j != nil && j.bundle.id == b && j.state == Waiting {
				want = append(want, id)
			}
		}
		if r.IntN(3) == 0 {
			if _, err := w.s.CancelBundle(w.now, 0, b); err == nil {
				for _, id := range want {
					w.state[id] = Cancelled
				}
			}
		} else {
			_ = w.s.Hold(w.now, 0, b, r.IntN(2) == 0)
		}
	case 14:
		_ = w.s.SetClass(w.now, 0, w.bundle(), Class(r.IntN(4)))
	case 15:
		m := Move{BundleID: w.bundle()}
		switch r.IntN(4) {
		case 1:
			m.Before = w.bundle()
		case 2:
			m.After = w.bundle()
		case 3:
			m.Top = true
		}
		_ = w.s.MoveBundle(w.now, 0, m)
	case 16:
		w.s.Pause(w.now, r.IntN(4) == 0)
	case 17:
		name := []string{"a", "b", "s"}[r.IntN(3)]
		busy := w.s.usage().busy[w.s.byName[name]] > 0
		if busy {
			w.s.ModelLoaded(w.now, name, time.Duration(r.IntN(9))*time.Second)
		} else {
			w.s.ModelUnloaded(w.now, name)
		}
	case 18:
		before, _ := json.Marshal(w.s.Snapshot(w.now))
		_, _ = w.s.PreviewMove(w.now, Move{BundleID: w.bundle(), Before: w.bundle(), Top: r.IntN(3) == 0})
		after, _ := json.Marshal(w.s.Snapshot(w.now))
		if string(before) != string(after) {
			w.fail("Previewが状態を変えた\n%s\n%s", before, after)
		}
	case 19:
		for w.next().Kind != ActWait {
		}
	case 20:
		w.s.SetGate(w.now, Gate{LocalStopped: r.IntN(4) == 0, BackgroundStopped: r.IntN(4) == 0, Detail: "ゲーム中"})
	case 21:
		_ = w.s.ResetClass(w.now, 0, w.bundle())
	case 22, 23:
		w.next()
	}
}

// settle は到着を止め、すべてが終わることを確かめる。保留と停止は解除する。
func (w *world) settle() {
	w.s.Pause(w.now, false)
	w.s.SetGate(w.now, Gate{})
	for _, b := range w.s.bundles {
		_ = w.s.Hold(w.now, 0, b.id, false)
	}
	for range 10000 {
		for _, id := range w.stopping {
			if err := w.s.Released(w.now, id); err != nil {
				w.fail("%v", err)
			}
		}
		w.stopping = nil
		for w.next().Kind != ActWait {
		}
		if len(w.stopping) > 0 {
			continue
		}
		id := w.pick(Running)
		if id == "" {
			break
		}
		w.now = w.now.Add(time.Second)
		if err := w.s.Finish(w.now, id, Result{State: Done, OutputTokens: 50}); err != nil {
			w.fail("%v", err)
		}
		w.state[id] = Done
		w.check()
	}
	if len(w.s.active) != 0 {
		w.fail("放置された仕事 %d件", len(w.s.active))
	}
}

func runWorld(t *testing.T, p PolicyKind, seed uint64) (string, int, *world) {
	rng := rand.New(rand.NewPCG(seed, 7))
	c := testConfig(p)
	c.MaxParallel = 1 + rng.IntN(3)
	c.MaxRemote = 1 + rng.IntN(3)
	c.Models = append(c.Models, ModelSpec{Name: "cloud", Slots: 2, Remote: true}, ModelSpec{Name: "cloud2", Slots: 4, Remote: true, VRAMMB: 99999})
	w := &world{t: t, s: mk(t, c), rng: rng, now: t0,
		state: map[string]JobState{}, restarts: map[string]int{}, sent: map[string]bool{}}
	for range 300 {
		w.step()
		w.check()
	}
	w.settle()
	w.s.Snapshot(w.now.Add(time.Hour))
	if len(w.s.bundles) != 0 || len(w.s.stopping) != 0 {
		w.fail("束が残っている %d", len(w.s.bundles))
	}
	n := 0
	for _, v := range w.restarts {
		n += v
	}
	return w.log.String(), n, w
}

func TestRandom(t *testing.T) {
	for _, p := range []PolicyKind{PolicyFIFO, PolicyPriority, PolicyOrca} {
		t.Run(string(p), func(t *testing.T) {
			total, reserved, unloads, gated, filled, forces := 0, 0, 0, 0, 0, 0
			for seed := range uint64(200) {
				_, n, w := runWorld(t, p, seed)
				total, reserved = total+n, reserved+w.reserved
				unloads, gated, filled = unloads+w.unloads, gated+w.gated, filled+w.filled
				forces += w.forces
				if t.Failed() {
					t.Fatalf("seed %d", seed)
				}
			}
			t.Logf("割り込み %d回、予約中の対話未満の開始 %d回", total, reserved)
			t.Logf("自動の解放 %d回、停止条件の中断 %d回、予約枠を借りた開始 %d回、返答中の上限開始 %d回", unloads, gated, filled, forces)
			if p == PolicyOrca && forces == 0 {
				t.Fatal("返答中の上限開始が起きていない")
			}
			if unloads == 0 || gated == 0 || p == PolicyOrca && (total == 0 || reserved == 0) {
				t.Fatal("検査対象の場面が起きていない")
			}
		})
	}
}

func TestDeterministic(t *testing.T) {
	for seed := range uint64(30) {
		a, _, _ := runWorld(t, PolicyOrca, seed)
		b, _, _ := runWorld(t, PolicyOrca, seed)
		if a != b {
			t.Fatalf("seed %d で結果が違う", seed)
		}
	}
}
