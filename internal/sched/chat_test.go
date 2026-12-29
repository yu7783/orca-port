package sched

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

func subPrompt(t *testing.T, s *scheduler, sec float64, id, app string, c Class, tokens int) {
	t.Helper()
	if _, err := s.Submit(at(sec), Request{JobID: id, App: app, Model: "a", Class: &c, PromptTokens: tokens}); err != nil {
		t.Fatal(err)
	}
}

// chatConfig は入力150トークン/秒、2枠。
func chatConfig(p PolicyKind) Config {
	return Config{Policy: p, VRAMMB: 12000, MaxParallel: 2, Models: []ModelSpec{
		{Name: "a", VRAMMB: 6000, Slots: 2, PrefillTPS: 150, GenerateTPS: 28},
	}}
}

func TestChatPrefill(t *testing.T) {
	for _, p := range []PolicyKind{PolicyFIFO, PolicyPriority, PolicyOrca} {
		s := mk(t, chatConfig(p))
		subPrompt(t, s, 0, "chat", "c", Interactive, 100)
		expectStart(t, s, 0, "chat")
		subPrompt(t, s, 1, "long", "l", Normal, 1500)
		subPrompt(t, s, 1, "short", "s", Background, 100)
		if p != PolicyOrca {
			expectStart(t, s, 1, "long")
			continue
		}
		expectStart(t, s, 1, "short")
		finish(t, s, 2, "short")
		a := s.Next(at(2))
		if a.Kind != ActWait || !a.WakeAt.Equal(at(121)) {
			t.Fatalf("上限で見直す: %+v", a)
		}
		if r := s.Snapshot(at(2)).Jobs[1].Reason; r.Code != "chat_active" {
			t.Fatalf("%+v", r)
		}
		v := s.version
		if s.Snapshot(at(121)).Version == v {
			t.Fatal("上限に達したら版が変わる")
		}
		expectStart(t, s, 121, "long")
	}
}

func TestChatPrefillUnknownAndSpacing(t *testing.T) {
	s := mk(t, chatConfig(PolicyOrca))
	subPrompt(t, s, 0, "chat", "c", Interactive, 100)
	expectStart(t, s, 0, "chat")
	subPrompt(t, s, 0, "u1", "x", Normal, 0) // 実績がなく不明なら長いとみなす
	subPrompt(t, s, 0, "u2", "y", Normal, 0)
	if a := s.Next(at(0)); a.Kind != ActWait {
		t.Fatalf("%+v", a)
	}
	expectStart(t, s, 120, "u1")
	finish(t, s, 121, "u1")
	if a := s.Next(at(121)); a.Kind != ActWait || !a.WakeAt.Equal(at(240)) {
		t.Fatalf("続けては始めない: %+v", a)
	}
	finish(t, s, 122, "chat")
	expectStart(t, s, 122, "u2")
}

// 対話が途切れず続いても裏方は進み、返答中の長い入力の開始は間隔が空く。
func TestChatContinuousRandom(t *testing.T) {
	for seed := range uint64(100) {
		r := rand.New(rand.NewPCG(seed, 3))
		s := mk(t, chatConfig(PolicyOrca))
		chat, sec := 0, 0.0
		next := func() {
			chat++
			subPrompt(t, s, sec, fmt.Sprint("chat", chat), "c", Interactive, 100)
		}
		next()
		expectStart(t, s, sec, "chat1")
		const long = 5
		for i := range long {
			subPrompt(t, s, 0, fmt.Sprint("bg", i), fmt.Sprint("b", i%3), Background, 1000+r.IntN(3000))
		}
		running, started, last := "", 0, -1e9
		for sec = 1; started < long && sec < 3000; sec += 1 + float64(r.IntN(10)) {
			if running != "" {
				finish(t, s, sec, running)
				running = ""
			}
			for a := s.Next(at(sec)); a.Kind == ActStart; a = s.Next(at(sec)) {
				if a.JobID[0] != 'b' {
					continue
				}
				if sec-last < s.cfg.ChatDeferMax.Seconds() {
					t.Fatalf("seed %d: 間隔 %v", seed, sec-last)
				}
				running, started, last = a.JobID, started+1, sec
			}
			// 次の対話を始めてから前の対話を終える
			old := chat
			next()
			finish(t, s, sec, fmt.Sprint("chat", old))
			s.Next(at(sec))
		}
		limit := (time.Duration(long)*s.cfg.ChatDeferMax + time.Minute).Seconds()
		if started != long || sec > limit+20 {
			t.Fatalf("seed %d: 開始 %d件 %v秒", seed, started, sec)
		}
	}
}

func TestCachedLoss(t *testing.T) {
	s := mk(t, testConfig(PolicyOrca))
	subPrompt(t, s, 0, "bg", "b", Background, 5000) // 入力10秒
	expectStart(t, s, 0, "bg")
	s.ModelLoaded(at(0), "a", 0)
	j := s.jobs["bg"]
	if got := s.loss(at(8), j, false); got != 8*time.Second {
		t.Fatal("入力中か分からなければ全部失う", got)
	}
	s.Progress(at(30), "bg", 10, false)
	if got := s.loss(at(30), j, false); got != 20*time.Second {
		t.Fatal("入力はキャッシュから戻る", got)
	}
	if got := s.loss(at(30), j, true); got != 30*time.Second {
		t.Fatal("モデルを降ろすと全部失う", got)
	}
	s.SetGate(at(30), Gate{LocalStopped: true})
	s.Next(at(30))
	if j.cached != 5000 || s.longInput(j) {
		t.Fatal("キャッシュがあれば短い入力", j.cached)
	}
	s.Released(at(30), "bg")
	s.ModelUnloaded(at(30), "a")
	if j.cached != 0 {
		t.Fatal("降ろすとキャッシュは消える")
	}
}

// 対話がいない間は長い入力にも予約枠を貸し、対話が来たら返させる。
// 隣で入力処理が始まったばかりの裏方も止める。
func TestBorrowAndStall(t *testing.T) {
	s := mk(t, chatConfig(PolicyOrca))
	for i, sec := range []float64{0, 100} {
		id := fmt.Sprint("c", i)
		subPrompt(t, s, sec, id, "c", Interactive, 100)
		expectStart(t, s, sec, id)
		finish(t, s, sec+1, id)
	}
	s.models[0].out = 2000 // 出力の見込みが約71秒。間隔100秒の30%を超える
	subPrompt(t, s, 110, "bg1", "b", Background, 1500)
	subPrompt(t, s, 110, "bg2", "d", Background, 1500)
	expectStart(t, s, 110, "bg1")
	a := s.Next(at(110))
	if a.Kind == ActStart {
		t.Fatalf("出力の見込みが長いので貸さない: %+v", a)
	}
	s.models[0].out = 100
	expectStart(t, s, 110, "bg2")
	if !s.jobs["bg2"].borrowed {
		t.Fatal("借り手の印")
	}
	s.ModelLoaded(at(110), "a", 0)
	subPrompt(t, s, 111, "chat", "c", Interactive, 100)
	if a = s.Next(at(111)); a.Kind != ActPreempt || a.JobID != "bg2" {
		t.Fatalf("借り手を返させる: %+v", a)
	}
	if err := s.Released(at(111), "bg2"); err != nil {
		t.Fatal(err)
	}
	// bg1 は入力の途中(10秒中1秒)なので、対話の開始前に止める
	if a = s.Next(at(111)); a.Kind != ActPreempt || a.JobID != "bg1" {
		t.Fatalf("入力中の裏方を止める: %+v", a)
	}
	expectStart(t, s, 111, "chat")
	s.Released(at(114), "bg1")
	if a = s.Next(at(114)); a.Kind != ActWait {
		t.Fatalf("返答中は長い入力を始めない: %+v", a)
	}
	expectStart(t, s, 234, "bg1") // 上限で始めた仕事は止めない
	if v, ok := s.stopStalling(at(234)); ok {
		t.Fatalf("%+v", v)
	}
}
