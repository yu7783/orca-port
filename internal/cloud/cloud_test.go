package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "sk-test-SECRET0123456789"
const secretText = "秘密の会話本文"

type keys struct{}

func (keys) Key(string) (string, error) { return testKey, nil }

type badKeys struct{}

func (badKeys) Key(string) (string, error) { return "", errors.New(testKey) }

func allow(ctx context.Context) context.Context {
	return WithCaller(ctx, Caller{App: "app", Bundle: "b1", AllowExternal: true})
}

func setup(t *testing.T, kind Kind, opt Options, m Model, h http.HandlerFunc) *Backend {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	m.Name, m.Provider, m.Upstream = "c", "p", "up-model"
	if opt.RetryBase == 0 {
		opt.RetryBase = time.Millisecond
	}
	b, err := New(Config{Providers: []Provider{{Name: "p", Kind: kind, BaseURL: s.URL, AllowInsecureLoopback: true}}, Models: []Model{m}}, keys{}, opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func call(t *testing.T, b *Backend, body string) (*http.Response, string, error) {
	t.Helper()
	res, err := b.Do(allow(context.Background()), "c", "/v1/chat/completions", http.Header{"Authorization": {"Bearer app-token"}}, []byte(body))
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	return res, string(out), err
}

func testPrices(p string) PriceTable {
	return PriceTable{{Provider: p, Model: "up-model", Rates: Rates{Input: 1, CacheRead: 0.1, CacheWrite: 1.25, Output: 5}, Currency: "USD", Checked: "x"}}
}

func ledger(t *testing.T, l Limits) (*Ledger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	g, err := OpenLedger(path, "USD", l, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return g, path
}

func TestPassthroughKeepsBytes(t *testing.T) {
	var got string
	var auth string
	b := setup(t, OpenAI, Options{}, Model{}, func(w http.ResponseWriter, r *http.Request) {
		x, _ := io.ReadAll(r.Body)
		got, auth = string(x), r.Header.Get("Authorization")
		io.WriteString(w, `{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	})
	msgs := `[ {"role":"system","content":"日本語<&>","cache_control":{"type":"ephemeral"}} ]`
	_, _, err := call(t, b, `{"model":"c","messages":`+msgs+`,"z":1.50,"prompt_cache_key":"k","id_slot":2}`)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"model":"up-model","messages":` + msgs + `,"z":1.50,"prompt_cache_key":"k"}`
	if got != want || auth != "Bearer "+testKey {
		t.Fatalf("%s / %s", got, auth)
	}
}

const convIn = `{"model":"c","temperature":0.7,"stop":"END","parallel_tool_calls":false,
"messages":[{"role":"system","content":"指示"},{"role":"developer","content":"追加"},
{"role":"user","content":[{"type":"text","text":"これは何","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},
{"role":"assistant","content":null,"tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{\"a\":\"あ\"}"}},{"id":"t2","type":"function","function":{"name":"f","arguments":""}}]},
{"role":"tool","tool_call_id":"t1","content":"結果1"},{"role":"tool","tool_call_id":"t2","content":"結果2"},{"role":"user","content":"続けて"}],
"tools":[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}}],
"tool_choice":"required"}`

func TestAnthropicRoundTrip(t *testing.T) {
	var sent map[string]any
	var hdr http.Header
	g, _ := ledger(t, Limits{})
	b := setup(t, Anthropic, Options{Ledger: g, Prices: testPrices("p")}, Model{CacheControl: CachePrefix}, func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header
		json.NewDecoder(r.Body).Decode(&sent)
		io.WriteString(w, `{"id":"msg_1","type":"message","content":[{"type":"text","text":"はい"},{"type":"tool_use","id":"t3","name":"f","input":{"a":"い"}}],
"stop_reason":"tool_use","usage":{"input_tokens":10,"cache_read_input_tokens":1000,"cache_creation_input_tokens":200,"cache_creation":{"ephemeral_1h_input_tokens":0},"output_tokens":20}}`)
	})
	res, out, err := call(t, b, convIn)
	if err != nil || res.StatusCode != 200 {
		t.Fatal(err, out)
	}
	s, _ := json.Marshal(sent)
	msgs := sent["messages"].([]any)
	last := msgs[2].(map[string]any)["content"].([]any)
	if len(msgs) != 3 || len(last) != 3 || last[0].(map[string]any)["type"] != "tool_result" || len(sent["system"].([]any)) != 2 {
		t.Fatal(string(s))
	}
	for _, w := range []string{`"tool_choice":{"disable_parallel_tool_use":true,"type":"any"}`, `"input_schema"`, `"stop_sequences":["END"]`,
		`"media_type":"image/png"`, `"input":{}`, `"input":{"a":"あ"}`, `"ttl":"1h"`, `"max_tokens":4096`} {
		if !strings.Contains(string(s), w) {
			t.Error("missing", w, string(s))
		}
	}
	// アプリがキャッシュを指定したので、こちらでは足さない。
	if strings.Contains(string(s), "temperature") || strings.Count(string(s), "cache_control") != 1 {
		t.Error(string(s))
	}
	if hdr.Get("x-api-key") != testKey || hdr.Get("Authorization") != "" || hdr.Get("anthropic-version") != anthropicVersion {
		t.Error(hdr)
	}
	if !strings.Contains(res.Header.Get("X-Orca-Cloud-Warning"), "temperature") {
		t.Error(res.Header)
	}
	for _, w := range []string{`"finish_reason":"tool_calls"`, `"prompt_tokens":1210`, `"cached_tokens":1000`, `"cache_write_tokens":200`, `"arguments":"{\"a\":\"い\"}"`, `"content":"はい"`} {
		if !strings.Contains(out, w) {
			t.Error("missing", w, out)
		}
	}
	// 10*1 + 1000*0.1 + 200*1.25 + 20*5 = 460
	if all, _, _ := g.Spent("app"); all != 460 {
		t.Error(all)
	}
}

func TestPrefixCacheAndStability(t *testing.T) {
	m := Model{Upstream: "u", MaxOutput: 10, CacheControl: CachePrefix}
	conv := func(extra string) string {
		f, _ := parseObject([]byte(`{"messages":[{"role":"system","content":"s"},{"role":"user","content":"q"}` + extra + `],"tools":[{"type":"function","function":{"name":"f"}}]}`))
		out, _, _, err := toAnthropic(f, m)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	a, b := conv(""), conv(`,{"role":"assistant","content":"a"},{"role":"user","content":"q2"}`)
	prefix := a[:len(a)-len("]}")]
	if !strings.HasPrefix(b, prefix) || !strings.Contains(a, `"system":[{"cache_control":{"type":"ephemeral"},`) || conv("") != a {
		t.Fatal(a, "\n", b)
	}
}

func TestConversionRejects(t *testing.T) {
	b := setup(t, Anthropic, Options{}, Model{NoForcedTool: true}, func(http.ResponseWriter, *http.Request) { t.Error("送ってはいけない") })
	u := `{"role":"user","content":"` + secretText + `"}`
	for _, body := range []string{
		`{"messages":[` + u + `],"n":2}`,
		`{"messages":[` + u + `],"response_format":{"type":"json_object"}}`,
		`{"messages":[` + u + `,{"role":"system","content":"途中"}]}`,
		`{"messages":[{"role":"user","content":[{"type":"input_audio"}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://x/y.png"}}]}]}`,
		`{"messages":[` + u + `],"tool_choice":"required"}`,
		`{"messages":[` + u + `],"logprobs":true}`,
		`not json`,
	} {
		res, out, err := call(t, b, body)
		if err != nil || res.StatusCode != 400 || strings.Contains(out, secretText) {
			t.Error(body, err, out)
		}
	}
}

func sse(w http.ResponseWriter, lines ...string) {
	for _, l := range lines {
		io.WriteString(w, "data: "+l+"\n\n")
		w.(http.Flusher).Flush()
	}
}

func TestAnthropicStream(t *testing.T) {
	g, _ := ledger(t, Limits{})
	b := setup(t, Anthropic, Options{Ledger: g, Prices: testPrices("p")}, Model{}, func(w http.ResponseWriter, _ *http.Request) {
		sse(w, `{"type":"message_start","message":{"id":"m","usage":{"input_tokens":100,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"ping"}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"こんに"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ちは𠮷"}}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"a\":\"日"}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"本\"}"}}`,
			`{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"t2","name":"g","input":{}}}`,
			`{"type":"content_block_stop","index":3}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}`,
			`{"type":"message_stop"}`)
	})
	_, out, err := call(t, b, `{"stream":true,"messages":[{"role":"user","content":"q"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var text, args strings.Builder
	finish := ""
	for _, line := range strings.Split(out, "\n") {
		d, ok := strings.CutPrefix(line, "data: ")
		if !ok || d == "[DONE]" {
			continue
		}
		var v struct {
			Choices []struct {
				Delta struct {
					Content string
					Calls   []oaToolCall `json:"tool_calls"`
				}
				Finish string `json:"finish_reason"`
			}
		}
		if err := json.Unmarshal([]byte(d), &v); err != nil {
			t.Fatal(err, d)
		}
		for _, c := range v.Choices {
			text.WriteString(c.Delta.Content)
			for _, x := range c.Delta.Calls {
				args.WriteString(x.Function.Arguments)
			}
			finish += c.Finish
		}
	}
	if text.String() != "こんにちは𠮷" || args.String() != `{"a":"日本"}{}` || finish != "tool_calls" || !strings.HasSuffix(out, "data: [DONE]\n\n") {
		t.Fatal(text.String(), args.String(), finish)
	}
	if all, _, _ := g.Spent("app"); all != 150 {
		t.Error(all)
	}
}

func TestStreamErrorsAndCut(t *testing.T) {
	mode := "error"
	g, _ := ledger(t, Limits{})
	var n atomic.Int32
	b := setup(t, Anthropic, Options{Ledger: g, Prices: testPrices("p")}, Model{}, func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		if mode == "error" {
			sse(w, `{"type":"error","error":{"type":"overloaded_error","message":"`+secretText+testKey+`"}}`)
			return
		}
		sse(w, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`)
	})
	body := `{"stream":true,"messages":[{"role":"user","content":"q"}]}`
	_, out, err := call(t, b, body)
	if err != nil || !strings.Contains(out, `"code":529`) || strings.Contains(out, secretText) || strings.Contains(out, testKey) {
		t.Fatal(out, err)
	}
	if all, _, _ := g.Spent("app"); all != 0 {
		t.Error("出力前の失敗は数えない", all)
	}
	mode = "cut"
	_, _, err = call(t, b, body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || n.Load() != 2 {
		t.Fatal(err, n.Load())
	}
	if all, _, _ := g.Spent("app"); all < 5*4096 {
		t.Error("途中で切れたら見積もりで数える", all)
	}
}

func TestCompatibleStream(t *testing.T) {
	var sent string
	var got UsageReport
	lines := []string{`{"choices":[{"delta":{"content":"日本"}}]}`,
		`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":130,"prompt_tokens_details":{"cached_tokens":50}}}`, `[DONE]`}
	b := setup(t, Gemini, Options{Prices: testPrices("p"), OnUsage: func(u UsageReport) { got = u }}, Model{}, func(w http.ResponseWriter, r *http.Request) {
		x, _ := io.ReadAll(r.Body)
		sent = string(x)
		io.WriteString(w, ": comment\n\n")
		sse(w, lines...)
	})
	_, out, err := call(t, b, `{"stream":true,"messages":[]}`)
	want := ": comment\n\n"
	for _, l := range lines {
		want += "data: " + l + "\n\n"
	}
	if err != nil || out != want || !strings.Contains(sent, `"stream_options":{"include_usage":true}`) {
		t.Fatal(err, out, sent)
	}
	// 50*1 + 50*0.1 + 30*5 = 205
	if got.Cost == nil || *got.Cost != 205 || got.Usage.Output != 30 {
		t.Fatalf("%+v", got)
	}
}

func TestRetry(t *testing.T) {
	var n atomic.Int32
	var status, fails int32 = 429, 2
	after := "0"
	b := setup(t, OpenAI, Options{}, Model{}, func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) <= fails {
			w.Header().Set("Retry-After", after)
			w.WriteHeader(int(status))
			fmt.Fprintf(w, `{"error":{"message":"%s %s","type":"rate_limit_error","param":"%s"}}`, testKey, secretText, testKey)
			return
		}
		io.WriteString(w, `{}`)
	})
	try := func(wantStatus int, wantCalls int32) {
		t.Helper()
		n.Store(0)
		res, out, err := call(t, b, `{"messages":[]}`)
		if err != nil || res.StatusCode != wantStatus || n.Load() != wantCalls {
			t.Fatal(err, out, n.Load())
		}
		if strings.Contains(out, testKey) || strings.Contains(out, secretText) {
			t.Fatal("漏れ", out)
		}
	}
	try(200, 3)
	fails = 10
	try(429, 3)
	status = 503
	try(503, 3)
	status = 400
	try(400, 1)
	status, after = 429, "3600" // 長すぎる指定は待たずに返す
	try(429, 1)
}

func TestKeyAndRedirect(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	defer other.Close()
	b := setup(t, Anthropic, Options{}, Model{}, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	res, out, err := call(t, b, `{"messages":[{"role":"user","content":"q"}]}`)
	if err != nil || res.StatusCode != 502 || leaked.Load() {
		t.Fatal(err, out, leaked.Load())
	}
	b.keys = badKeys{}
	_, _, err = call(t, b, `{"messages":[{"role":"user","content":"q"}]}`)
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatal(err)
	}
	for _, p := range []Provider{
		{Name: "p", Kind: Compatible, BaseURL: "http://example.com", AllowInsecureLoopback: true},
		{Name: "p", Kind: Compatible, BaseURL: "http://127.0.0.1:1"},
		{Name: "p", Kind: Compatible, BaseURL: "https://u:" + testKey + "@example.com"},
		{Name: "p", Kind: Compatible},
	} {
		if _, err := New(Config{Providers: []Provider{p}}, keys{}, Options{}); err == nil || strings.Contains(err.Error(), testKey) {
			t.Error(p.BaseURL, err)
		}
	}
}

func TestTimeoutAndCancel(t *testing.T) {
	gone := make(chan struct{}, 4)
	b := setup(t, OpenAI, Options{HeaderTimeout: 100 * time.Millisecond, IdleTimeout: 100 * time.Millisecond}, Model{}, func(w http.ResponseWriter, r *http.Request) {
		x, _ := io.ReadAll(r.Body)
		if strings.Contains(string(x), `"stream":true`) {
			sse(w, `{"choices":[{"delta":{"content":"a"}}]}`)
		}
		<-r.Context().Done()
		gone <- struct{}{}
	})
	wait := func() {
		select {
		case <-gone:
		case <-time.After(3 * time.Second):
			t.Fatal("接続が切れていない")
		}
	}
	if _, _, err := call(t, b, `{}`); err == nil || !strings.Contains(err.Error(), "時間切れ") {
		t.Fatal(err)
	}
	wait()
	if _, _, err := call(t, b, `{"stream":true}`); err == nil || !strings.Contains(err.Error(), "時間切れ") {
		t.Fatal(err)
	}
	wait()
	res, err := b.Do(allow(context.Background()), "c", "/v1/chat/completions", nil, []byte(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	wait()
	b.opt.HeaderTimeout = time.Minute
	ctx, cancel := context.WithTimeout(allow(context.Background()), 50*time.Millisecond)
	defer cancel()
	if _, err := b.Do(ctx, "c", "/v1/chat/completions", nil, []byte(`{}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	wait()
}

func TestNoPermissionNoSend(t *testing.T) {
	b := setup(t, OpenAI, Options{}, Model{}, func(http.ResponseWriter, *http.Request) { t.Error("送ってはいけない") })
	for _, ctx := range []context.Context{context.Background(), WithCaller(context.Background(), Caller{App: "a"})} {
		res, err := b.Do(ctx, "c", "/v1/chat/completions", nil, []byte(`{}`))
		if err != nil || res.StatusCode != 403 {
			t.Fatal(res, err)
		}
	}
}

func TestBudgetConcurrent(t *testing.T) {
	var n atomic.Int32
	g, path := ledger(t, Limits{Monthly: 100_000})
	b := setup(t, OpenAI, Options{Ledger: g, Prices: testPrices("p")}, Model{MaxOutput: 1000}, func(w http.ResponseWriter, r *http.Request) {
		x, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(x), `"max_completion_tokens":1000`) {
			t.Error(string(x))
		}
		n.Add(1)
		time.Sleep(100 * time.Millisecond)
		io.WriteString(w, `{"usage":{"prompt_tokens":10,"completion_tokens":1000}}`)
	})
	var wg sync.WaitGroup
	var refused atomic.Int32
	for range 100 {
		wg.Go(func() {
			res, out, err := call(t, b, `{"messages":[]}`)
			if err != nil {
				t.Error(err)
			} else if res.StatusCode == 402 {
				refused.Add(1)
				if !strings.Contains(out, "上限") {
					t.Error(out)
				}
			}
		})
	}
	wg.Wait()
	all, _, _ := g.Spent("app")
	if all > 100_000 || n.Load() == 0 || refused.Load() == 0 || all != int64(n.Load())*5010 {
		t.Fatal(all, n.Load(), refused.Load())
	}
	g.Close()
	// 書きかけの行と、精算されなかった予約があっても読み直せる。
	g2, err := OpenLedger(path, "USD", Limits{Monthly: 1_000_000, Bundle: 500_000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g2.Reserve("app", "b1", 7, true); err != nil {
		t.Fatal(err)
	}
	g2.Close()
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"op":"sett`)
	f.Close()
	g3, _ := OpenLedger(path, "USD", Limits{Monthly: 1_000_000}, nil)
	defer g3.Close()
	if a, _, _ := g3.Spent("app"); a != all+7 {
		t.Fatal(a, all)
	}
	if _, err := g3.Reserve("app", "", 1, true); err != nil {
		t.Fatal(err)
	}
}

func TestLimitsAndUnknownPrice(t *testing.T) {
	g, _ := ledger(t, Limits{AppMonthly: map[string]int64{"a": 100}, Bundle: 50})
	for _, c := range []struct {
		app, bundle string
		amount      int64
		ok          bool
	}{{"a", "x", 50, true}, {"a", "x", 1, false}, {"a", "y", 50, true}, {"a", "", 1, false}, {"z", "x", 50, true}} {
		_, err := g.Reserve(c.app, c.bundle, c.amount, true)
		if (err == nil) != c.ok {
			t.Error(c, err)
		}
	}
	if _, err := g.Reserve("a", "", 0, false); err == nil {
		t.Error("価格不明は断る")
	}
	b := setup(t, OpenAI, Options{Ledger: g}, Model{}, func(http.ResponseWriter, *http.Request) { t.Error("送ってはいけない") })
	res, _, _ := call(t, b, `{}`)
	if res.StatusCode != 402 {
		t.Error(res.StatusCode)
	}
	free, _ := ledger(t, Limits{})
	b = setup(t, OpenAI, Options{Ledger: free}, Model{}, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
	res, _, _ = call(t, b, `{}`)
	if _, _, u := free.Spent("app"); res.Header.Get("X-Orca-Cost") != "unknown" || u != 1 {
		t.Error(res.Header, u)
	}
}

func TestDefaultPrices(t *testing.T) {
	p, err := DefaultPrices()
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	for _, x := range p {
		if x.Source == "" {
			t.Error(x.Model)
		}
	}
	for _, d := range []time.Time{day, day.AddDate(0, 1, 0)} {
		if _, ok := p.Lookup(Provider{Name: "g", Kind: Gemini}, "gemini-4-neon", d); !ok {
			t.Error(d)
		}
	}
	if _, ok := p.Lookup(Provider{Name: "g", Kind: OpenAI, BaseURL: "https://proxy.example"}, "gpt-6-luna", day); ok {
		t.Error("公式でない口に公式の価格を当てない")
	}
}

func TestRouteNeverLeaks(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	names := []string{"l1", "l2", "c1", "c2", "auto", "none"}
	flip := func() bool { return r.IntN(2) == 0 }
	for i := range 200_000 {
		var cs []Candidate
		for range r.IntN(5) {
			c := Candidate{Model: names[r.IntN(4)], Cloud: flip(), CtxSize: r.IntN(3) * 1000, Images: flip(), Tools: flip(),
				ETA: time.Duration(r.IntN(5)), Quality: r.IntN(3), Runs: r.IntN(6), Fails: r.IntN(6)}
			if flip() {
				v := int64(r.IntN(100))
				c.Cost = &v
			}
			cs = append(cs, c)
		}
		q := RouteRequest{Model: names[r.IntN(6)], AutoApp: flip(), AllowExternal: flip(), PromptTokens: r.IntN(2500),
			NeedImages: flip(), NeedTools: flip(), Policy: []Policy{"", PolicySave, PolicyFast, PolicyQuality}[r.IntN(4)]}
		if r.IntN(3) == 0 {
			q.Pinned = names[r.IntN(4)]
		}
		if flip() {
			v := int64(r.IntN(100))
			q.BudgetLeft = &v
		}
		d := Route(q, cs)
		if d.Reason == "" || !q.AllowExternal && d.Cloud {
			t.Fatal(i, q, cs, d)
		}
		if !d.OK {
			continue
		}
		for _, c := range cs {
			if c.Model == d.Model && c.Cloud && !q.AllowExternal {
				t.Fatal("同名のクラウドがある", i, d)
			}
		}
		auto := IsAuto(q.Model) || q.AutoApp
		if !auto && d.Model != q.Model || auto && q.Pinned != "" && d.Model != q.Pinned {
			t.Fatal("勝手に変えた", i, q, d)
		}
		if d.Cloud && q.BudgetLeft != nil {
			ok := false
			for _, c := range cs {
				ok = ok || c.Model == d.Model && c.Cost != nil && *c.Cost <= *q.BudgetLeft
			}
			if !ok {
				t.Fatal("予算超過", i, q, cs, d)
			}
		}
	}
}

func TestCheckOutput(t *testing.T) {
	for _, c := range []struct {
		o   Output
		bad bool
	}{
		{Output{Content: "  "}, true}, {Output{ToolCalls: 1}, false}, {Output{Content: "a", FinishReason: "length"}, true},
		{Output{Content: "{", WantJSON: true}, true}, {Output{Content: `{"a":1}`, WantJSON: true}, false},
		{Output{Content: strings.Repeat("これは同じ文章です。", 4)}, true},
		{Output{Content: strings.Repeat("そして次の", 20)}, true},
		{Output{Content: "短い回答です。問題ありません。\n" + strings.Repeat("-", 80)}, false},
	} {
		if _, bad := CheckOutput(c.o); bad != c.bad {
			t.Error(c.o)
		}
	}
}
