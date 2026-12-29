package app

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/hostmon"
	"orcaport/internal/push"
	"orcaport/internal/sched"
)

const (
	tick        = time.Second
	notifyJobs  = 5               // この件数以上の束は、終わったら知らせる
	notifyAfter = 2 * time.Minute // これより長くかかった束も知らせる
	maxSuggest  = 5
)

type watched struct {
	view     sched.BundleView
	first    time.Time
	notified bool
}

// supervisor は停止条件・スリープ防止・通知を受け持つ。
type supervisor struct {
	a       *App
	monitor *hostmon.GameMonitor
	awake   *hostmon.KeepAwake

	mu      sync.Mutex
	game    string
	thermal hostmon.ThermalGate
	temp    *int
	gate    sched.Gate
	suggest []string
	reasons []admin.GateReason

	// 以下は run のゴルーチンだけが触る
	suggester hostmon.Suggester
	bundles   map[string]*watched
	hot       bool
}

func newSupervisor(a *App) *supervisor {
	s := &supervisor{a: a, awake: hostmon.NewKeepAwake(), bundles: map[string]*watched{}}
	s.monitor = hostmon.NewGameMonitor(hostmon.GameConfig{
		List:     a.opts.ListProcesses,
		Interval: a.opts.GameInterval,
		OnGameStart: func(name string) {
			s.mu.Lock()
			s.game = name
			s.mu.Unlock()
			a.log.Printf("ゲームを検出しました: %s", name)
			s.evaluate(time.Now())
		},
		OnGameEnd: func() {
			a.log.Print("ゲームが終了しました")
			s.evaluate(time.Now())
		},
	})
	return s
}

// configure は設定の変更を反映する。
func (s *supervisor) configure(v admin.Settings) {
	grace := time.Duration(v.GameMode.GraceSeconds) * time.Second
	if grace == 0 {
		grace = -1
	}
	s.monitor.SetGrace(grace)
	if v.GameMode.Enabled {
		s.monitor.SetNames(v.GameMode.Apps)
	} else {
		s.monitor.SetNames(nil)
	}
	s.awake.SetEnabled(v.KeepAwake)
	if r := s.a.gw.RPAC(); r != nil { // 圧縮を切ったアプリの要約は残さない
		for _, x := range v.Apps {
			if !x.RPAC {
				r.SetEnabled(x.App, false)
				r.DeleteApp(x.App)
			}
		}
	}
	s.mu.Lock()
	s.thermal.Limit, s.thermal.Resume = 0, 0
	if v.Thermal.Enabled {
		s.thermal.Limit, s.thermal.Resume = v.Thermal.StopC, v.Thermal.ResumeC
	}
	s.mu.Unlock()
}

func windows(list []admin.Window) []hostmon.Window {
	var out []hostmon.Window
	for _, w := range list {
		from, _ := minutes(w.From)
		to, _ := minutes(w.To)
		h := hostmon.Window{Start: from, End: to}
		for _, d := range w.Days {
			h.Days = append(h.Days, time.Weekday(d))
		}
		out = append(out, h)
	}
	return out
}

// evaluate は停止条件を合成して、変わっていれば順番待ちに伝える。
func (s *supervisor) evaluate(now time.Time) {
	v := s.a.settings.get()
	s.mu.Lock()
	var g sched.Gate
	var why []admin.GateReason
	stop := func(code, detail string, vars map[string]string) {
		why = append(why, admin.GateReason{Code: code, Detail: detail, Vars: vars})
	}
	if v.GameMode.Enabled && s.monitor.Active() {
		g.LocalStopped = true
		stop("game", fmt.Sprintf("ゲーム中(%s)のため、このPCでの処理を止めています", s.game), map[string]string{"app": s.game})
	}
	if !s.thermal.Allow(now, s.temp) {
		g.BackgroundStopped = true
		stop("temperature", fmt.Sprintf("GPUが高温のため、%d℃以下になるまで裏方を始めません", v.Thermal.ResumeC),
			map[string]string{"temp": strconv.Itoa(v.Thermal.ResumeC)})
	}
	if v.Schedule.Enabled {
		active, next := hostmon.Schedule{Windows: windows(v.Schedule.Background)}.State(now)
		if !active {
			g.BackgroundStopped = true
			msg := "時間帯の設定により、裏方は待っています"
			vars := map[string]string{}
			if !next.IsZero() {
				msg += "(" + next.Format("1/2 15:04") + " から)"
				vars["next"] = next.Format("1/2 15:04")
			}
			stop("schedule", msg, vars)
		}
	}
	var details []string
	for _, r := range why {
		details = append(details, r.Detail)
	}
	g.Detail = strings.Join(details, "、")
	s.reasons = why
	changed := g != s.gate
	if changed {
		s.gate = g
		s.a.engine.SetGate(g)
	}
	s.mu.Unlock()
	if changed {
		if g.Detail == "" {
			s.a.log.Print("停止条件はなくなりました")
		} else {
			s.a.log.Print(g.Detail)
		}
		s.a.broadcast()
	}
}

// gateReasons は今の停止条件の一覧。
func (s *supervisor) gateReasons() []admin.GateReason {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reasons)
}

func (s *supervisor) hotNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.thermal.Limit > 0 && s.temp != nil && *s.temp >= s.thermal.Limit
}

func (s *supervisor) suggestions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.suggest)
}

func (s *supervisor) run(ctx context.Context) {
	changed, unsubscribe := s.a.engine.Subscribe()
	defer unsubscribe()
	t := time.NewTicker(tick)
	defer t.Stop()
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	var stats <-chan hostmon.Stats
	var leave func()
	defer func() {
		if leave != nil {
			leave()
		}
		s.awake.SetBusy(false)
	}()
	for {
		snap := s.a.engine.Snapshot()
		busy := false
		for _, j := range snap.Jobs {
			busy = busy || j.State == sched.Running
		}
		s.awake.SetBusy(busy)
		// 温度は仕事がある間だけ測る
		s.mu.Lock()
		want := s.thermal.Limit > 0 && len(snap.Jobs) > 0
		s.mu.Unlock()
		switch {
		case want && leave == nil:
			stats, leave = s.a.sampler.Subscribe()
		case !want && leave != nil:
			leave()
			stats, leave = nil, nil
			s.mu.Lock()
			s.temp = nil
			s.mu.Unlock()
		}
		s.watchBundles(time.Now(), snap.Bundles)

		select {
		case <-ctx.Done():
			return
		case <-changed:
			// 続く変化はまとめる
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return
			}
		case st := <-stats:
			s.mu.Lock()
			s.temp = st.MaxTemp()
			s.mu.Unlock()
			s.evaluate(time.Now())
			if hot := s.hotNow(); hot != s.hot {
				if s.hot = hot; hot {
					s.a.notify(push.Hot, "")
				}
			}
		case <-t.C:
			s.evaluate(time.Now())
			if s.a.settings.get().GameMode.Enabled {
				name, full := hostmon.FullscreenApp()
				if found, ok := s.suggester.Observe(time.Now(), name, full); ok {
					s.mu.Lock()
					if len(s.suggest) < maxSuggest && !slices.Contains(s.suggest, found) {
						s.suggest = append(s.suggest, found)
					}
					s.mu.Unlock()
					s.a.broadcast()
				}
			}
		case <-hourly.C:
			s.a.housekeeping()
		}
	}
}

func internalApp(app string) bool {
	return strings.HasSuffix(app, " (要約)") || strings.HasSuffix(app, " (お試し比較)")
}

// watchBundles は束の終わりを知らせる。自動でまとめた小さな束は知らせない。
func (s *supervisor) watchBundles(now time.Time, list []sched.BundleView) {
	report := func(w *watched) {
		b := w.view
		n := b.Done + b.Failed
		if w.notified || n == 0 || internalApp(b.App) {
			return
		}
		if n < notifyJobs && b.Total < 2 && b.LastSeen.Sub(w.first) < notifyAfter {
			return
		}
		w.notified = true
		kind := push.Done
		if b.Failed > 0 {
			kind = push.Failed
		}
		s.a.notify(kind, b.Label)
	}
	seen := map[string]bool{}
	for _, b := range list {
		seen[b.ID] = true
		w := s.bundles[b.ID]
		if w == nil {
			w = &watched{first: now}
			s.bundles[b.ID] = w
		}
		w.view = b
		// 全件数が分かっていれば、そろった時点で知らせる
		if b.Total > 0 && b.Waiting+b.Running == 0 && b.Done+b.Failed >= b.Total {
			report(w)
		}
	}
	for id, w := range s.bundles {
		if !seen[id] {
			report(w)
			delete(s.bundles, id)
		}
	}
}
