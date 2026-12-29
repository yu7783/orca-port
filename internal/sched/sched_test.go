package sched

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func at(sec float64) time.Time { return t0.Add(seconds(sec)) }

func testConfig(p PolicyKind) Config {
	return Config{
		Policy: p, VRAMMB: 12000, MaxParallel: 1,
		Models: []ModelSpec{
			{Name: "a", VRAMMB: 7000, Slots: 2, LoadTime: 5 * time.Second, PrefillTPS: 500, GenerateTPS: 10, DefaultOutTk: 600},
			{Name: "b", VRAMMB: 8000, Slots: 1},
			{Name: "s", VRAMMB: 2000, Slots: 2},
			{Name: "huge", VRAMMB: 20000, Slots: 1},
		},
	}
}

func mk(t *testing.T, c Config) *scheduler {
	t.Helper()
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return s.(*scheduler)
}

func class(c Class) *Class { return &c }

func sub(t *testing.T, s *scheduler, sec float64, id, app, model string, c *Class) JobView {
	t.Helper()
	v, err := s.Submit(at(sec), Request{JobID: id, App: app, Model: model, Class: c})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func expectStart(t *testing.T, s *scheduler, sec float64, id string) Action {
	t.Helper()
	a := s.Next(at(sec))
	if a.Kind != ActStart || a.JobID != id {
		t.Fatalf("start %s を期待: %+v", id, a)
	}
	return a
}

func finish(t *testing.T, s *scheduler, sec float64, id string) {
	t.Helper()
	if err := s.Finish(at(sec), id, Result{State: Done, OutputTokens: 100, GenerateTime: 10 * time.Second}); err != nil {
		t.Fatal(err)
	}
}

func drain(t *testing.T, s *scheduler, sec float64) []string {
	t.Helper()
	var order []string
	for {
		a := s.Next(at(sec))
		if a.Kind != ActStart {
			return order
		}
		order = append(order, a.JobID)
		finish(t, s, sec, a.JobID)
	}
}

func TestConfig(t *testing.T) {
	s := mk(t, Config{})
	if s.cfg.Policy != PolicyOrca || s.cfg.MaxParallel != 1 || s.cfg.BundleIdle != time.Minute {
		t.Fatalf("既定値: %+v", s.cfg)
	}
	for _, c := range []Config{
		{Policy: "x"}, {VRAMReserve: 1}, {MaxParallel: -1}, {AgingAfter: -1},
		{Models: []ModelSpec{{Name: "a"}, {Name: "a"}}}, {Models: []ModelSpec{{}}},
		{AppClass: map[string]Class{"x": 9}},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("エラーを期待: %+v", c)
		}
	}
}

func TestFIFO(t *testing.T) {
	s := mk(t, testConfig(PolicyFIFO))
	sub(t, s, 0, "1", "x", "a", class(Background))
	sub(t, s, 0, "2", "y", "s", class(Interactive))
	sub(t, s, 0, "3", "z", "a", nil)
	if err := s.MoveBundle(at(0), 0, Move{BundleID: s.jobs["3"].bundle.id, Top: true}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(drain(t, s, 1)); got != "[1 2 3]" {
		t.Fatal(got)
	}
	sub(t, s, 2, "4", "y", "s", nil)
	if a := expectStart(t, s, 2, "4"); len(a.Unload) != 1 || a.Unload[0] != "a" || !a.Load {
		t.Fatalf("同居しないはず: %+v", a)
	}
}

func TestPriority(t *testing.T) {
	s := mk(t, testConfig(PolicyPriority))
	sub(t, s, 0, "1", "x", "a", class(Background))
	sub(t, s, 0, "2", "y", "a", class(Normal))
	sub(t, s, 0, "3", "z", "s", class(Interactive))
	sub(t, s, 0, "4", "w", "a", class(Normal))
	if got := fmt.Sprint(drain(t, s, 1)); got != "[3 2 4 1]" {
		t.Fatal(got)
	}
	sub(t, s, 2, "5", "x", "a", class(Background))
	expectStart(t, s, 2, "5")
	sub(t, s, 3, "6", "z", "a", class(Interactive))
	if a := s.Next(at(3)); a.Kind != ActWait {
		t.Fatalf("割り込まないはず: %+v", a)
	}
}

func TestPreempt(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	sub(t, s, 0, "bg1", "batch", "a", class(Background))
	sub(t, s, 0, "bg2", "batch", "a", class(Background))
	expectStart(t, s, 0, "bg1")
	sub(t, s, 10, "chat", "chat", "a", class(Interactive))
	if a := s.Next(at(10)); a.Kind != ActPreempt || a.JobID != "bg1" {
		t.Fatalf("割り込みを期待: %+v", a)
	}
	if a := s.Next(at(10)); a.Kind != ActWait {
		t.Fatalf("Released前は待つ: %+v", a)
	}
	if err := s.Released(at(11), "bg1"); err != nil {
		t.Fatal(err)
	}
	expectStart(t, s, 11, "chat")
	finish(t, s, 12, "chat")
	expectStart(t, s, 12, "bg1") // 束内の順番を保つ
	if s.jobs["bg1"].restarts != 1 {
		t.Fatal("restarts")
	}
	s.Progress(at(13), "bg1", 1, true)
	sub(t, s, 13, "chat2", "chat", "a", class(Interactive))
	if a := s.Next(at(13)); a.Kind != ActWait {
		t.Fatalf("sent後は割り込まない: %+v", a)
	}
}

func TestPreemptGuards(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	sub(t, s, 0, "bg", "batch", "a", class(Background))
	expectStart(t, s, 0, "bg")
	s.ModelLoaded(at(5), "a", 5*time.Second)
	sub(t, s, 6, "chat", "chat", "a", class(Interactive))
	s.Progress(at(6), "bg", 500, false) // 進捗 500/600
	a := s.Next(at(6))
	if a.Kind != ActWait {
		t.Fatalf("進んでいれば割り込まない: %+v", a)
	}
	// 見込みを超えた場合は WakeAt で見直す
	c := testConfig(PolicyOrca)
	c.Models[0].DefaultOutTk = 200 // 見込み20秒
	s2 := mk(t, c)
	if _, err := s2.Submit(at(0), Request{JobID: "bg", App: "batch", Model: "a", Class: class(Background), PromptTokens: 100}); err != nil {
		t.Fatal(err)
	}
	expectStart(t, s2, 0, "bg")
	s2.ModelLoaded(at(0), "a", 0)
	sub(t, s2, 19, "chat", "chat", "a", class(Interactive))
	a = s2.Next(at(19))
	if a.Kind != ActWait || a.WakeAt.IsZero() {
		t.Fatalf("%+v", a)
	}
	if b := s2.Next(a.WakeAt); b.Kind != ActPreempt {
		t.Fatalf("超過後は割り込む: %+v", b)
	}
}

func TestCoresidency(t *testing.T) {
	c := testConfig(PolicyOrca)
	c.MaxParallel = 2
	s := mk(t, c)
	sub(t, s, 0, "1", "x", "a", class(Normal))
	expectStart(t, s, 0, "1")
	sub(t, s, 1, "2", "y", "b", class(Normal))
	sub(t, s, 1, "3", "z", "s", class(Normal))
	expectStart(t, s, 1, "3") // 8GBは空くまで待ち、2GBを先に
	v := s.Snapshot(at(1))
	for _, j := range v.Jobs {
		if j.ID == "2" && (j.Reason == nil || j.Reason.Code != "vram") {
			t.Fatalf("%+v", j.Reason)
		}
	}
	finish(t, s, 2, "3")
	finish(t, s, 2, "1")
	expectStart(t, s, 2, "2")
}

func TestOversizeAndProtected(t *testing.T) {
	c := testConfig(PolicyOrca)
	c.MaxParallel = 2
	s := mk(t, c)
	sub(t, s, 0, "1", "x", "s", class(Normal))
	expectStart(t, s, 0, "1")
	sub(t, s, 1, "big", "y", "huge", class(Interactive))
	sub(t, s, 1, "2", "z", "a", class(Normal))
	if a := s.Next(at(1)); a.Kind != ActWait {
		t.Fatalf("対話の場所を空ける: %+v", a)
	}
	finish(t, s, 2, "1")
	a := expectStart(t, s, 2, "big")
	if len(a.Unload) != 1 {
		t.Fatalf("%+v", a)
	}
	if b := s.Next(at(2)); b.Kind != ActWait {
		t.Fatalf("単独のみ: %+v", b)
	}
}

func TestAffinityAndStick(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	sub(t, s, 0, "a1", "x", "a", class(Normal))
	expectStart(t, s, 0, "a1")
	sub(t, s, 1, "b1", "y", "b", class(Normal))
	sub(t, s, 2, "a2", "x", "a", class(Normal))
	sub(t, s, 2, "a3", "x", "a", class(Normal))
	finish(t, s, 3, "a1")
	expectStart(t, s, 3, "a2")
	finish(t, s, 700, "a2")
	expectStart(t, s, 700, "b1")
}

func TestAging(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	sub(t, s, 0, "bg", "x", "a", class(Background))
	sub(t, s, 1900, "n", "y", "a", class(Normal))
	expectStart(t, s, 1900, "bg")
}

func TestInference(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	req := func(sec float64, id string, stream bool) Class {
		v, err := s.Submit(at(sec), Request{JobID: id, App: "x", Model: "a", Stream: stream})
		if err != nil {
			t.Fatal(err)
		}
		return v.Class
	}
	if req(0, "1", true) != Interactive {
		t.Fatal("最初の逐次表示は対話")
	}
	sec := 0.0
	var got Class
	for i := 1; i <= 3; i++ {
		id := fmt.Sprint(i)
		expectStart(t, s, sec, id)
		finish(t, s, sec+1, id)
		sec += 2
		got = req(sec, fmt.Sprint(i+1), true)
	}
	if got != Background {
		t.Fatal("直後が3回続けば裏方", got)
	}
	expectStart(t, s, sec, "4")
	finish(t, s, sec+1, "4")
	if req(sec+30, "5", true) != Interactive {
		t.Fatal("間が空けば対話")
	}
	req(sec+30, "6", true)
	if req(sec+30, "7", true) != Background {
		t.Fatal("同時3件は裏方")
	}
	if s.jobs["5"].bundle.class != Background {
		t.Fatal("待機中にも反映")
	}
	if v := sub(t, s, sec+31, "8", "u", "a", class(Urgent)); v.Class != Interactive {
		t.Fatal("指定の最優先は下げる")
	}
}

func TestUserClassAndBundle(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	v := sub(t, s, 0, "1", "x", "a", nil)
	if err := s.SetClass(at(0), 999, v.BundleID, Background); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.SetClass(at(0), s.version, v.BundleID, Background); err != nil {
		t.Fatal(err)
	}
	if err := s.Hold(at(0), 0, v.BundleID, true); err != nil {
		t.Fatal(err)
	}
	v2 := sub(t, s, 100, "2", "x", "a", nil) // 待機があるので同じ束
	if v2.BundleID != v.BundleID || v2.Class != Background || v2.Reason.Code != "held" {
		t.Fatalf("%+v", v2)
	}
	if a := s.Next(at(100)); a.Kind != ActWait {
		t.Fatal("保留中")
	}
	s.Hold(at(101), 0, v.BundleID, false)
	drain(t, s, 101)
	v3 := sub(t, s, 200, "3", "x", "a", nil)
	if v3.BundleID == v.BundleID || v3.Class != Background {
		t.Fatalf("%+v", v3)
	}
	if len(s.bundles) != 1 || s.bundles[0].source != ByApp {
		t.Fatal("掃除と引き継ぎ")
	}
}

func TestMoveAndPreview(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	var ids []string
	for i := range 3 {
		app := fmt.Sprint("app", i)
		ids = append(ids, sub(t, s, 0, app, app, "a", class(Normal)).BundleID)
	}
	dump := func() string {
		b, _ := json.Marshal(s.Snapshot(at(1)))
		return string(b)
	}
	before := dump()
	imp, err := s.PreviewMove(at(1), Move{BundleID: ids[2], Before: ids[0]})
	if err != nil {
		t.Fatal(err)
	}
	if dump() != before {
		t.Fatal("Previewが状態を変えた")
	}
	if len(imp) != 3 || imp[2].Delta >= 0 || imp[0].Delta <= 0 {
		t.Fatalf("%+v", imp)
	}
	if err := s.MoveBundle(at(1), 0, Move{BundleID: ids[2], Before: ids[0]}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(drain(t, s, 2)); got != "[app2 app0 app1]" {
		t.Fatal(got)
	}
}

func TestEta(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	for i := range 4 {
		id := fmt.Sprint(i)
		if _, err := s.Submit(at(0), Request{JobID: id, App: "x", Model: "a", BundleKey: "k", BundleTotal: 10}); err != nil {
			t.Fatal(err)
		}
		if i == 0 && s.Snapshot(at(0)).Bundles[0].EtaEarly != nil {
			t.Fatal("実績なしはnil")
		}
	}
	for range 3 {
		a := s.Next(at(1))
		finish(t, s, 1, a.JobID)
	}
	b := s.Snapshot(at(1)).Bundles[0]
	if b.EtaEarly == nil || !b.EtaLate.After(*b.EtaEarly) {
		t.Fatalf("%+v", b)
	}
}

func TestErrors(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	sub(t, s, 0, "1", "x", "a", nil)
	if _, err := s.Submit(at(0), Request{JobID: "1", Model: "a"}); !errors.Is(err, ErrDuplicate) {
		t.Fatal(err)
	}
	if _, err := s.Submit(at(0), Request{JobID: "2", Model: "zz"}); !errors.Is(err, ErrModel) {
		t.Fatal(err)
	}
	if s.Finish(at(0), "1", Result{State: Done}) == nil {
		t.Fatal("待機中のFinish")
	}
	expectStart(t, s, 0, "1")
	if running, _ := s.CancelJob(at(0), "1"); !running {
		t.Fatal("実行中")
	}
	finish(t, s, 1, "1")
	if s.Finish(at(1), "1", Result{State: Done}) == nil || s.Released(at(1), "1") == nil {
		t.Fatal("二重Finish")
	}
	if _, err := s.Submit(at(2), Request{JobID: "1", Model: "a"}); !errors.Is(err, ErrDuplicate) {
		t.Fatal("終了済みIDの再投入", err)
	}
	if _, err := s.CancelBundle(at(2), 0, "zz"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	s.Progress(at(2), "zz", 1, true)
	s.ModelLoaded(at(2), "zz", 1)
}

func TestManyPreview(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	for i := range 3000 {
		sub(t, s, 0, fmt.Sprint(i), fmt.Sprint("app", i%5), "a", nil)
	}
	start := time.Now()
	id := s.bundles[4].id
	if _, err := s.PreviewMove(at(1), Move{BundleID: id, Top: true}); err != nil {
		t.Fatal(err)
	}
	s.Snapshot(at(1))
	if d := time.Since(start); d > 2*time.Second {
		t.Fatal(d)
	}
}

func TestReserve(t *testing.T) {
	c := testConfig(PolicyOrca)
	c.MaxParallel = 2
	s := mk(t, c)
	sub(t, s, 0, "chat", "chat", "a", class(Interactive))
	expectStart(t, s, 0, "chat")
	finish(t, s, 1, "chat")
	sub(t, s, 2, "bg1", "batch", "a", class(Background))
	v := sub(t, s, 2, "bg2", "batch", "a", class(Background))
	expectStart(t, s, 2, "bg1")
	a := s.Next(at(2))
	if a.Kind != ActWait || a.WakeAt.IsZero() {
		t.Fatalf("予約枠を空ける: %+v", a)
	}
	if r := s.Snapshot(at(2)).Jobs[1].Reason; r.Detail != "対話用の枠を空けて待っています" {
		t.Fatalf("%+v %+v", r, v)
	}
	sub(t, s, 3, "chat2", "chat", "a", class(Interactive))
	expectStart(t, s, 3, "chat2") // 割り込まずに並走
	finish(t, s, 4, "chat2")
	expectStart(t, s, 700, "bg2") // 予約は期限で解ける

	f := mk(t, Config{Policy: PolicyPriority, MaxParallel: 2, VRAMMB: 12000, Models: c.Models})
	sub(t, f, 0, "chat", "chat", "a", class(Interactive))
	sub(t, f, 0, "bg1", "batch", "a", class(Background))
	expectStart(t, f, 0, "chat")
	expectStart(t, f, 0, "bg1")
}

func TestPreemptCost(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	sub(t, s, 0, "bg", "batch", "a", class(Background)) // 見込み60秒
	expectStart(t, s, 0, "bg")
	s.ModelLoaded(at(0), "a", 0)
	sub(t, s, 40, "chat", "chat", "a", class(Interactive))
	if a := s.Next(at(40)); a.Kind != ActWait {
		t.Fatalf("40秒捨てて20秒短縮はしない: %+v", a)
	}
}

func TestPreemptUnclassified(t *testing.T) {
	for _, stream := range []bool{false, true} {
		s := mk(t, testConfig(PolicyOrca))
		if _, err := s.Submit(at(0), Request{JobID: "long", App: "w", Model: "a", Stream: stream, MaxTokens: 8000}); err != nil {
			t.Fatal(err)
		}
		if stream {
			s.bundles[0].class = Normal
		}
		expectStart(t, s, 0, "long")
		s.ModelLoaded(at(0), "a", 0)
		sub(t, s, 10, "chat", "chat", "a", class(Interactive))
		want := ActPreempt
		if stream {
			want = ActWait
		}
		if a := s.Next(at(10)); a.Kind != ActPreempt && !stream {
			// 見込み内では短いとみなし、超えた時点で長いと分かる
			if b := s.Next(a.WakeAt); b.Kind != want {
				t.Fatalf("stream=%v %+v", stream, b)
			}
		} else if a.Kind != want {
			t.Fatalf("stream=%v %+v", stream, a)
		}
	}
}

func TestMoveAfterAndReset(t *testing.T) {
	c := testConfig(PolicyOrca)
	c.AppClass = map[string]Class{"cfg": Interactive}
	s := mk(t, c)
	var ids []string
	for _, app := range []string{"x", "y", "z"} {
		ids = append(ids, sub(t, s, 0, app, app, "a", class(Normal)).BundleID)
	}
	if err := s.MoveBundle(at(0), 0, Move{BundleID: ids[0], After: ids[1]}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []Move{{BundleID: ids[0], After: ids[1], Top: true}, {BundleID: ids[0], After: ids[1], Before: ids[2]}} {
		if err := s.MoveBundle(at(0), 0, m); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	if got := fmt.Sprint(drain(t, s, 1)); got != "[y x z]" {
		t.Fatal(got)
	}

	v := sub(t, s, 2, "1", "cfg", "a", nil)
	s.SetClass(at(2), 0, v.BundleID, Background)
	if err := s.ResetClass(at(2), 0, v.BundleID); err != nil {
		t.Fatal(err)
	}
	b := s.findBundle(v.BundleID)
	if b.class != Interactive || b.source != ByApp || s.apps["cfg"].userClass != nil {
		t.Fatalf("%+v", b)
	}
}

func TestRemote(t *testing.T) {
	c := testConfig(PolicyOrca)
	c.MaxRemote = 2
	c.Models = append(c.Models, ModelSpec{Name: "cloud", Slots: 8, Remote: true})
	for _, p := range []PolicyKind{PolicyFIFO, PolicyPriority, PolicyOrca} {
		c.Policy = p
		s := mk(t, c)
		sub(t, s, 0, "l1", "x", "a", class(Background))
		sub(t, s, 0, "l2", "x", "a", class(Background))
		for _, id := range []string{"c1", "c2", "c3"} {
			sub(t, s, 1, id, "y", "cloud", class(Background))
		}
		var got []string
		for a := s.Next(at(1)); a.Kind == ActStart; a = s.Next(at(1)) {
			got = append(got, a.JobID)
			if a.Remote && (a.Load || len(a.Unload) > 0) {
				t.Fatalf("%+v", a)
			}
		}
		slices.Sort(got)
		if fmt.Sprint(got) != "[c1 c2 l1]" {
			t.Fatal(p, got)
		}
		sub(t, s, 20, "chat", "z", "cloud", class(Interactive))
		if a := s.Next(at(20)); a.Kind != ActWait {
			t.Fatalf("クラウドには割り込まない: %+v", a)
		}
		finish(t, s, 21, "c1")
		if p != PolicyFIFO {
			expectStart(t, s, 21, "chat") // 優先度の順
		}
	}
}

func TestGate(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	sub(t, s, 0, "1", "x", "a", class(Interactive))
	expectStart(t, s, 0, "1")
	s.SetGate(at(30), Gate{LocalStopped: true, Detail: "ゲーム中"})
	a := s.Next(at(30))
	if a.Kind != ActPreempt || !a.Gated || s.jobs["1"].restarts != 0 || s.bundles[0].lost != 0 {
		t.Fatalf("%+v", a)
	}
	if b := s.Next(at(30)); b.Kind != ActWait {
		t.Fatalf("後始末の前は降ろさない: %+v", b)
	}
	s.Released(at(31), "1")
	if b := s.Next(at(31)); b.Kind != ActUnload || fmt.Sprint(b.Unload) != "[a]" {
		t.Fatalf("%+v", b)
	}
	v := s.Snapshot(at(31))
	if !v.Gate.LocalStopped || v.Jobs[0].Reason.Detail != "ゲーム中" || len(v.Loaded) != 0 {
		t.Fatalf("%+v", v)
	}
	// 降ろせなかった場合は間隔を空けて指示し直す
	s.ModelLoaded(at(31), "a", 0)
	b := s.Next(at(32))
	if b.Kind != ActWait || !b.WakeAt.Equal(at(41)) {
		t.Fatalf("%+v", b)
	}
	if b = s.Next(at(41)); b.Kind != ActUnload {
		t.Fatalf("%+v", b)
	}
	s.SetGate(at(50), Gate{BackgroundStopped: true})
	expectStart(t, s, 50, "1")
	s.Progress(at(50), "1", 1, true)
	s.SetGate(at(51), Gate{LocalStopped: true})
	if b = s.Next(at(51)); b.Kind != ActWait {
		t.Fatalf("送信済みは待つ: %+v", b)
	}
	finish(t, s, 52, "1")
	s.SetGate(at(52), Gate{BackgroundStopped: true})
	sub(t, s, 52, "bg", "y", "a", class(Background))
	s.Next(at(52))
	if b = s.Next(at(4000)); b.Kind == ActStart {
		t.Fatalf("待ちすぎでも裏方は始めない: %+v", b)
	}
}

func TestIdleUnload(t *testing.T) {
	for _, d := range []time.Duration{0, -1} {
		c := testConfig(PolicyOrca)
		c.IdleUnload = d
		s := mk(t, c)
		sub(t, s, 0, "1", "x", "a", nil)
		expectStart(t, s, 0, "1")
		finish(t, s, 10, "1")
		a := s.Next(at(10))
		if d < 0 {
			if !a.WakeAt.IsZero() {
				t.Fatalf("%+v", a)
			}
			continue
		}
		if a.Kind != ActWait || !a.WakeAt.Equal(at(310)) {
			t.Fatalf("%+v", a)
		}
		if a = s.Next(a.WakeAt); a.Kind != ActUnload {
			t.Fatalf("%+v", a)
		}
	}
}

func TestDisableByNegative(t *testing.T) {
	s := mk(t, Config{ReserveInteractive: -1, VRAMReserve: -1, PreemptMaxRestarts: -1})
	if s.cfg.ReserveInteractive != 0 || s.cfg.VRAMReserve != 0 || s.cfg.PreemptMaxRestarts != 0 {
		t.Fatalf("%+v", s.cfg)
	}
}
