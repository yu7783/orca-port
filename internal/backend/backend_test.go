package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"orcaport/internal/backend/fakellama"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

func TestMain(m *testing.M) {
	switch {
	case os.Getenv("ORCA_TEST_PARENT") != "":
		runParent()
	case len(os.Args) > 1 && os.Args[1] == "--host": // エンジンが起動した偽 llama-server
		fakellama.Main(os.Args[1:])
	default:
		os.Exit(m.Run())
	}
}

// runParent は強制終了される側の本体。
func runParent() {
	var cfg Config
	if err := json.Unmarshal([]byte(os.Getenv("ORCA_TEST_PARENT")), &cfg.Models); err != nil {
		panic(err)
	}
	exe, _ := os.Executable()
	cfg.ServerPath, cfg.LogDir = exe, os.Getenv("ORCA_TEST_LOGS")
	cfg.PortMin, cfg.PortMax = 42000, 42099
	os.Unsetenv("ORCA_TEST_PARENT")
	b, err := newBackend(cfg)
	if err != nil {
		panic(err)
	}
	if _, err := b.Load(context.Background(), cfg.Models[0].Name); err != nil {
		panic(err)
	}
	b.mu.Lock()
	in := b.models[cfg.Models[0].Name].inst
	b.mu.Unlock()
	os.Stdout.WriteString(strconv.Itoa(in.pid) + " " + strconv.Itoa(in.port) + "\n")
	time.Sleep(30 * time.Second)
}

func testConfig(t *testing.T, extra ...string) Config {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gguf := filepath.Join(dir, "m.gguf")
	if err := os.WriteFile(gguf, []byte("GGUF"), 0o600); err != nil {
		t.Fatal(err)
	}
	return Config{
		ServerPath: exe, LogDir: filepath.Join(dir, "logs"), PortMin: 41000, PortMax: 41999,
		StartTimeout: Duration(10 * time.Second),
		Models:       []ModelConfig{{Name: "m", Path: gguf, CtxSize: 100, Slots: 3, ExtraArgs: extra}},
	}
}

func open(t *testing.T, cfg Config) *Backend {
	t.Helper()
	b, err := newBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func load(t *testing.T, b *Backend) {
	t.Helper()
	if _, err := b.Load(context.Background(), "m"); err != nil {
		t.Fatal(err)
	}
}

func current(b *Backend) *instance {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.models["m"].inst
}

func do(ctx context.Context, b *Backend, body string) (*http.Response, error) {
	return b.Do(ctx, "m", "/v1/chat/completions", http.Header{"Content-Type": {"application/json"}}, []byte(body))
}

func status(t *testing.T, b *Backend) fakellama.Status {
	t.Helper()
	res, err := b.Do(context.Background(), "m", "/status", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var s fakellama.Status
	if err := json.NewDecoder(res.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func event(t *testing.T, b *Backend, kind core.EventKind) core.Event {
	t.Helper()
	select {
	case e := <-b.Events():
		if e.Kind != kind || e.Model != "m" || e.Err == "" {
			t.Fatalf("event %+v, want %s", e, kind)
		}
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("イベントが来ない: " + kind)
		return core.Event{}
	}
}

func alive(port int) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func TestLoadDoUnload(t *testing.T) {
	t.Setenv("LLAMA_ARG_LOG_VERBOSITY", "5")
	b := open(t, testConfig(t, "--fake-health-delay=300ms"))
	ctx := context.Background()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			took, err := b.Load(ctx, "m")
			if err != nil || took < 300*time.Millisecond {
				t.Error(took, err)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	if s := b.Models()[0].State; s != core.ModelLoading {
		t.Error(s)
	}
	wg.Wait()
	if took, err := b.Load(ctx, "m"); took != 0 || err != nil {
		t.Fatal(took, err)
	}
	info := b.Models()[0]
	if info.State != core.ModelReady || info.CtxSize != 100 || info.SizeBytes != 4 || info.Spec.Slots != 3 {
		t.Fatalf("%+v", info)
	}
	st := status(t, b)
	args := strings.Join(st.Args, " ")
	if !strings.Contains(args, "--host 127.0.0.1 ") || !strings.Contains(args, "-c 300 -np 3 --no-kv-unified") {
		t.Error(args)
	}
	// 利用者の LLAMA_* は渡さず、こちらの2つだけを渡す。鍵は引数に出さない
	key := current(b).key
	if len(st.LlamaEnv) != 2 || !slices.Contains(st.LlamaEnv, "LLAMA_API_KEY="+key) ||
		!slices.Contains(st.LlamaEnv, "LLAMA_ARG_CORS_ORIGINS=localhost") || len(key) < 20 || strings.Contains(args, key) {
		t.Error("環境変数か引数が違う", st.LlamaEnv, args)
	}

	res, err := do(ctx, b, `{"n":3}`)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != `{"text":"xxx"}` || res.Header.Get("X-Fake") != "yes" {
		t.Fatal(string(body))
	}

	// 逐次表示は終わる前に届く。
	res, err = do(ctx, b, `{"stream":true,"n":3,"intervalMs":300}`)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	r := bufio.NewReader(res.Body)
	if line, _ := r.ReadString('\n'); line != "data: 0\n" || time.Since(start) > 250*time.Millisecond {
		t.Error(line, time.Since(start))
	}
	rest, err := io.ReadAll(r)
	res.Body.Close()
	if err != nil || !strings.Contains(string(rest), "[DONE]") {
		t.Fatal(string(rest), err)
	}

	port := current(b).port
	if err := b.Unload(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if alive(port) || b.Models()[0].State != core.ModelIdle {
		t.Fatal("停止していない")
	}
	var ee *core.EngineError
	if _, err := do(ctx, b, `{}`); !errors.As(err, &ee) {
		t.Fatal(err)
	}
	if _, err := b.Load(ctx, "none"); !errors.Is(err, sched.ErrModel) {
		t.Fatal(err)
	}
	if len(b.Events()) != 0 {
		t.Error("停止をクラッシュと扱った")
	}
	log, _ := os.ReadFile(filepath.Join(b.cfg.LogDir, "m.log"))
	if !strings.Contains(string(log), "fake llama-server starting") {
		t.Error(string(log))
	}
	b.Close()
	if _, ok := <-b.Events(); ok {
		t.Error("Events が閉じていない")
	}
	if _, err := b.Load(ctx, "m"); !errors.Is(err, core.ErrClosed) {
		t.Error(err)
	}
}

func TestCancelStopsGeneration(t *testing.T) {
	b := open(t, testConfig(t))
	load(t, b)
	for _, body := range []string{`{"stream":true,"n":1000,"intervalMs":20}`, `{"delayMs":20000}`} {
		before := status(t, b).Disconnected
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(200*time.Millisecond, cancel)
		res, err := do(ctx, b, body)
		if err == nil {
			_, err = io.ReadAll(res.Body)
			res.Body.Close()
		}
		var ee *core.EngineError
		if !errors.Is(err, context.Canceled) || errors.As(err, &ee) {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for s := status(t, b); s.Disconnected != before+1 || s.Active != 0; s = status(t, b) {
			if time.Now().After(deadline) {
				t.Fatalf("生成が止まらない %+v", s)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestCrashAndGiveUp(t *testing.T) {
	cfg := testConfig(t)
	cfg.FailCooldown = Duration(500 * time.Millisecond)
	b := open(t, cfg)
	for i := range 3 {
		load(t, b)
		res, err := do(context.Background(), b, `{"stream":true,"n":5,"crashAt":2}`)
		if err != nil {
			t.Fatal(err)
		}
		in := current(b)
		_, err = io.ReadAll(res.Body)
		res.Body.Close()
		// エラーを返した時には終了に気づいていること。すぐのやり直しが死んだ子に当たらない
		if in != nil && !in.dead() {
			t.Fatal("終了に気づく前にエラーを返した")
		}
		var ee *core.EngineError
		if !errors.As(err, &ee) {
			t.Fatal("途中で落ちたのに EngineError でない:", err)
		}
		event(t, b, core.EventCrashed)
		if i == 2 {
			event(t, b, core.EventFailed)
		}
	}
	if info := b.Models()[0]; info.State != core.ModelFailed || info.LastError == "" {
		t.Fatalf("%+v", info)
	}
	if _, err := b.Load(context.Background(), "m"); err == nil || current(b) != nil {
		t.Fatal("止めている間に再起動した")
	}
	time.Sleep(600 * time.Millisecond)
	load(t, b)
}

func TestStartFailure(t *testing.T) {
	b := open(t, testConfig(t, "--fake-exit=model is broken"))
	start := time.Now()
	for i := range 3 {
		_, err := b.Load(context.Background(), "m")
		var ee *core.EngineError
		if !errors.As(err, &ee) || !strings.Contains(ee.Tail, "model is broken") || !strings.Contains(ee.Reason, "起動中に終了") {
			t.Fatal(i, err)
		}
	}
	if time.Since(start) > 5*time.Second {
		t.Error("終了の検知が遅い")
	}
	event(t, b, core.EventFailed)
	if b.Models()[0].State != core.ModelFailed {
		t.Fatal(b.Models()[0].State)
	}
}

func TestStartTimeoutAndUnloadWhileLoading(t *testing.T) {
	cfg := testConfig(t, "--fake-health-delay=1h")
	cfg.StartTimeout = Duration(500 * time.Millisecond)
	b := open(t, cfg)
	var ee *core.EngineError
	if _, err := b.Load(context.Background(), "m"); !errors.As(err, &ee) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}

	cfg.StartTimeout = Duration(20 * time.Second)
	b = open(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := b.Load(ctx, "m"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() {
		_, err := b.Load(context.Background(), "m")
		res <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if err := b.Unload(context.Background(), "m"); err != nil {
		t.Fatal(err)
	}
	if err := <-res; !errors.Is(err, errStopped) {
		t.Fatal(err)
	}
	if info := b.Models()[0]; info.State != core.ModelIdle || info.LastError != "" {
		t.Fatalf("%+v", info)
	}
}

// 空きを確かめた後で他人がポートを取っても、他人の /health を信じず別のポートを使う。
func TestPortConflict(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("ポートの持ち主を確かめられるのは Windows だけ")
	}
	cfg := testConfig(t)
	cfg.PortMin, cfg.PortMax = 43100, 43101
	b := open(t, cfg)
	var stranger net.Listener
	var taken int
	b.afterPick = func(port int) {
		if stranger != nil {
			return
		}
		l, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			t.Error(err)
			return
		}
		stranger, taken = l, port
		go http.Serve(l, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	}
	load(t, b)
	defer stranger.Close()
	if current(b).port == taken {
		t.Fatal("他人のポートを使った")
	}
	if status(t, b).PID != current(b).pid {
		t.Fatal("接続先が自分の子でない")
	}
	// 残りが他人のポートだけなら失敗する。
	b.Unload(context.Background(), "m")
	b.cfg.PortMin, b.cfg.PortMax = taken, taken
	if _, err := b.Load(context.Background(), "m"); err == nil {
		t.Fatal("他人のポートで成功した")
	}
	if !alive(taken) {
		t.Fatal("他人のプロセスに触れた")
	}
}

func TestConfig(t *testing.T) {
	cfg := testConfig(t)
	dir := filepath.Dir(cfg.Models[0].Path)
	write := func(v string) string {
		p := filepath.Join(dir, "c.json")
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	exe, _ := json.Marshal(cfg.ServerPath)
	good := `{"serverPath":` + string(exe) + `,"logDir":"logs","portMin":41000,"portMax":41999,"startTimeout":"90s",
	"models":[{"name":"m","path":"m.gguf","gpuLayers":99,"ctxSize":8192,"slots":2,"extraArgs":["--jinja"],
	"spec":{"vramMB":6000,"loadTime":"12s","prefillTPS":800,"generateTPS":40,"defaultOutTokens":500}}]}`
	c, err := LoadConfig(write(good))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Models[0].Spec
	if s.Name != "m" || s.Slots != 2 || s.LoadTime != 12*time.Second || c.Models[0].Path != cfg.Models[0].Path || *c.Models[0].GPULayers != 99 {
		t.Fatalf("%+v", c)
	}
	for old, new := range map[string]string{
		`"m.gguf"`:        `"none.gguf"`,
		`"slots":2`:       `"slots":0`,
		`"ctxSize":8192`:  `"ctxSize":0`,
		`"portMin":41000`: `"portMin":0`,
		`"--jinja"`:       `"--log_prompts_dir=x"`,
		`"vramMB"`:        `"vram"`,
		`"12s"`:           `12`,
		`"logDir"`:        `"logdirx"`,
	} {
		if _, err := LoadConfig(write(strings.Replace(good, old, new, 1))); err == nil {
			t.Error("通ってしまった:", new)
		}
	}
}

func TestLogRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	l := &logFile{path: p, max: 100}
	l.Write([]byte(strings.Repeat("a", 250)))
	l.Close()
	for f, n := range map[string]int64{p: 50, p + ".1": 100} {
		if st, err := os.Stat(f); err != nil || st.Size() != n {
			t.Fatal(f, st, err)
		}
	}
}

// 子の llama-server は、本体を通らない呼び出しを受け付けない。
func TestServerKey(t *testing.T) {
	b := open(t, testConfig(t))
	load(t, b)
	in := current(b)
	direct := func(auth string) int {
		req, _ := http.NewRequest("GET", "http://127.0.0.1:"+strconv.Itoa(in.port)+"/status", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if direct("") != 401 || direct("Bearer wrong") != 401 || direct("Bearer "+in.key) != 200 {
		t.Fatal("鍵の検査が効いていない")
	}
	// 利用側の鍵が付いていても、こちらの鍵に置き換わる
	res, err := b.Do(context.Background(), "m", "/status", http.Header{"Authorization": {"Bearer client"}, "X-Api-Key": {"client"}}, nil)
	if err != nil || res.StatusCode != 200 {
		t.Fatal(res, err)
	}
	res.Body.Close()
	if err := b.Unload(context.Background(), "m"); err != nil {
		t.Fatal(err)
	}
	load(t, b)
	if next := current(b); next.key == in.key {
		t.Fatal("起動し直しても鍵が同じ")
	}
}
