package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/rpac"
	"orcaport/internal/sched"
)

type policies struct {
	mu sync.Mutex
	m  map[string]AppPolicy
}

func (p *policies) App(app, _ string) AppPolicy {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.m[app]
}

func (p *policies) set(app string, v AppPolicy) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.m[app] = v
}

type sent struct {
	model  string
	caller cloud.Caller
	ok     bool
	body   string
}

var mark = regexp.MustCompile(`MARK:([a-z0-9]+)`)

// splitBackend は "cloud" で始まるモデルを外部とみなし、届いた要求をすべて記録する。
type splitBackend struct {
	core.Backend
	url  string
	mu   sync.Mutex
	sent []sent
	// local はローカルの返事の本文を決める。
	local func(body string) string
	// block が nil でなければ、要約の依頼は閉じるか取り消されるまで返さない。
	block   chan struct{}
	blocked chan struct{}
}

func (b *splitBackend) Load(context.Context, string) (time.Duration, error) { return 0, nil }
func (b *splitBackend) Unload(context.Context, string) error                { return nil }
func (b *splitBackend) Events() <-chan core.Event                           { return nil }
func (b *splitBackend) Close() error                                        { return nil }
func (b *splitBackend) Models() []core.ModelInfo                            { return splitModels(4000) }

func splitModels(ctxSize int) []core.ModelInfo {
	return []core.ModelInfo{
		{Spec: sched.ModelSpec{Name: "local", Slots: 1, VRAMMB: 100}, CtxSize: ctxSize, State: core.ModelReady},
		{Spec: sched.ModelSpec{Name: "cloudm", Slots: 4, Remote: true}, CtxSize: 100000, State: core.ModelReady},
	}
}

// rpac の依頼は < が \u003c で書かれる。
func isSummary(body string) bool { return strings.Contains(body, `\u003cconversation\u003e`) }

func (b *splitBackend) Do(ctx context.Context, model, path string, h http.Header, body []byte) (*http.Response, error) {
	summary := isSummary(string(body))
	if summary && b.block != nil {
		select {
		case b.blocked <- struct{}{}:
		default:
		}
		select {
		case <-b.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	text := "返事"
	cloudSide := strings.HasPrefix(model, "cloud")
	if cloudSide {
		// 呼び出し元の ctx の値(WithCaller)を読み取るため、本物と同じ口で確かめる。
		c, ok := callerOf(ctx)
		b.mu.Lock()
		b.sent = append(b.sent, sent{model, c, ok, string(body)})
		b.mu.Unlock()
		text = "クラウドの返事"
	} else if b.local != nil {
		text = b.local(string(body))
	}
	if summary {
		text = mark.FindString(string(body)) + " の要約"
		// 思考を切るのは手元のモデルだけ。クラウドは知らない項目を断ることがある。
		if strings.Contains(string(body), `"enable_thinking":false`) == cloudSide {
			text = ""
		}
	}
	var f struct {
		Stream bool `json:"stream"`
	}
	json.Unmarshal(body, &f)
	res := &http.Response{StatusCode: 200, Header: http.Header{}}
	if f.Stream {
		content := ""
		if text != "" {
			content = "data: " + delta(`{"content":`+string(encode(text))+`}`, "") + "\n\n"
		}
		res.Header.Set("Content-Type", "text/event-stream")
		res.Body = io.NopCloser(strings.NewReader("data: " + delta(`{"role":"assistant"}`, "") + "\n\n" + content + "data: " + delta(`{}`, "stop") + "\n\ndata: [DONE]\n\n"))
		return res, nil
	}
	res.Header.Set("Content-Type", "application/json")
	res.Body = io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":` + string(encode(text)) + `},"finish_reason":"stop"}],"data":[{"index":0,"embedding":[1]}]}`))
	return res, nil
}

// callerOf は ctx の依頼元を、本物の cloud.Backend と同じ判定で読む。
// cloud は ctx の中身を公開しないので、外へ出ない接続先を通して費用の通知から取り出す。
func callerOf(ctx context.Context) (cloud.Caller, bool) {
	probe, err := cloud.New(cloud.Config{
		Providers: []cloud.Provider{{Name: "p", Kind: cloud.Compatible, BaseURL: "https://probe.invalid/v1", NoKey: true}},
		Models:    []cloud.Model{{Name: "m", Provider: "p", Upstream: "m"}},
	}, nil, cloud.Options{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})})
	if err != nil {
		return cloud.Caller{}, false
	}
	defer probe.Close()
	var usage cloud.UsageReport
	res, err := probe.Do(cloud.WithUsageSink(ctx, func(r cloud.UsageReport) { usage = r }), "m", chatPath, nil, []byte(`{"messages":[]}`))
	if err != nil || res.StatusCode != 200 {
		return cloud.Caller{}, false
	}
	return cloud.Caller{App: usage.App, Bundle: usage.Bundle, AllowExternal: true}, true
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type rig struct {
	*env
	g  *Gateway
	be *splitBackend
	p  *policies
}

func newRig(t *testing.T, e core.Engine, be *splitBackend, opts Options) *rig {
	p := &policies{m: map[string]AppPolicy{}}
	if opts.Policy == nil {
		opts.Policy = p
	}
	opts.Backend = be
	v := &env{t: t}
	var fe *fakeEngine
	if e == nil {
		fe = &fakeEngine{be: be, jobs: map[string]*fakeJob{}, models: splitModels(4000)}
		e, v.e = fe, fe
	}
	g := New(e, opts)
	srv := httptest.NewServer(g)
	v.url = srv.URL
	t.Cleanup(func() { srv.Close(); g.Close() })
	return &rig{v, g, be, p}
}

func (b *splitBackend) cloudCalls() []sent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]sent(nil), b.sent...)
}

func chat(model, app string, stream bool) string {
	return fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"user","content":"MARK:%s やあ"}]}`, model, stream, app)
}

func history(model, app string, turns int) string {
	var msgs []string
	for i := range turns {
		msgs = append(msgs, fmt.Sprintf(`{"role":"user","content":"MARK:%s 質問%d %s"}`, app, i, strings.Repeat("あ", 150)),
			fmt.Sprintf(`{"role":"assistant","content":"MARK:%s 回答%d %s"}`, app, i, strings.Repeat("い", 150)))
	}
	msgs = append(msgs, fmt.Sprintf(`{"role":"user","content":"MARK:%s 次は"}`, app))
	return fmt.Sprintf(`{"model":%q,"messages":[%s]}`, model, strings.Join(msgs, ","))
}

// 許可の無い依頼は、どの経路でも外部へ出ない。
func TestNeverExternalWithoutPermission(t *testing.T) {
	be := &splitBackend{local: func(body string) string {
		if len(body)%2 == 0 {
			return "" // 格上げの対象
		}
		return "返事"
	}}
	rg := newRig(t, nil, be, Options{RPAC: &rpac.Options{}, SummaryModel: "cloudm", Samples: 3,
		Capabilities: func(string) []string { return []string{"tools"} }})
	apps := []string{"yes1", "yes2", "no1", "no2", "no3"}
	for i, a := range apps {
		v := AppPolicy{AllowExternal: strings.HasPrefix(a, "yes"), AutoRoute: i%2 == 0, RPAC: true, Batch: true}
		if i == 1 || i == 3 {
			v.Prefer = cloud.PolicyQuality
		}
		rg.p.set(a, v)
	}
	models := []string{"cloudm", "local", "auto", "auto-quality", "auto-fast", "auto-saving", ""}
	paths := []string{"chat", "history", "ollama", "generate", "infill", "load", "embed", "oembed", "job", "props", "tokenize"}
	seed := uint64(time.Now().UnixNano())
	t.Log("seed", seed)
	rnd := rand.New(rand.NewPCG(seed, 1))
	var jobs []string
	for range 900 {
		app, model := apps[rnd.IntN(len(apps))], models[rnd.IntN(len(models))]
		stream := rnd.IntN(2) == 0
		h := []string{"X-Orca-App", app}
		if rnd.IntN(3) == 0 {
			h = append(h, "X-Orca-Bundle", fmt.Sprint("b", rnd.IntN(4)))
		}
		var method, path, body = "POST", "", ""
		switch paths[rnd.IntN(len(paths))] {
		case "chat":
			path, body = chatPath, chat(model, app, stream)
		case "history":
			path, body = chatPath, history(model, app, 3+rnd.IntN(12))
		case "ollama":
			path, body = "/api/chat", chat(model, app, stream)
		case "generate":
			path, body = "/api/generate", fmt.Sprintf(`{"model":%q,"prompt":"MARK:%s x","stream":%v}`, model, app, stream)
		case "infill":
			path, body = "/api/generate", fmt.Sprintf(`{"model":%q,"prompt":"MARK:%s x","suffix":"y"}`, model, app)
		case "load":
			path, body = "/api/generate", fmt.Sprintf(`{"model":%q}`, model)
		case "embed":
			path, body = "/v1/embeddings", fmt.Sprintf(`{"model":%q,"input":"MARK:%s x"}`, model, app)
		case "oembed":
			path, body = "/api/embed", fmt.Sprintf(`{"model":%q,"input":"MARK:%s x"}`, model, app)
		case "job":
			path, body = "/orca/v1/jobs", fmt.Sprintf(`{"priority":"background","request":%s}`, chat(model, app, false))
		case "props":
			method, path = "GET", "/props?model="+url.QueryEscape(model)
		case "tokenize":
			path, body = "/tokenize", fmt.Sprintf(`{"model":%q,"content":"MARK:%s x"}`, model, app)
		}
		code, got, _ := rg.do(method, path, body, h...)
		if code == 202 {
			var v struct{ ID string }
			json.Unmarshal([]byte(got), &v)
			jobs = append(jobs, v.ID)
		}
	}
	// 乱数だけでは要約まで届かない回があるので、全アプリで長い会話を1回ずつ送る。
	for _, app := range apps {
		rg.do("POST", "/api/chat", history("local", app, 12), "X-Orca-App", app, "X-Orca-Bundle", "long")
		rg.g.RPAC().Wait()
	}
	waitFor(t, func() bool {
		for _, id := range jobs {
			if j, ok := rg.g.orca.st.Get(id); ok && !j.State.Finished() {
				return false
			}
		}
		return true
	})
	rg.g.RPAC().Wait()
	// お試し比較。控えた束の持ち主に許可がなければ用意できない。
	if tr, err := rg.g.NewTrial("b1", "cloudm", 3); err == nil {
		if err := tr.Approve(); err == nil {
			<-tr.Done()
		}
		tr.Choose(true)
	}
	calls := be.cloudCalls()
	summaries, chats := 0, 0
	for _, c := range calls {
		m := mark.FindStringSubmatch(c.body)
		if m == nil || !strings.HasPrefix(m[1], "yes") || !c.ok || !strings.HasPrefix(c.caller.App, "yes") {
			t.Fatalf("許可の無い依頼が外へ出た: %+v", c)
		}
		if isSummary(c.body) {
			summaries++
		} else {
			chats++
		}
	}
	if chats == 0 || summaries == 0 {
		t.Fatalf("確かめになっていない: chat=%d summary=%d", chats, summaries)
	}
}

func TestNilPolicyAllowsNothing(t *testing.T) {
	be := &splitBackend{local: func(string) string { return "" }}
	fe := &fakeEngine{be: be, jobs: map[string]*fakeJob{}, models: splitModels(4000)}
	g := New(fe, Options{})
	srv := httptest.NewServer(g)
	defer srv.Close()
	v := &env{t: t, url: srv.URL}
	for _, m := range []string{"cloudm", "auto", "local"} {
		code, body, _ := v.do("POST", chatPath, chat(m, "a", false))
		if want := map[string]int{"cloudm": 403, "auto": 200, "local": 200}[m]; code != want {
			t.Fatal(m, code, body)
		}
	}
	code, body, _ := v.do("POST", "/api/chat", chat("cloudm", "a", false))
	if code != 403 || !strings.Contains(body, "外部への送信を許可") {
		t.Fatal(code, body)
	}
	if len(be.cloudCalls()) != 0 {
		t.Fatal("外へ出た")
	}
}

func TestRoutePinAndHeaders(t *testing.T) {
	rg := newRig(t, nil, &splitBackend{}, Options{Quality: func(m string) int {
		return map[string]int{"cloudm": 2, "local": 1}[m]
	}})
	rg.p.set("a", AppPolicy{AllowExternal: true})
	code, _, h := rg.do("POST", chatPath, chat("auto-quality", "a", false), "X-Orca-App", "a", "X-Orca-Bundle", "k")
	reason, _ := url.PathUnescape(h.Get("X-Orca-Route"))
	if code != 200 || h.Get("X-Orca-Model") != "cloudm" || !strings.Contains(reason, "品質") {
		t.Fatal(code, h, reason)
	}
	// 同じ束は実行先を変えない。
	_, _, h = rg.do("POST", chatPath, chat("auto-saving", "a", false), "X-Orca-App", "a", "X-Orca-Bundle", "k")
	if h.Get("X-Orca-Model") != "cloudm" {
		t.Fatal(h)
	}
	_, _, h = rg.do("POST", chatPath, chat("auto-saving", "a", false), "X-Orca-App", "a", "X-Orca-Bundle", "other")
	if h.Get("X-Orca-Model") != "local" {
		t.Fatal(h)
	}
	// モデルを指定した依頼は、許可したアプリでなければ変えない。
	_, _, h = rg.do("POST", chatPath, chat("local", "a", false), "X-Orca-App", "a", "X-Orca-Bundle", "k")
	if h.Get("X-Orca-Route") != "" || h.Get("X-Orca-Model") != "" {
		t.Fatal(h)
	}
	if r, ok := rg.g.BundleRoute("b1"); !ok || r.Reason == "" || len(rg.g.Routes()) != 3 {
		t.Fatal(r, rg.g.Routes())
	}
}

func TestEscalation(t *testing.T) {
	be := &splitBackend{local: func(string) string { return "" }}
	rg := newRig(t, nil, be, Options{})
	rg.p.set("a", AppPolicy{AllowExternal: true, AutoRoute: true})
	rg.p.set("plain", AppPolicy{AllowExternal: true})
	// 節約の方針ではローカルを選び、空なのでクラウドでやり直す。
	for _, c := range []struct{ path, body string }{
		{chatPath, chat("auto", "a", false)}, {chatPath, chat("auto", "a", true)},
		{"/api/chat", chat("auto", "a", false)}, {"/api/chat", chat("auto", "a", true)},
	} {
		code, body, h := rg.do("POST", c.path, c.body, "X-Orca-App", "a")
		if code != 200 || !strings.Contains(body, "クラウドの返事") || h.Get("X-Orca-Escalated") != "cloudm" {
			t.Fatal(c, code, body, h)
		}
	}
	// モデル名を指定した依頼と、費用が足りない場合はやり直さない。
	_, _, h := rg.do("POST", chatPath, chat("local", "plain", false), "X-Orca-App", "plain")
	left := int64(10)
	rg.p.set("a", AppPolicy{AllowExternal: true, AutoRoute: true, BudgetLeft: &left})
	_, _, h2 := rg.do("POST", chatPath, chat("auto", "a", false), "X-Orca-App", "a")
	if h.Get("X-Orca-Escalated") != "" || h2.Get("X-Orca-Escalated") != "" || len(be.cloudCalls()) != 4 {
		t.Fatal(h, h2, len(be.cloudCalls()))
	}
	// 受付番号方式。
	rg.p.set("a", AppPolicy{AllowExternal: true, AutoRoute: true})
	_, body, _ := rg.do("POST", "/orca/v1/jobs", `{"app":"a","request":`+chat("auto", "a", false)+`}`, "X-Orca-App", "a")
	var v struct{ ID string }
	json.Unmarshal([]byte(body), &v)
	waitFor(t, func() bool { j, ok := rg.g.orca.st.Get(v.ID); return ok && j.State.Finished() })
	code, body, h := rg.do("GET", "/orca/v1/jobs/"+v.ID+"/result", "")
	if code != 200 || !strings.Contains(body, "クラウドの返事") || h.Get("X-Orca-Escalated") == "" {
		t.Fatal(code, body, h)
	}
}

func TestNoEscalationAfterContent(t *testing.T) {
	be := &splitBackend{local: func(string) string { return strings.Repeat("同じ文の繰り返しです。", 5) }}
	rg := newRig(t, nil, be, Options{})
	rg.p.set("a", AppPolicy{AllowExternal: true, AutoRoute: true})
	for _, path := range []string{chatPath, "/api/chat"} {
		code, body, h := rg.do("POST", path, chat("auto", "a", true), "X-Orca-App", "a")
		if code != 200 || h.Get("X-Orca-Escalated") != "" || !strings.Contains(body, "繰り返し") {
			t.Fatal(code, body, h)
		}
	}
	if len(be.cloudCalls()) != 0 {
		t.Fatal("返した後にやり直した")
	}
}

// 順番待ちの間に許可が取り消されたら送らない。
func TestRevokedWhileWaiting(t *testing.T) {
	be := &splitBackend{}
	rg := newRig(t, nil, be, Options{})
	rg.p.set("a", AppPolicy{AllowExternal: true})
	gate := make(chan struct{})
	rg.e.gate = gate
	done := make(chan int)
	go func() {
		code, _, _ := rg.do("POST", chatPath, chat("cloudm", "a", false), "X-Orca-App", "a")
		done <- code
	}()
	waitFor(t, func() bool { rg.e.mu.Lock(); defer rg.e.mu.Unlock(); return len(rg.e.reqs) == 1 })
	rg.p.set("a", AppPolicy{})
	close(gate)
	if code := <-done; code != 403 || len(be.cloudCalls()) != 0 {
		t.Fatal(code, be.cloudCalls())
	}
}

type fakeBatcher struct {
	Batcher
	mu   sync.Mutex
	jobs []cloud.BatchJob
}

func (f *fakeBatcher) Submit(_ context.Context, j cloud.BatchJob) (cloud.BatchRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, j)
	return cloud.BatchRecord{Key: j.Key, State: cloud.BatchRunning}, nil
}
func (f *fakeBatcher) Refresh(_ context.Context, k string) (cloud.BatchRecord, error) {
	return cloud.BatchRecord{Key: k, State: cloud.BatchEnded}, nil
}
func (f *fakeBatcher) Results(_ context.Context, k string) ([]cloud.BatchResult, error) {
	return []cloud.BatchResult{{ID: k, Status: "succeeded", Body: []byte(`{"batch":true}`)}}, nil
}
func (f *fakeBatcher) Discard(string) error { return nil }

func TestBatch(t *testing.T) {
	be := &splitBackend{}
	fb := &fakeBatcher{}
	rg := newRig(t, nil, be, Options{Batcher: fb, BatchPoll: time.Millisecond})
	rg.p.set("a", AppPolicy{AllowExternal: true, Batch: true})
	run := func(priority string) string {
		_, body, _ := rg.do("POST", "/orca/v1/jobs", `{"priority":"`+priority+`","request":`+chat("cloudm", "a", false)+`}`, "X-Orca-App", "a")
		var v struct{ ID string }
		json.Unmarshal([]byte(body), &v)
		waitFor(t, func() bool { j, ok := rg.g.orca.st.Get(v.ID); return ok && j.State.Finished() })
		_, out, _ := rg.do("GET", "/orca/v1/jobs/"+v.ID+"/result", "")
		return out
	}
	if out := run("background"); out != `{"batch":true}` {
		t.Fatal(out)
	}
	if out := run("normal"); !strings.Contains(out, "クラウドの返事") {
		t.Fatal(out)
	}
	if len(fb.jobs) != 1 || !fb.jobs[0].Background || !fb.jobs[0].AllowExternal {
		t.Fatalf("%+v", fb.jobs)
	}
}

func TestTrial(t *testing.T) {
	be := &splitBackend{}
	rg := newRig(t, nil, be, Options{Samples: 2})
	rg.p.set("a", AppPolicy{AllowExternal: true})
	for range 4 {
		rg.do("POST", chatPath, chat("local", "a", false), "X-Orca-App", "a", "X-Orca-Bundle", "k")
	}
	tr, err := rg.g.NewTrial("b1", "cloudm", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(be.cloudCalls()) != 0 {
		t.Fatal("承認の前に送った")
	}
	if err := tr.Approve(); err != nil {
		t.Fatal(err)
	}
	<-tr.Done()
	r := tr.Report()
	if len(r.Items) != 2 || r.Items[0].Cloud.Content != "クラウドの返事" || r.Items[0].Local.Content != "返事" || len(be.cloudCalls()) != 2 {
		t.Fatalf("%+v", r)
	}
	// 順番待ちの仕事を含め、残りに適用する。
	gate := make(chan struct{})
	rg.e.gate = gate
	_, body, _ := rg.do("POST", "/orca/v1/jobs", `{"request":`+chat("local", "a", false)+`}`, "X-Orca-App", "a", "X-Orca-Bundle", "k")
	var v struct{ ID string }
	json.Unmarshal([]byte(body), &v)
	rg.e.mu.Lock()
	rg.e.gate = nil
	rg.e.mu.Unlock()
	moved, err := tr.Choose(true)
	if err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	close(gate)
	waitFor(t, func() bool { j, _ := rg.g.orca.st.Get(v.ID); return j.State.Finished() })
	_, out, _ := rg.do("GET", "/orca/v1/jobs/"+v.ID+"/result", "")
	_, _, h := rg.do("POST", chatPath, chat("local", "a", false), "X-Orca-App", "a", "X-Orca-Bundle", "k")
	if !strings.Contains(out, "クラウドの返事") || h.Get("X-Orca-Model") != "cloudm" {
		t.Fatal(out, h)
	}
	// 外部送信を許可していないアプリと、文脈を管理しているアプリの本文は控えない。
	for _, x := range []struct {
		allow   bool
		managed string
	}{{false, "0"}, {true, "1"}} {
		no := newRig(t, nil, &splitBackend{}, Options{Samples: 2})
		no.p.set("a", AppPolicy{AllowExternal: x.allow})
		no.do("POST", chatPath, chat("local", "a", false), "X-Orca-App", "a", "X-Orca-Context-Managed", x.managed)
		no.do("POST", "/api/chat", chat("local", "a", false), "X-Orca-App", "a", "X-Orca-Context-Managed", x.managed)
		if n := len(no.g.samples.sets); n != 0 {
			t.Fatal("本文を控えた", x, n)
		}
	}
	// 既定では控えない。
	off := newRig(t, nil, &splitBackend{}, Options{})
	off.p.set("a", AppPolicy{AllowExternal: true})
	off.do("POST", chatPath, chat("local", "a", false), "X-Orca-App", "a")
	if _, err := off.g.NewTrial("b1", "cloudm", 1); err != ErrNoSamples {
		t.Fatal(err)
	}
}

// 1枠の本物の Engine で、要約が本来の依頼を止めないことと、格上げが詰まらないことを確かめる。
func TestSingleSlotNoDeadlock(t *testing.T) {
	be := &splitBackend{block: make(chan struct{}), blocked: make(chan struct{}, 1)}
	s, err := sched.New(sched.Config{VRAMMB: 1000, MaxParallel: 1, Models: []sched.ModelSpec{
		{Name: "local", Slots: 1, VRAMMB: 100}, {Name: "cloudm", Slots: 1, Remote: true}}})
	if err != nil {
		t.Fatal(err)
	}
	e := core.New(s, be, nil, core.Options{CloseTimeout: time.Second})
	rg := newRig(t, e, be, Options{RPAC: &rpac.Options{}})
	t.Cleanup(func() { e.Close() })
	rg.p.set("a", AppPolicy{RPAC: true})
	long := history("local", "a", 9)
	code, body, _ := rg.do("POST", chatPath, long, "X-Orca-App", "a")
	if code != 200 {
		t.Fatal(code, body)
	}
	select {
	case <-be.blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("要約が始まらない")
	}
	// 要約が枠を使っている間に届いた対話は、要約が終わり次第進む(互いに待ち合わない)。
	done := make(chan string)
	go func() {
		code, body, _ := rg.do("POST", chatPath, chat("local", "a", true), "X-Orca-App", "a")
		done <- fmt.Sprint(code, body)
	}()
	waitFor(t, func() bool { return len(e.Snapshot().Jobs) == 2 })
	close(be.block)
	if got := <-done; !strings.HasPrefix(got, "200") || !strings.Contains(got, "返事") {
		t.Fatal(got)
	}
	rg.g.RPAC().Wait()
	code, body, h := rg.do("POST", chatPath, long, "X-Orca-App", "a")
	if code != 200 || h.Get("X-Orca-Context") == "" {
		t.Fatal(code, body, h)
	}
	if len(be.cloudCalls()) != 0 {
		t.Fatal("要約が外へ出た")
	}
	// アプリが文脈を管理している依頼は、設定がオンでも圧縮しない。
	if code, body, h := rg.do("POST", chatPath, long, "X-Orca-App", "a", "X-Orca-Context-Managed", "1"); code != 200 || h.Get("X-Orca-Context") != "" {
		t.Fatal(code, body, h)
	}
	ollama := strings.Replace(long, `{`, `{"stream":false,`, 1)
	if code, body, h := rg.do("POST", "/api/chat", ollama, "X-Orca-App", "a"); code != 200 || h.Get("X-Orca-Context") == "" {
		t.Fatal(code, body, h)
	}
	if code, body, h := rg.do("POST", "/api/chat", ollama, "X-Orca-App", "a", "X-Orca-Context-Managed", "1"); code != 200 || h.Get("X-Orca-Context") != "" {
		t.Fatal(code, body, h)
	}
	for _, path := range []string{chatPath, "/api/chat"} {
		if code, body, _ := rg.do("POST", path, long, "X-Orca-App", "a", "X-Orca-Context-Managed", "yes"); code != 400 {
			t.Fatal(path, code, body)
		}
	}
	// 文脈に収まらなければ、分かるエラーにする。
	code, body, _ = rg.do("POST", chatPath, `{"model":"local","messages":[{"role":"user","content":"`+strings.Repeat("あ", 5000)+`"}]}`, "X-Orca-App", "a")
	if code != 400 || !strings.Contains(body, "文脈に収まりません") || strings.Contains(body, "ああ") {
		t.Fatal(code, body)
	}
	be.local = func(string) string { return "" }
	rg.p.set("a", AppPolicy{AllowExternal: true, AutoRoute: true})
	for _, stream := range []bool{false, true} {
		code, body, _ = rg.do("POST", chatPath, chat("auto", "a", stream), "X-Orca-App", "a")
		if code != 200 || !strings.Contains(body, "クラウドの返事") {
			t.Fatal(code, body)
		}
	}
}

func TestSetAliases(t *testing.T) {
	rg := newRig(t, nil, &splitBackend{}, Options{})
	rg.g.SetAliases(map[string]string{"smart": "local"}, "smart")
	for _, m := range []string{"smart", ""} {
		if code, body, h := rg.do("POST", chatPath, chat(m, "a", false)); code != 200 || h.Get("X-Orca-Model") != "local" {
			t.Fatal(m, code, body, h)
		}
	}
}
