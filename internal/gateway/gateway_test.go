package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

const usage = `"usage":{"prompt_tokens":7,"completion_tokens":3},"timings":{"cache_n":0,"prompt_n":7,"prompt_ms":10,"predicted_n":3,"predicted_ms":20}`

func delta(d, finish string) string {
	if finish == "" {
		finish = "null"
	} else {
		finish = `"` + finish + `"`
	}
	return `{"choices":[{"index":0,"delta":` + d + `,"finish_reason":` + finish + `}]}`
}

func sse(events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		for _, e := range events {
			io.WriteString(w, "data: "+e+"\n\n")
			w.(http.Flusher).Flush()
		}
	}
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

var okStream = sse(delta(`{"content":"こん"}`, ""), delta(`{"content":"🐳"}`, ""), delta(`{}`, "stop"), `{"choices":[],`+usage+`}`, "[DONE]")

const chatReq = `{"model":"qwen","messages":[{"role":"user","content":"やあ"}]`

func lines(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("JSONでない行 %q", l)
		}
		out = append(out, m)
	}
	return out
}

func has(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q がない: %s", p, s)
		}
	}
}

func TestOpenAIPassthrough(t *testing.T) {
	resp := `{"choices":[{"message":{"role":"assistant","content":null,"reasoning_content":"考","tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":"{}"}}]},"logprobs":{"content":[]}}],"unknown_field":{"絵":"🐳"},` + usage + `}`
	v := newEnv(t, Options{}, reply(200, resp))
	req := `{"model":"qwen:latest", "x_unknown":[1,2], "tools":[{"type":"function"}], "messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`
	code, body, h := v.do("POST", "/v1/chat/completions", req, "User-Agent", "my-app/1.2 (Windows)", "X-Orca-Bundle", "%E7%AB%A0", "X-Orca-Priority", "background", "X-Orca-Bundle-Total", "9")
	if code != 200 || body != resp || string(v.last().body) != req {
		t.Fatalf("%d %s / %s", code, body, v.last().body)
	}
	if h.Get("Access-Control-Allow-Origin") != "" {
		t.Error("CORS")
	}
	r := v.e.reqs[0]
	if r.App != "my-app" || r.BundleKey != "章" || r.Class == nil || *r.Class != sched.Background || r.BundleTotal != 9 || r.Model != "qwen" {
		t.Errorf("%+v", r)
	}
	if j := v.e.job("j1"); j.res.PromptTokens != 7 || j.res.OutputTokens != 3 || j.res.GenerateTime != 20*time.Millisecond {
		t.Errorf("%+v", j.res)
	}
}

func TestStreamingOneByOne(t *testing.T) {
	next := make(chan struct{})
	v := newEnv(t, Options{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, s := range []string{"一", "二"} {
			// 文字の途中で区切って届けても壊れないこと
			e := "data: " + delta(`{"content":"`+s+`🐳"}`, "") + "\n\n"
			i := strings.Index(e, "🐳") + 1
			io.WriteString(w, e[:i])
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
			io.WriteString(w, e[i:])
			w.(http.Flusher).Flush()
			<-next
		}
		io.WriteString(w, "data: [DONE]\n\n")
	})
	for _, path := range []string{"/v1/chat/completions", "/api/chat"} {
		res := v.send("POST", path, chatReq+`,"stream":true}`)
		br := bufio.NewReader(res.Body)
		for _, s := range []string{"一🐳", "二🐳"} {
			l, err := br.ReadString('\n')
			for err == nil && strings.TrimSpace(l) == "" {
				l, err = br.ReadString('\n')
			}
			if err != nil || !strings.Contains(l, s) {
				t.Fatal(path, l, err)
			}
			next <- struct{}{} // 次を出す前に受け取れている
		}
		rest, _ := io.ReadAll(br)
		if path == "/api/chat" {
			has(t, string(rest), `"done":true`)
		} else {
			has(t, string(rest), "[DONE]")
		}
	}
}

func TestOllamaChatConversion(t *testing.T) {
	tc := func(args string) string { return delta(`{"tool_calls":[{"index":0,"function":{`+args+`}}]}`, "") }
	v := newEnv(t, Options{}, sse(delta(`{"role":"assistant","content":null}`, ""), delta(`{"reasoning_content":"考え"}`, ""), delta(`{"content":"答"}`, ""),
		tc(`"name":"get","arguments":"{\"city\":"`), tc(`"arguments":"\"東京\"}"`), delta(`{}`, "tool_calls"), `{"choices":[],`+usage+`}`, "[DONE]"))
	req := `{"model":"qwen","think":true,"format":{"type":"object"},"keep_alive":"5m","tools":[{"type":"function","function":{"name":"get"}}],
	"options":{"num_predict":5,"temperature":0.1,"top_k":3,"seed":1,"stop":["x"],"num_ctx":100},
	"messages":[{"role":"user","content":"見て","images":["iVBORw0KGgo="]},
	{"role":"assistant","content":"","thinking":"t","tool_calls":[{"function":{"name":"get","arguments":{"city":"京都"}}}]},
	{"role":"tool","tool_name":"get","content":"晴れ"}]`
	for _, stream := range []string{"true", "false"} {
		code, body, h := v.do("POST", "/api/chat", req+`,"stream":`+stream+`}`)
		if code != 200 {
			t.Fatal(code, body)
		}
		has(t, body, `"thinking":"考え"`, `"content":"答"`, `"arguments":{"city":"東京"}`, `"done":true`, `"done_reason":"stop"`,
			`"prompt_eval_count":7`, `"eval_count":3`, `"eval_duration":20000000`)
		if got := len(lines(t, body)); (stream == "false") != (got == 1) {
			t.Error("行数", got)
		}
		has(t, h.Get("X-Orca-Warning"), "keep_alive", "options.num_ctx")
	}
	up := string(v.last().body)
	has(t, up, `"enable_thinking":true`, `"json_schema"`, `"max_tokens":5`, `"top_k":3`, `"seed":1`, `"stop":["x"]`, `data:image/png;base64,iVBORw0KGgo=`,
		`"reasoning_content":"t"`, `"arguments":"{\"city\":\"京都\"}"`, `"tool_call_id":"call_1"`, `"stream":true`, `"include_usage":true`)
}

func TestOllamaGenerate(t *testing.T) {
	v := newEnv(t, Options{}, okStream)
	code, body, _ := v.do("POST", "/api/generate", `{"model":"qwen:latest","prompt":"p","system":"s","format":"json","stream":false}`)
	if code != 200 {
		t.Fatal(code, body)
	}
	has(t, body, `"response":"こん🐳"`, `"model":"qwen:latest"`, `"done":true`)
	has(t, string(v.last().body), `"role":"system"`, `"json_object"`)

	v.llm = sse(`{"content":"x","stop":false}`, `{"content":"","stop":true,"stop_type":"limit","timings":{"predicted_n":1}}`)
	_, body, _ = v.do("POST", "/api/generate", `{"model":"qwen","prompt":"p","raw":true,"options":{"num_predict":1}}`)
	has(t, body, `"response":"x"`, `"done_reason":"length"`)
	if u := v.last(); u.path != "/completion" {
		t.Error(u.path)
	} else {
		has(t, string(u.body), `"n_predict":1`)
	}
	v.do("POST", "/api/generate", `{"model":"qwen","prompt":"a","suffix":"b"}`)
	if v.last().path != "/infill" {
		t.Error(v.last().path)
	}
	code, body, _ = v.do("POST", "/api/generate", `{"model":"qwen"}`)
	if code != 200 {
		t.Fatal(code)
	}
	has(t, body, `"done_reason":"load"`)
	for _, bad := range []string{`{"model":"qwen","prompt":"p","template":"t"}`, `{"model":"qwen","prompt":"p","think":"x"}`, `{"model":"qwen","prompt":"p","images":["!!"]}`, `{"model":"qwen","prompt":1}`} {
		if code, body, _ := v.do("POST", "/api/generate", bad); code != 400 || !strings.HasPrefix(body, `{"error":"`) {
			t.Error(bad, code, body)
		}
	}
}

func TestInfoEndpoints(t *testing.T) {
	v := newEnv(t, Options{Capabilities: func(string) []string { return []string{"tools"} }}, okStream)
	for _, c := range []struct{ method, path, body, want string }{
		{"GET", "/", "", "Ollama is running"},
		{"GET", "/api/version", "", `"version"`},
		{"GET", "/api/tags", "", `"name":"qwen:latest"`},
		{"GET", "/api/ps", "", `"size_vram":104857600`},
		{"POST", "/api/show", `{"model":"qwen:latest"}`, `"capabilities":["completion","tools"]`},
		{"GET", "/v1/models", "", `"id":"gemma:2b"`},
	} {
		code, body, _ := v.do(c.method, c.path, c.body)
		if code != 200 || !strings.Contains(body, c.want) {
			t.Error(c.path, code, body)
		}
	}
	if code, _, _ := v.do("HEAD", "/", ""); code != 200 {
		t.Error("HEAD", code)
	}
}

func TestErrorsAndSecurity(t *testing.T) {
	v := newEnv(t, Options{MaxBodyBytes: 200}, reply(400, `{"error":{"code":400,"message":"長すぎます"}}`))
	check := func(path, body string, want int, part string, header ...string) {
		t.Helper()
		code, got, _ := v.do("POST", path, body, header...)
		if code != want || !strings.Contains(got, part) {
			t.Error(path, code, got)
		}
	}
	oa, ol := "/v1/chat/completions", "/api/chat"
	check(oa, `{`, 400, `"error":{`)
	check(ol, `{`, 400, `{"error":"`)
	check(oa, strings.Repeat(" ", 300), 413, "大きすぎ")
	check(oa, `{"model":"none"}`, 404, "qwen, gemma:2b")
	check(ol, `{"model":"none"}`, 404, "qwen")
	check(oa, chatReq+`}`, 400, "長すぎます")
	check(oa, chatReq+`,"stream":true}`, 400, "長すぎます")
	check(ol, chatReq+`}`, 400, `{"error":"長すぎます"}`)
	check(oa, chatReq+`}`, 400, "urgent", "X-Orca-Priority", "urgent")
	check(oa, chatReq+`}`, 400, "X-Orca-Bundle-Total", "X-Orca-Bundle-Total", "-1")
	check(ol, chatReq+`}`, 400, "X-Orca-App", "X-Orca-App", "%zz")
	check(oa, chatReq+`}`, 403, "ホスト", "Host", "evil.example:80")
	check(oa, chatReq+`}`, 403, "別のサイト", "Origin", "https://evil.example")
	check(oa, chatReq+`}`, 403, "別のサイト", "Origin", "null")
	check(oa, chatReq+`}`, 400, "長すぎます", "Origin", "http://localhost:3000", "Host", "[::1]:1", "Content-Type", "application/json")
	check(oa, chatReq+`}`, 415, "application/json", "Origin", "http://localhost:3000", "Content-Type", "text/plain")
	check(oa, chatReq+`}`, 400, "長すぎます", "Content-Type", "application/x-www-form-urlencoded") // curl -d の既定

	v.e.loadErr = &core.EngineError{Reason: "起動に失敗しました"}
	check(oa, chatReq+`}`, 502, "起動に失敗")
	check(ol, chatReq+`}`, 502, "起動に失敗")
	v.e.loadErr = core.ErrClosed
	check(oa, chatReq+`}`, 503, "終了処理中")
	v.e.loadErr = nil

	// 途中で切れた応答は正常終了に見せない
	v.llm = sse(delta(`{"content":"a"}`, ""))
	for _, p := range []string{oa, ol} {
		_, body, _ := v.do("POST", p, chatReq+`,"stream":true}`)
		has(t, body, "途中で切れました")
		if strings.Contains(body, "[DONE]") || strings.Contains(body, `"done":true`) {
			t.Error(body)
		}
	}
}

// 維持信号の後でも割り込みとやり直しができ、前回の途中結果が混ざらない。
func TestHeartbeatPreemptRetry(t *testing.T) {
	for _, c := range []struct{ path, stream, beat string }{
		{"/v1/chat/completions", "true", ": keep-alive"},
		{"/api/chat", "true", `"content":""`},
		{"/api/chat", "false", ""},
	} {
		var n atomic.Int32
		release := make(chan struct{})
		v := newEnv(t, Options{Heartbeat: 20 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				if c.stream == "false" {
					// 途中まで受け取っても、まだアプリへは何も返していない
					sse(delta(`{"content":"捨てる"}`, ""))(w, r)
				}
				<-r.Context().Done()
				return
			}
			<-release
			okStream(w, r)
		})
		go func() {
			waitFor(t, func() bool { return n.Load() == 1 })
			time.Sleep(60 * time.Millisecond)
			if !v.e.preempt("j1") {
				t.Error("割り込めない", c)
			}
			time.Sleep(60 * time.Millisecond)
			close(release)
		}()
		code, body, _ := v.do("POST", c.path, chatReq+`,"stream":`+c.stream+`}`)
		if code != 200 || n.Load() != 2 || strings.Contains(body, "捨てる") {
			t.Fatal(c, code, n.Load(), body)
		}
		has(t, body, "こん", c.beat)
	}
}

func TestHeartbeatThenFailure(t *testing.T) {
	v := newEnv(t, Options{Heartbeat: 10 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		reply(500, `{"error":{"message":"壊れました"}}`)(w, r)
	})
	for path, want := range map[string]string{"/v1/chat/completions": `data: {"error":`, "/api/chat": `{"error":"壊れました"}`} {
		code, body, _ := v.do("POST", path, chatReq+`,"stream":true}`)
		if code != 200 || strings.Contains(body, "[DONE]") {
			t.Fatal(code, body)
		}
		has(t, body, want, "壊れました")
	}
}

func TestDisconnect(t *testing.T) {
	for _, running := range []bool{false, true} {
		started := make(chan struct{}, 1)
		stopped := make(chan struct{})
		v := newEnv(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-r.Context().Done()
			close(stopped)
		})
		if !running {
			v.e.gate = make(chan struct{})
		}
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "POST", v.url+"/api/chat", strings.NewReader(chatReq+`,"stream":false}`))
		go http.DefaultClient.Do(req)
		waitFor(t, func() bool { return v.e.job("j1") != nil })
		if running {
			<-started
		}
		cancel()
		j := v.e.job("j1")
		<-j.done
		if j.err != core.ErrCancelled {
			t.Error(j.err)
		}
		if running {
			<-stopped
		}
	}
}

func TestOrcaAPI(t *testing.T) {
	var clock atomic.Int64
	base := time.Now()
	resp := `{"choices":[],` + usage + `}`
	v := newEnv(t, Options{Now: func() time.Time { return base.Add(time.Duration(clock.Load())) }}, reply(200, resp))
	gate := make(chan struct{})
	v.e.gate = gate
	submit := `{"app":"orca-novel","bundle":{"id":"ch3","label":"第3章","total":120},"priority":"background","request":{"model":"qwen","messages":[]}}`
	code, body, _ := v.do("POST", "/orca/v1/jobs", submit)
	if code != 202 {
		t.Fatal(code, body)
	}
	sid := bundleID("orca-novel", "qwen", "ch3")
	has(t, body, `"id":"o-`, `"bundleId":"`+sid, `"state":`, `"persistent":false`)
	id := func(body string) string {
		var v struct {
			ID string `json:"id"`
		}
		json.Unmarshal([]byte(body), &v)
		return v.ID
	}
	j1 := id(body)
	if r := v.e.reqs[0]; r.App != "orca-novel" || r.BundleKey != "ch3" || r.BundleLabel != "第3章" || r.BundleTotal != 120 || *r.Class != sched.Background {
		t.Errorf("%+v", r)
	}
	get := func(path string, want int, parts ...string) {
		t.Helper()
		code, body, _ := v.do("GET", path, "")
		if code != want {
			t.Error(path, code, body)
		}
		has(t, body, parts...)
	}
	get("/orca/v1/jobs/"+j1+"/result", 409)
	get("/orca/v1/jobs/"+j1, 200, `"outputTokens":0`)
	get("/orca/v1/bundles/"+sid, 200, `"remaining":4`)
	get("/orca/v1/bundles/ch3", 200, `"id":"b1"`)
	get("/orca/v1/bundles/b1", 200)
	get("/orca/v1/bundles/none", 404)
	get("/orca/v1/jobs/none", 404)
	close(gate)
	done := func(id, state string) {
		waitFor(t, func() bool {
			_, b, _ := v.do("GET", "/orca/v1/jobs/"+id, "")
			return strings.Contains(b, state)
		})
	}
	done(j1, `"done"`)
	get("/orca/v1/jobs/"+j1+"/result", 200, resp)

	v.e.gate = make(chan struct{})
	_, body, _ = v.do("POST", "/orca/v1/jobs", submit)
	j2 := id(body)
	get("/orca/v1/jobs/"+j2, 200, `"waiting"`, "空きを待っています")
	_, body, _ = v.do("DELETE", "/orca/v1/jobs/"+j2, "")
	has(t, body, `"cancelled"`)
	get("/orca/v1/jobs/"+j2+"/result", 410)

	v.e.gate = nil
	v.llm = reply(500, `{"error":{"message":"落ちました"}}`)
	_, body, _ = v.do("POST", "/orca/v1/jobs", submit)
	j3 := id(body)
	done(j3, `"failed"`)
	get("/orca/v1/jobs/"+j3+"/result", 502, "落ちました")
	// 失敗した仕事の再実行
	if code, got, _ := v.do("POST", "/orca/v1/jobs/"+j1+"/retry", ""); code != 409 {
		t.Error(code, got)
	}
	v.llm = reply(200, resp)
	if code, got, _ := v.do("POST", "/orca/v1/jobs/"+j3+"/retry", ""); code != 202 {
		t.Fatal(code, got)
	}
	done(j3, `"done"`)
	get("/orca/v1/jobs/"+j3+"/result", 200, resp)

	for body, want := range map[string]int{
		`{"request":{"model":"qwen","stream":true}}`:    400,
		`{"priority":"urgent","request":{"model":"q"}}`: 400,
		`{}`:                         400,
		`{"request":{"model":"no"}}`: 404,
	} {
		if code, got, _ := v.do("POST", "/orca/v1/jobs", body); code != want {
			t.Error(body, code, got)
		}
	}

	// 件数の上限と期限
	last := ""
	for range resultMax {
		_, body, _ = v.do("POST", "/orca/v1/jobs", submit)
		last = id(body)
	}
	done(last, `"done"`)
	waitFor(t, func() bool {
		c, _, _ := v.do("GET", "/orca/v1/jobs/"+j1, "")
		d, _, _ := v.do("GET", "/orca/v1/jobs/"+j2, "")
		return c == 404 && d == 404
	})
	clock.Store(int64(resultTTL))
	get("/orca/v1/jobs/"+last, 404)
}

func TestEmbeddings(t *testing.T) {
	resp := `{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":4}}`
	v := newEnv(t, Options{}, reply(200, resp))
	oa := `{"model":"qwen","input":["あ","い"],"encoding_format":"float"}`
	code, body, _ := v.do("POST", "/v1/embeddings", oa)
	if code != 200 || body != resp || string(v.last().body) != oa || v.last().path != "/v1/embeddings" {
		t.Fatal(code, body)
	}
	if r := v.e.reqs[0]; r.PromptTokens != 2 || r.Class != nil || v.e.job("j1").res.PromptTokens != 4 {
		t.Errorf("%+v", r)
	}
	_, body, h := v.do("POST", "/api/embed", `{"model":"qwen","input":["a","b"],"truncate":true,"keep_alive":1,"options":{"num_ctx":1}}`)
	has(t, body, `"embeddings":[[1,0],[0,1]]`, `"prompt_eval_count":4`)
	has(t, h.Get("X-Orca-Warning"), "truncate", "keep_alive", "options.num_ctx")
	_, body, _ = v.do("POST", "/api/embeddings", `{"model":"qwen","prompt":"a"}`)
	has(t, body, `"embedding":[1,0]`)
	for _, c := range [][2]string{{"/api/embed", `{"model":"qwen","input":"a","dimensions":8}`}, {"/api/embed", `{"model":"qwen"}`}} {
		if code, body, _ := v.do("POST", c[0], c[1]); code != 400 {
			t.Error(c, code, body)
		}
	}
	v.llm = reply(501, `{"error":{"message":"このモデルはベクトル化できません"}}`)
	for _, p := range []string{"/v1/embeddings", "/api/embed"} {
		code, body, _ := v.do("POST", p, `{"model":"qwen","input":"a"}`)
		if code != 501 {
			t.Error(p, code)
		}
		has(t, body, "ベクトル化できません")
	}
}

func TestAliases(t *testing.T) {
	v := newEnv(t, Options{DefaultModel: "main", Aliases: map[string]string{"main": "qwen", "broken": "nothing", "qwen": "gemma:2b"}}, okStream)
	v.llm = reply(200, `{}`)
	for in, want := range map[string]string{
		`{"model":"main", "id_slot": 3,"cache_prompt":true,"messages":[],"t":1.50}`: `{"model":"qwen","cache_prompt":true,"messages":[],"t":1.50}`,
		`{"model":"","messages":[]}`:                       `{"model":"qwen","messages":[]}`,
		`{"model":"qwen","messages":[], "x":0}`:            `{"model":"qwen","messages":[], "x":0}`,
		`{"messages":[{"content":"id_slot"}],"id_slot":0}`: `{"messages":[{"content":"id_slot"}]}`,
	} {
		code, body, h := v.do("POST", "/v1/chat/completions", in)
		if code != 200 || string(v.last().body) != want {
			t.Errorf("%d %s: %s", code, body, v.last().body)
		}
		if strings.Contains(in, "id_slot\":") || strings.Contains(in, `"id_slot": `) {
			has(t, h.Get("X-Orca-Warning"), "id_slot")
		}
		if aliased := !strings.Contains(in, `"model":"qwen"`); aliased != (h.Get("X-Orca-Model") == "qwen") {
			t.Error(in, h.Get("X-Orca-Model"))
		}
	}
	for _, name := range []string{"broken", "unknown"} {
		if code, _, _ := v.do("POST", "/v1/chat/completions", `{"model":"`+name+`"}`); code != 404 {
			t.Error(name, code)
		}
	}
	_, body, _ := v.do("GET", "/v1/models", "")
	has(t, body, `"alias_of":"qwen","created":0,"id":"main"`)
	if strings.Contains(body, "broken") || strings.Count(body, `"id":"qwen"`) != 1 {
		t.Error(body)
	}
	_, body, _ = v.do("GET", "/api/tags", "")
	has(t, body, `"name":"main:latest"`, `"parent_model":"qwen:latest"`)
}

// getBackend は本物と同じく、本文が nil なら GET で送る。
type getBackend struct{ fakeBackend }

func (b getBackend) Do(ctx context.Context, model, path string, h http.Header, body []byte) (*http.Response, error) {
	if body != nil {
		return b.fakeBackend.Do(ctx, model, path, h, body)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", b.url+path, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

func TestAuxAndGPU(t *testing.T) {
	v := newEnv(t, Options{Version: "1.2.3"}, reply(200, `{}`))
	v.e.models = append(v.e.models, core.ModelInfo{Spec: sched.ModelSpec{Name: "@gpu"}, State: core.ModelReady})
	for _, p := range []string{"/v1/models", "/api/tags", "/api/ps"} {
		if _, body, _ := v.do("GET", p, ""); strings.Contains(body, "@gpu") {
			t.Error(p, body)
		}
	}
	if code, body, _ := v.do("POST", "/v1/chat/completions", `{"model":"@gpu"}`); code != 404 || strings.Contains(body, ", @gpu") {
		t.Error(code, body)
	}
	_, body, _ := v.do("GET", "/health", "")
	has(t, body, `{"status":"ok"}`)
	_, body, _ = v.do("GET", "/orca/v1/info", "")
	has(t, body, `"name":"orcaport"`, `"version":"1.2.3"`, `"apiVersion":1`)
	// Backend なしでは上流に問い合わせない
	if code, _, _ := v.do("POST", "/tokenize", `{"model":"qwen","content":"a"}`); code != 503 {
		t.Error(code)
	}
	for _, p := range []string{"low", "high"} {
		v.do("POST", "/v1/chat/completions", `{"model":"qwen"}`, "X-Orca-Priority", p)
	}
	if *v.e.reqs[0].Class != sched.Background || *v.e.reqs[1].Class != sched.Interactive {
		t.Error("旧い優先度")
	}

	w := newEnv(t, Options{}, nil)
	w.llm = func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tokenize" {
			reply(200, `{"tokens":[1]}`)(rw, r)
			return
		}
		reply(200, `{"default_generation_settings":{"n_ctx":2048,"prompt":"秘密"},"total_slots":2,"model_path":"C:/秘密","chat_template":"T"}`)(rw, r)
	}
	gw := httptest.NewServer(New(w.e, Options{Backend: getBackend{w.e.be.(fakeBackend)}}))
	defer gw.Close()
	w.url = gw.URL
	_, body, _ = w.do("GET", "/props?model=qwen", "")
	has(t, body, `"n_ctx":2048`, `"total_slots":2`, `"loaded":true`, `"chat_template":"T"`)
	if strings.Contains(body, "秘密") {
		t.Error(body)
	}
	_, body, _ = w.do("POST", "/tokenize", `{"model":"qwen","content":"a"}`)
	has(t, body, `{"tokens":[1]}`)
	_, body, _ = w.do("GET", "/props?model=gemma:2b", "")
	has(t, body, `"loaded":false`)
	if code, _, _ := w.do("POST", "/tokenize", `{"model":"gemma:2b"}`); code != 503 {
		t.Error(code)
	}
	if len(w.e.reqs) != 0 {
		t.Error("順番待ちを通っている")
	}
}
