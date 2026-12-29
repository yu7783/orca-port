package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/backend"
	"orcaport/internal/backend/fakellama"
	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/hostmon"
	"orcaport/internal/push"
	"orcaport/internal/sched"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--host" {
		fakellama.Main(os.Args[1:])
	}
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		os.Stdout.WriteString("fake llama-server 1\n")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testRecords(t *testing.T, path string, months int, maxBytes int64) *records {
	t.Helper()
	r, err := openRecords(path, months, maxBytes, func(rec core.Record) admin.HistoryItem {
		return admin.HistoryItem{Record: rec, Where: "local", Cost: moneyPtr(0)}
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.jsonl")
	old := filepath.Join(filepath.Dir(path), "records-2001-01.jsonl")
	os.WriteFile(old, []byte("{}\n"), 0o600)
	r := testRecords(t, path, 3, 1<<18)
	if _, err := os.Stat(old); err == nil {
		t.Fatal("期限切れが残っている")
	}
	now := time.Now()
	for i := range 300 {
		app := "a"
		if i%3 == 0 {
			app = "b"
		}
		r.Write(core.Record{JobID: fmt.Sprint(i), App: app, Model: "m", Time: now.Add(time.Duration(i-300) * time.Millisecond),
			Class: sched.Interactive, FirstSentMs: int64(i), PromptTokens: 2, OutputTokens: 1})
	}
	r.Close()
	if n := len(r.segments()); n < 2 {
		t.Fatal("分割されていない", n)
	}
	var ids []string
	var before time.Time
	for {
		h := r.history(70, before)
		for _, it := range h.Items {
			ids = append(ids, it.JobID)
		}
		if h.Next == "" {
			break
		}
		before, _ = time.Parse(time.RFC3339Nano, h.Next)
	}
	if len(ids) != 300 || ids[0] != "299" || ids[299] != "0" {
		t.Fatal(len(ids), ids[0])
	}
	for range 2 { // 2回目はキャッシュから
		u := r.usage(30)
		if u.Total.Count != 300 || u.Total.PromptTokens != 600 || len(u.ByApp) != 2 || u.ByApp[0].Key != "a" || u.Truncated || u.Total.WaitMedianMs == nil {
			t.Fatalf("%+v", u)
		}
	}
	r = testRecords(t, path, 3, 8192)
	defer r.Close()
	if !r.usage(30).Truncated || r.usage(30).Total.Count >= 300 {
		t.Fatal("大きさの上限が効いていない")
	}
}

func TestBundleNotify(t *testing.T) {
	var sent []string
	a := &App{sent: func(k push.Kind, name string) { sent = append(sent, fmt.Sprint(k, name)) }}
	s := &supervisor{a: a, bundles: map[string]*watched{}}
	now := time.Now()
	view := func(id, label string, done, failed int) sched.BundleView {
		return sched.BundleView{ID: id, Label: label, Done: done, Failed: failed, LastSeen: now}
	}
	s.watchBundles(now, []sched.BundleView{view("1", "small", 1, 0), view("2", "big", 6, 0), view("3", "bad", 4, 1),
		{ID: "4", Label: "total", Total: 3, Done: 3, LastSeen: now}})
	s.watchBundles(now, nil)
	s.watchBundles(now, nil)
	slices.Sort(sent)
	want := []string{fmt.Sprint(push.Done, "big"), fmt.Sprint(push.Done, "total"), fmt.Sprint(push.Failed, "bad")}
	slices.Sort(want)
	if !slices.Equal(sent, want) {
		t.Fatal(sent)
	}
}

type hotSampler struct{ ch chan hostmon.Stats }

func (h hotSampler) Latest() (hostmon.Stats, bool)             { return hostmon.Stats{}, false }
func (h hotSampler) Subscribe() (<-chan hostmon.Stats, func()) { return h.ch, func() {} }

// クラウド、費用、上限、お試し比較、温度の停止を、本体を通して確かめる。
func TestCloudAndGate(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("鍵の安全な保存先(DPAPI)が Windows にしか無い")
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"cloud"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":1000}}`)
	}))
	defer fake.Close()

	dir := t.TempDir()
	gguf := filepath.Join(dir, "m.gguf")
	os.WriteFile(gguf, []byte("x"), 0o600)
	prices := filepath.Join(dir, "prices.json")
	os.WriteFile(prices, []byte(`[{"provider":"fake","model":"up","input":1000,"output":1000,"cacheRead":1,"cacheWrite":1,"currency":"USD","checked":"2026-12-29"}]`), 0o600)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	spare, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	spare.Close()
	cfg := Config{
		Engine: backend.Config{ServerPath: os.Args[0], Models: []backend.ModelConfig{{Name: "main", Path: gguf, Slots: 1, CtxSize: 4096}}, LogDir: filepath.Join(dir, "logs"), PortMin: 24310, PortMax: 24320},
		Port:   l.Addr().(*net.TCPAddr).Port, RemotePort: spare.Addr().(*net.TCPAddr).Port, VRAMMB: 8000, MaxParallel: 2, Policy: sched.PolicyOrca, Dir: dir, PriceFile: prices,
		RecordFile: filepath.Join(dir, "records.jsonl"), RecordMonths: 3, RecordMaxMB: 10,
		Cloud: cloud.Config{
			Providers: []cloud.Provider{{Name: "fake", Kind: cloud.Compatible, BaseURL: fake.URL, AllowInsecureLoopback: true, NoKey: true}},
			Models:    []cloud.Model{{Name: "remote", Provider: "fake", Upstream: "up"}},
		},
	}
	sampler := hotSampler{make(chan hostmon.Stats)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, l, Options{Version: "test", Sampler: sampler}) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(20 * time.Second):
			t.Error("終了しない")
		}
	}()

	base := "http://" + l.Addr().String()
	appKey := "" // novel として送る時に付ける鍵
	call := func(method, path, body, app string) (int, string) {
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Orca-App", app)
		if app == "novel" && appKey != "" {
			req.Header.Set("Authorization", "Bearer "+appKey)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	wait := func(what, path, want string) string {
		t.Helper()
		var body string
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if _, body = call("GET", path, "", ""); strings.Contains(body, want) {
				return body
			}
		}
		t.Fatal(what, body)
		return ""
	}
	patch := func(change string) {
		t.Helper()
		var v struct{ Version int }
		_, body := call("GET", "/admin/api/settings", "", "")
		json.Unmarshal([]byte(body), &v)
		if code, body := call("PATCH", "/admin/api/settings", fmt.Sprintf(`{"version":%d,%s}`, v.Version, change), ""); code != 200 {
			t.Fatal(code, body)
		}
	}
	chat := func(model, app string) (int, string) {
		return call("POST", "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}],"n":2}`, app)
	}
	wait("起動", "/health", "")

	// 有効にするまでクラウドは使えない
	if code, body := chat("remote", "novel"); code < 400 {
		t.Fatal("無効なのに使えた", code, body)
	}
	patch(`"cloud":{"enabled":true,"monthlyLimit":100},"apps":[{"app":"novel","class":"auto","allowExternal":true}]`)
	// 許可しても、名乗るだけでは使えない
	if code, body := chat("remote", "novel"); code != 403 {
		t.Fatal("鍵なしで外へ出た", code, body)
	}
	issue := func() {
		t.Helper()
		var k struct{ Key string }
		code, body := call("POST", "/auth/admin/apps/novel/key", "{}", "")
		if json.Unmarshal([]byte(body), &k); code != 200 || k.Key == "" {
			t.Fatal(code, body)
		}
		appKey = k.Key
	}
	issue()
	good := appKey
	for _, bad := range []struct {
		key  string
		want int
	}{{"", 403}, {"sk-other", 403}, {good + "x", 401}} {
		appKey = bad.key
		if code, body := chat("remote", "novel"); code != bad.want {
			t.Fatal("なりすまし", bad, code, body)
		}
		// 受付番号方式で、本文のアプリ名だけを名乗る
		code, body := call("POST", "/orca/v1/jobs", `{"app":"novel","request":{"model":"remote","messages":[{"role":"user","content":"x"}]}}`, "novel")
		if code != bad.want {
			t.Fatal("なりすまし(受付番号)", bad, code, body)
		}
	}
	// 鍵なしでも、このPCのモデルは使える
	appKey = ""
	if code, body := chat("main", "novel"); code != 200 {
		t.Fatal(code, body)
	}
	appKey = good
	// 作り直すと前の鍵は使えない
	issue()
	next := appKey
	appKey = good
	if code, _ := chat("remote", "novel"); code != 401 {
		t.Fatal("前の鍵が使えた", code)
	}
	appKey = next
	if code, body := chat("remote", "novel"); code != 200 || !strings.Contains(body, "cloud") {
		t.Fatal(code, body)
	}
	wait("費用の記録", "/admin/api/history", `"where":"cloud","cost":2`)
	wait("今月の費用", "/admin/api/state", `"spent":2`)
	wait("接続先", "/admin/api/cloud/providers", `"input":1000`)
	wait("モデル", "/admin/api/models", `"where":"cloud"`)

	// 上限に達したら断る
	patch(`"cloud":{"monthlyLimit":1}`)
	if code, body := chat("remote", "novel"); code != 402 {
		t.Fatal("上限", code, body)
	}
	patch(`"cloud":{"monthlyLimit":100}`)

	// お試し比較
	if code, body := chat("main", "novel"); code != 200 {
		t.Fatal(code, body)
	}
	var state struct {
		Snapshot struct{ Bundles []struct{ ID, Model string } }
	}
	_, body := call("GET", "/admin/api/state", "", "")
	json.Unmarshal([]byte(body), &state)
	bundle := ""
	for _, b := range state.Snapshot.Bundles {
		if b.Model == "main" {
			bundle = b.ID
		}
	}
	code, body := call("POST", "/admin/api/compare", fmt.Sprintf(`{"bundleId":%q,"cloudModel":"remote","samples":1}`, bundle), "")
	if code != 200 {
		t.Fatal("比較", bundle, code, body)
	}
	var cmp admin.Compare
	json.Unmarshal([]byte(body), &cmp)
	if code, body = call("POST", "/admin/api/compare/"+cmp.ID+"/approve", "{}", ""); code != 200 {
		t.Fatal("承認", code, body)
	}
	wait("比較の完了", "/admin/api/compare/"+cmp.ID, `"state":"done"`)

	// 失効すると、名前の許可が残っていても外へ出ない
	if code, body := call("POST", "/auth/admin/apps/novel/revoke", "{}", ""); code != 200 {
		t.Fatal(code, body)
	}
	for key, want := range map[string]int{"": 403, next: 401} {
		appKey = key
		if code, body := chat("remote", "novel"); code != want {
			t.Fatal("失効後", want, code, body)
		}
	}
	appKey = ""

	// 仕事がある間に高温なら、裏方を止める
	patch(`"thermal":{"enabled":true,"stopC":70,"resumeC":60}`)
	go call("POST", "/v1/chat/completions", `{"model":"main","messages":[],"delayMs":4000}`, "agent")
	hot := 90
	select {
	case sampler.ch <- hostmon.Stats{GPUs: []hostmon.GPU{{TempC: &hot}}}:
	case <-time.After(10 * time.Second):
		t.Fatal("温度を取りに来ない")
	}
	wait("高温の停止", "/admin/api/state", `"background":true`)
	wait("停止の符号", "/admin/api/state", `"code":"temperature"`)
	wait("初回案内の項目", "/admin/api/state", `"setup":{"engineFound":true,"missingModels":[],"firstRun":false,"needsRestart":false}`)
	os.Remove(gguf)
	wait("モデルが無い", "/admin/api/state", `"missingModels":["main"]`)
}
