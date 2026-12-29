package rpac

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSum struct {
	calls atomic.Int32
	fail  atomic.Bool
	gate  chan struct{}
}

// Summarize は本文の先頭を写し、実在する行と作り話を FACTS に挙げる。
func (f *fakeSum) Summarize(ctx context.Context, r SummaryRequest) (string, error) {
	f.calls.Add(1)
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if f.fail.Load() {
		return "", errors.New("失敗")
	}
	m, err := ParseMessages(r.Messages)
	if err != nil {
		return "", err
	}
	src := []rune(m[1].Text)
	line := ""
	if _, after, ok := strings.Cut(m[1].Text, "user: "); ok {
		line, _, _ = strings.Cut(after, "。")
	}
	return "要約:" + string(src[:min(len(src), 3000)]) + "\nFACTS:\n- " + line + "\n- 存在しない作り話9999\n", nil
}

func raw(v map[string]any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func msg(role, text string) json.RawMessage {
	return raw(map[string]any{"role": role, "content": text})
}

var words = []string{"決定", "会議", "予算", "試験", "サーバー", "main.go", "2026年3月4日", "1200円", "です。", "を変更した。", "hello ", "</record>", "\n"}

func text(r *rand.Rand, n int) string {
	var b strings.Builder
	for range n {
		b.WriteString(words[r.IntN(len(words))])
	}
	return b.String()
}

func turn(r *rand.Rand, id int) []json.RawMessage {
	size := 1 + r.IntN(80)
	if r.IntN(20) == 0 {
		size = 600
	}
	u := msg("user", fmt.Sprintf("発言%d %s", id, text(r, size)))
	if r.IntN(8) == 0 {
		u = raw(map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": text(r, 5)},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
		}})
	}
	out := []json.RawMessage{u}
	if r.IntN(3) == 0 {
		var calls []any
		var results []json.RawMessage
		for i := range 1 + r.IntN(3) {
			cid := fmt.Sprintf("c%d-%d", id, i)
			calls = append(calls, map[string]any{"id": cid, "type": "function", "function": map[string]any{"name": "f", "arguments": "{}"}})
			results = append(results, raw(map[string]any{"role": "tool", "tool_call_id": cid, "content": text(r, r.IntN(150))}))
		}
		out = append(out, raw(map[string]any{"role": "assistant", "content": nil, "tool_calls": calls}))
		out = append(out, results...)
	}
	return append(out, msg("assistant", text(r, 1+r.IntN(60))))
}

func paired(t *testing.T, list []json.RawMessage) {
	t.Helper()
	msgs, err := ParseMessages(list)
	if err != nil {
		t.Fatal(err)
	}
	calls, results := map[string]bool{}, map[string]bool{}
	for _, m := range msgs {
		for _, id := range m.CallIDs {
			calls[id] = true
		}
		if m.Role == "tool" {
			if !calls[m.ToolCallID] {
				t.Fatalf("結果だけが残った: %s", m.ToolCallID)
			}
			results[m.ToolCallID] = true
		}
	}
	// 末尾の呼び出し待ちを除き、呼び出しには結果がある。
	for id := range calls {
		if !results[id] && msgs[len(msgs)-1].Role != "assistant" && msgs[len(msgs)-1].Role != "tool" {
			t.Fatalf("呼び出しだけが残った: %s", id)
		}
	}
}

func newEngine(t *testing.T, o Options) *Engine {
	t.Helper()
	e, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	e.SetEnabled("app", true)
	return e
}

func TestRandomConversations(t *testing.T) {
	compressed := 0
	for seed := range 20 {
		r := rand.New(rand.NewPCG(uint64(seed), 1))
		ctxSize := []int{4000, 8000, 16000}[seed%3]
		store := NewMemStore()
		e := newEngine(t, Options{Store: store, Summarizer: &fakeSum{}})
		sys := msg("system", "あなたは助手です。"+text(r, 10))
		history := []json.RawMessage{sys}
		var all strings.Builder
		for i := range 30 {
			step := turn(r, i)
			// 直近の1まとまりの入力で判定する(返答待ちの状態)。
			history = append(history, step[:len(step)-1]...)
			res, err := e.Prepare(context.Background(), Request{App: "app", Messages: history, ContextTokens: ctxSize, Wait: true})
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := ParseMessages(res.Messages)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Overflow {
				if got := total(msgs); got > res.Limit || res.SentTokens > res.Limit {
					t.Fatalf("seed %d turn %d: 上限超え %d/%d > %d", seed, i, got, res.SentTokens, res.Limit)
				}
			} else {
				// 超えてよいのは最後のまとまりだけで入らない場合。
				in, _ := ParseMessages(history)
				starts := unitStarts(in)
				if last := total(in[starts[len(starts)-1]:]); last < ctxSize/3 {
					t.Fatalf("seed %d turn %d: 不要な超過 sent=%d limit=%d last=%d err=%q", seed, i, res.SentTokens, res.Limit, last, res.LastError)
				}
			}
			if string(res.Messages[0]) != string(sys) {
				t.Fatal("PACが変わった")
			}
			paired(t, res.Messages)
			if res.Compressed {
				compressed++
			}
			history = append(history, step[len(step)-1])
			e.Wait()
		}
		in, _ := ParseMessages(history)
		for _, m := range in {
			all.WriteString(m.Text + "\x00")
		}
		for _, s := range store.m {
			for _, f := range s.Facts {
				if !strings.Contains(all.String(), f.Text) {
					t.Fatalf("原文に無い事実: %q", f.Text)
				}
			}
			for _, l := range s.Layers {
				if tokensOf(l) > int(0.15*float64(ctxSize))/3 {
					t.Fatalf("層の上限超え %d", tokensOf(l))
				}
			}
		}
	}
	if compressed < 100 {
		t.Fatalf("圧縮がほとんど起きていない: %d", compressed)
	}
}

func TestSplit(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 7))
	for range 50 {
		list := []json.RawMessage{msg("system", "s")}
		for i := range 2 + r.IntN(30) {
			list = append(list, turn(r, i)...)
		}
		msgs, _ := ParseMessages(list)
		p := Split(msgs, 100, 8000+r.IntN(20000), 1000, Config{})
		if len(p.PAC)+len(p.Old)+len(p.NC) != len(msgs) || len(p.NC) == 0 || splits(msgs, p.Cut) {
			t.Fatalf("分割が不正 %+v", p)
		}
	}
}

func history(n int, tag string) (out []json.RawMessage) {
	for i := range n {
		out = append(out, msg("user", fmt.Sprintf("%sの件%d。%s", tag, i, strings.Repeat("あ", 300))),
			msg("assistant", strings.Repeat("い", 300)))
	}
	return append(out, msg("user", "どうなった?"))
}

func joined(list []json.RawMessage) string {
	var b strings.Builder
	for _, m := range list {
		b.Write(m)
	}
	return b.String()
}

func TestBackgroundSwitchEditsAndApps(t *testing.T) {
	f := &fakeSum{gate: make(chan struct{})}
	e := newEngine(t, Options{Summarizer: f, Config: Config{NCMin: 1000, NoSearch: true}})
	e.SetEnabled("other", true)
	h := history(14, "甲案")
	req := Request{App: "app", Messages: h, ContextTokens: 12000}
	do := func(r Request) Result {
		t.Helper()
		res, err := e.Prepare(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := do(req)
	if first.Compressed || !first.Compressing || joined(first.Messages) != joined(h) {
		t.Fatalf("作成中は原文のまま: %+v", first)
	}
	do(req) // 同時に1つ
	f.gate <- struct{}{}
	for done := false; !done; {
		select {
		case f.gate <- struct{}{}:
		case <-time.After(20 * time.Millisecond):
			done = true
		}
	}
	e.Wait()
	close(f.gate)
	second := do(req)
	if !second.Compressed || second.SentTokens >= second.OriginalTokens || !strings.Contains(joined(second.Messages), "record") {
		t.Fatalf("切り替わらない: %+v", second)
	}

	// 別アプリには使わない。
	other := req
	other.App = "other"
	if do(other).Compressed {
		t.Fatal("アプリをまたいだ")
	}
	e.Wait()

	// 先頭を編集すると古い要約は使わない。
	edited := req
	edited.Messages = slices.Clone(h)
	edited.Messages[0] = msg("user", "乙案に差し替え。")
	res := do(edited)
	if res.Compressed || strings.Contains(joined(res.Messages), "甲案の件0。") {
		t.Fatalf("古い要約が混ざった: %+v", res)
	}
	e.Wait()

	// 途中の編集では、一致する所まで戻る。
	mid := req
	mid.Messages = slices.Clone(h)
	mid.Messages[second.Covered-1] = msg("assistant", "全部やめた")
	if res := do(mid); res.Covered >= second.Covered {
		t.Fatalf("編集後も同じ要約: %d", res.Covered)
	}
	e.Wait()

	if err := e.Delete("app", second.Conversation); err != nil {
		t.Fatal(err)
	}
	if do(req).Compressed {
		t.Fatal("削除後に残っている")
	}
}

func TestFailureDisabledRetentionCloud(t *testing.T) {
	f := &fakeSum{}
	now := time.Unix(1_000_000, 0)
	e := newEngine(t, Options{Summarizer: f, Config: Config{NCMin: 1000}, Retention: time.Hour, Now: func() time.Time { return now }})
	h := history(14, "甲案")
	h[len(h)-1] = msg("user", "甲案の件3はどうなった?")
	req := Request{App: "app", Messages: h, ContextTokens: 12000}
	do := func(r Request) Result {
		t.Helper()
		res, err := e.Prepare(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		e.Wait()
		return res
	}
	off := req
	off.App = "off"
	if res := do(off); res.Compressing || f.calls.Load() != 0 {
		t.Fatal("初期設定はオフ")
	}
	f.fail.Store(true)
	do(req)
	if res := do(req); res.Compressed || res.LastError == "" || joined(res.Messages) != joined(h) {
		t.Fatalf("失敗時は原文: %+v", res)
	}
	f.fail.Store(false)
	cloud := req
	cloud.ContextTokens = 14000
	cloud.Cloud = &CloudPolicy{Rates: Rates{0.1, 1.25, 5}, CacheTTL: 5 * time.Minute}
	do(cloud)
	if res := do(cloud); res.Compressed {
		t.Fatalf("キャッシュ有効中は圧縮しない: %+v", res)
	}
	cloud.Cloud.Idle = time.Hour
	if res := do(cloud); !res.Compressed || res.CloudReason != ReasonExpired {
		t.Fatalf("期限切れで切り替える: %+v", res)
	}
	cloud.Cloud.Idle = 0
	res := do(cloud)
	if !res.Compressed {
		t.Fatal("一度切り替えたら戻さない")
	}
	if !strings.Contains(string(res.Messages[len(res.Messages)-1]), "excerpts") || strings.Contains(string(res.Messages[0]), "excerpts") {
		t.Fatalf("抜粋は末尾側: hits=%d", res.SearchHits)
	}
	now = now.Add(2 * time.Hour)
	if do(req).Compressed {
		t.Fatal("期限切れの要約を使った")
	}
}

func TestSearchJapanese(t *testing.T) {
	msgs, _ := ParseMessages([]json.RawMessage{
		msg("user", "今日はいい天気ですね。散歩に行きました。"),
		msg("user", "認証方式はパスキーに決定しました。理由はフィッシングに強いからです。"),
		msg("user", "昼ご飯はカレーでした。"),
		msg("user", "設定ファイルは config.yaml に置きます。"),
	})
	for q, want := range map[string]int{"認証方式は何にしましたか": 1, "カレーの話": 2, "ＣＯＮＦＩＧはどこ": 3} {
		h := Search(msgs, len(msgs), q, 1, 500)
		if len(h) != 1 || h[0].Index != want {
			t.Errorf("%s: %+v", q, h)
		}
	}
	if h := Search(msgs, len(msgs), "認証", 5, 10); len(h) != 0 {
		t.Error("量の上限を超えた")
	}
}

func TestBreakEven(t *testing.T) {
	for _, c := range []struct {
		read         float64
		local, cloud int
	}{{0.1, 4, 13}, {0.05, 10, 25}, {0.025, 20, 50}} {
		r := Rates{CacheRead: c.read, CacheWrite: 1.25, Output: 5}
		if l, cl := BreakEven(50000, 15000, 5000, r, false), BreakEven(50000, 15000, 5000, r, true); l != c.local || cl != c.cloud {
			t.Errorf("%v: %d %d", c.read, l, cl)
		}
	}
}

func TestFactsOnlyFromSource(t *testing.T) {
	src := []string{"期限は2026年3月4日です。担当は田中さん。"}
	for _, f := range extractFacts(src, []string{"田中さん", "佐藤さん", "期限は2026年3月5日"}) {
		if !strings.Contains(src[0], f.Text) {
			t.Errorf("原文に無い: %q", f.Text)
		}
	}
}
