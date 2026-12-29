package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"orcaport/internal/app"
	"orcaport/internal/backend/fakellama"
)

func TestMain(m *testing.M) {
	// エンジンが起動した偽 llama-server
	if len(os.Args) > 1 && os.Args[1] == "--host" {
		fakellama.Main(os.Args[1:])
	}
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		os.Stdout.WriteString("fake llama-server 1\n")
		os.Exit(0)
	}
	interruptHelper() // 終了の合図を送る役
	// 端から端の試験では、テストの実行ファイルを本体として起動する
	if os.Getenv("ORCAPORT_TEST_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func makeConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	model := filepath.Join(dir, "tiny.gguf")
	if err := os.WriteFile(model, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sub", "config.json")
	args := []string{"init", "-config", path, "-server", os.Args[0], "-model", "main=" + model, "-vram", "8000"}
	if err := run(context.Background(), args, nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), args, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "上書き") {
		t.Fatal("上書きした", err)
	}
	return path
}

func TestConfigRejects(t *testing.T) {
	path := makeConfig(t)
	base, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string][2]string{
		"重なる別名":   {`"aliases": {}`, `"aliases": {"main:latest": "main"}`},
		"先のない別名":  {`"aliases": {}`, `"aliases": {"gpt": "none"}`},
		"予約名":     {`"name": "main"`, `"name": "@gpu"`},
		"待受ポート":   {`"portMin": 18110`, `"portMin": 18100`},
		"不明な項目":   {`"aliases": {}`, `"listen": "0.0.0.0"`},
		"既定モデルなし": {`"defaultModel": "main"`, `"defaultModel": "none"`},
	} {
		os.WriteFile(path, bytes.Replace(base, []byte(edit[0]), []byte(edit[1]), 1), 0o600)
		if _, err := app.LoadConfig(path); err == nil {
			t.Error(name, "を受け付けた")
		}
	}
	os.WriteFile(path, bytes.Replace(base, []byte(`"aliases": {}`), []byte(`"aliases": {"gpt": "main"}, "appClass": {"x": "background"}`), 1), 0o600)
	if _, err := app.LoadConfig(path); err != nil {
		t.Error(err)
	}
}

func TestServe(t *testing.T) {
	cfg, err := app.LoadConfig(makeConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := client{base: "http://" + l.Addr().String()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg, l, app.Options{Version: "test"}) }()
	defer cancel()

	get := func(path string) (int, string) {
		res, err := http.Get(c.base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	for _, p := range []string{"/", "/health", "/props", "/v1/models", "/api/tags", "/orca/v1/info", "/ui/", "/admin/api/state"} {
		code, body := get(p)
		if code != 200 || strings.Contains(body, `"@gpu"`) {
			t.Error(p, code, body)
		}
	}
	post := func(path, body string) (int, string) {
		res, err := http.Post(c.base+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := post("/v1/chat/completions", `{"model":"main","messages":[{"role":"user","content":"a"}]}`); code != 200 {
		t.Fatal(code, body)
	}
	if code, body := post("/v1/chat/completions", `{"model":"@gpu","messages":[]}`); code != 404 {
		t.Error("@gpu を指定できた", code, body)
	}
	code, body := post("/orca/v1/gpu-leases", `{"app":"upscaler"}`)
	if code != 202 {
		t.Fatal(code, body)
	}
	id := strings.Split(strings.Split(body, `"id":"`)[1], `"`)[0]
	if code, body := get("/orca/v1/gpu-leases/" + id + "?wait=10"); code != 200 || !strings.Contains(body, "granted") {
		t.Fatal(code, body)
	}

	var out bytes.Buffer
	if err := c.status(&out); err != nil {
		t.Fatal(err)
	}
	if err := c.queue(&out, nil); err != nil || !strings.Contains(out.String(), "upscaler") {
		t.Fatal(err, out.String())
	}
	for _, args := range [][]string{
		{"pause"}, {"unpause"}, {"hold", "b2"}, {"resume", "b2"}, {"priority", "b2", "background"},
		{"move", "b2", "top"}, {"cancel", id},
	} {
		if err := c.queue(&out, args); err != nil {
			t.Error(args, err, out.String())
		}
	}

	// GPUを許可したままでも終了できる
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("終了しない")
	}
	files, _ := filepath.Glob(strings.TrimSuffix(cfg.RecordFile, ".jsonl") + "-*.jsonl")
	if len(files) == 0 {
		t.Fatal("記録がない")
	}
	if b, err := os.ReadFile(files[0]); err != nil || !strings.Contains(string(b), `"model":"main"`) {
		t.Fatal(err, string(b))
	}
}
