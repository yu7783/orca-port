package hostmon

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"
)

func TestParseGPUs(t *testing.T) {
	g, err := parseGPUs("0, NVIDIA A, 99, 4800, 6144, 51.40\r\n1, B, [N/A], 1, 2, 70\n")
	if err != nil || len(g) != 2 || g[0].Name != "NVIDIA A" || *g[0].TempC != 51 || g[1].Util != nil {
		t.Fatal(g, err)
	}
	if *(Stats{GPUs: g}).MaxTemp() != 70 {
		t.Fatal("温度")
	}
	if _, err := parseGPUs("NVIDIA-SMI has failed"); err == nil {
		t.Fatal("エラーがない")
	}
}

func TestSamplerOnlyWhileWatched(t *testing.T) {
	var mu sync.Mutex
	reads := 0
	count := func() int { mu.Lock(); defer mu.Unlock(); return reads }
	s := NewSampler(time.Millisecond)
	s.gpus = func(context.Context) ([]GPU, error) {
		mu.Lock()
		reads++
		mu.Unlock()
		return nil, errors.New("なし")
	}
	time.Sleep(10 * time.Millisecond)
	if count() != 0 {
		t.Fatal("見ていないのに読んだ")
	}
	ch, stop := s.Subscribe()
	if st := <-ch; st.GPUs != nil {
		t.Fatal(st)
	}
	stop()
	stop()
	time.Sleep(20 * time.Millisecond)
	n := count()
	time.Sleep(20 * time.Millisecond)
	if count() != n {
		t.Fatal("止まらない")
	}
}

func TestGameMonitor(t *testing.T) {
	var procs []Process
	var listErr error
	var events []string
	lists := 0
	m := NewGameMonitor(GameConfig{
		List:        func() ([]Process, error) { lists++; return procs, listErr },
		OnGameStart: func(n string) { events = append(events, "start "+n) },
		OnGameEnd:   func() { events = append(events, "end") },
	})
	now := time.Unix(0, 0)
	step := func(after time.Duration, names ...string) {
		procs = nil
		for _, n := range names {
			procs = append(procs, Process{Name: n})
		}
		now = now.Add(after)
		m.check(now)
	}
	step(0, "game.exe")
	if lists != 0 {
		t.Fatal("名前がないのに一覧を取った")
	}
	m.SetNames([]string{"game.exe", "b.exe"})
	step(0, "a.exe")
	step(time.Second, "Game.EXE")
	step(time.Second, "game.exe", "b.exe")
	step(time.Second, "b.exe")
	step(time.Second)
	step(29 * time.Second)
	step(time.Second, "game.exe") // 猶予内に戻った
	step(time.Second)
	listErr = errors.New("失敗")
	step(time.Hour)
	listErr = nil
	if !m.Active() || len(events) != 1 {
		t.Fatal(events)
	}
	step(0)
	if m.Active() || !slices.Equal(events, []string{"start Game.EXE", "end"}) {
		t.Fatal(events)
	}
}

func TestSuggester(t *testing.T) {
	var s Suggester
	now := time.Unix(0, 0)
	at := func(sec int, name string, full bool) bool {
		_, ok := s.Observe(now.Add(time.Duration(sec)*time.Second), name, full)
		return ok
	}
	if at(0, "g.exe", true) || at(100, "g.exe", false) || at(110, "g.exe", true) || at(200, "g.exe", true) {
		t.Fatal("早い")
	}
	if !at(230, "G.exe", true) || at(500, "g.exe", true) {
		t.Fatal("一度だけ")
	}
	if at(600, "chrome.exe", true) || at(900, "chrome.exe", true) {
		t.Fatal("ブラウザー")
	}
}

func TestSchedule(t *testing.T) {
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	at := func(loc *time.Location, s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	night := Schedule{[]Window{{Start: 23 * 60, End: 7 * 60}}, tokyo}
	weekend := Schedule{[]Window{{Start: 22 * 60, End: 2 * 60, Days: []time.Weekday{time.Friday}}}, tokyo}
	gap := Schedule{[]Window{{Start: 2*60 + 30, End: 4 * 60}}, ny}
	fold := Schedule{[]Window{{Start: 0, End: 90}}, ny}
	utc := func(s string) time.Time { return at(time.UTC, s) }
	for _, c := range []struct {
		s      Schedule
		now    time.Time
		active bool
		next   time.Time
	}{
		{night, at(tokyo, "2026-01-01 22:59"), false, at(tokyo, "2026-01-01 23:00")},
		{night, at(tokyo, "2026-01-01 23:00"), true, at(tokyo, "2026-01-02 07:00")},
		{night, at(tokyo, "2026-01-02 06:59"), true, at(tokyo, "2026-01-02 07:00")},
		{night, at(tokyo, "2026-01-02 07:00"), false, at(tokyo, "2026-01-02 23:00")},
		// 2026-01-02 は金曜
		{weekend, at(tokyo, "2026-01-03 01:00"), true, at(tokyo, "2026-01-03 02:00")},
		{weekend, at(tokyo, "2026-01-03 02:00"), false, at(tokyo, "2026-01-09 22:00")},
		// 夏時間の開始(2:00→3:00)と終了(2:00→1:00)
		{gap, utc("2026-03-08 06:00"), false, utc("2026-03-08 07:00")},
		{gap, utc("2026-03-08 07:00"), true, utc("2026-03-08 08:00")},
		{fold, utc("2026-11-01 04:30"), true, utc("2026-11-01 05:30")},
		{fold, utc("2026-11-01 06:00"), false, utc("2026-11-02 05:00")},
		{Schedule{[]Window{{Start: 0, End: 0}}, tokyo}, at(tokyo, "2026-01-01 12:00"), true, time.Time{}},
		{Schedule{}, at(tokyo, "2026-01-01 12:00"), false, time.Time{}},
	} {
		active, next := c.s.State(c.now)
		if active != c.active || !next.Equal(c.next) {
			t.Errorf("%v: %v %v (期待 %v %v)", c.now, active, next, c.active, c.next)
		}
	}
}

func TestKeepAwake(t *testing.T) {
	var got []bool
	k := newKeepAwake(func(v bool) { got = append(got, v) })
	k.SetBusy(true)
	k.SetEnabled(true)
	k.SetBusy(true)
	k.SetBusy(false)
	k.SetBusy(true)
	k.Close()
	k.SetBusy(false)
	k.Close()
	if !slices.Equal(got, []bool{true, false, true, false}) {
		t.Fatal(got)
	}
}

func TestThermalGate(t *testing.T) {
	g := ThermalGate{Limit: 80, Resume: 70}
	now := time.Unix(0, 0)
	p := func(v int) *int { return &v }
	for i, c := range []struct {
		temp *int
		want bool
	}{{nil, true}, {p(79), true}, {p(80), false}, {p(75), false}, {nil, false}, {p(70), true}, {p(75), true}, {p(90), false}} {
		if g.Allow(now, c.temp) != c.want {
			t.Fatal(i)
		}
	}
	if !g.Allow(now.Add(thermalStale), nil) {
		t.Fatal("取れないまま止まり続ける")
	}
}

func TestReal(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows のみ")
	}
	p, err := ListProcesses()
	if err != nil || len(p) < 2 {
		t.Fatal(len(p), err)
	}
	if _, total, ok := readMemory(); !ok || total < 100 {
		t.Fatal("メモリ")
	}
	if c, ok := readCPU(); !ok || c.total == 0 {
		t.Fatal("CPU")
	}
	FullscreenApp() // 結果は環境しだい
}
