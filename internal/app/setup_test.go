package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/engineget"
)

// fakeGGUF は読み取る項目だけを持つ小さな GGUF。
func fakeGGUF(name string) []byte {
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { le(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	le(uint32(3))
	le(uint64(0))
	le(uint64(7))
	str("general.architecture")
	le(uint32(8))
	str("llama")
	str("general.name")
	le(uint32(8))
	str(name)
	str("llama.context_length")
	le(uint32(4))
	le(uint32(4096))
	str("llama.block_count")
	le(uint32(4))
	le(uint32(32))
	str("tokenizer.chat_template")
	le(uint32(8))
	str("{% if tools %}{% endif %}<think>")
	str("tokenizer.ggml.tokens")
	le(uint32(9))
	le(uint32(8))
	le(uint64(2))
	str("a")
	str("b")
	str("tokenizer.ggml.scores")
	le(uint32(9))
	le(uint32(6))
	le(uint64(2))
	le([]float32{1, 2})
	return b.Bytes()
}

func TestGGUF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.gguf")
	good := fakeGGUF("Tiny Model")
	read := func(b []byte) (ggufInfo, error) {
		os.WriteFile(path, b, 0o600)
		info, _, err := readGGUF(path)
		return info, err
	}
	info, err := read(good)
	if err != nil || info.Arch != "llama" || info.CtxLength != 4096 || info.Layers != 32 || strings.Join(info.capabilities(), ",") != "tools,thinking" {
		t.Fatal(info, err)
	}
	for i := range len(good) - 1 {
		if _, err := read(good[:i]); err == nil {
			t.Fatal("途中で切れたファイルを受け付けた", i)
		}
	}
	// 長さと個数を大きく偽ったもの
	for _, at := range []int{16, 24} {
		b := bytes.Clone(good)
		binary.LittleEndian.PutUint64(b[at:], 1<<62)
		if _, err := read(b); err == nil && at != 16 {
			t.Error("大きすぎる値を受け付けた", at)
		}
	}
	deep := append(bytes.Clone(good[:24-8]), 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 'k', 9, 0, 0, 0)
	for range 1000 {
		deep = append(deep, 9, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0)
	}
	if _, err := read(deep); err == nil {
		t.Error("深い入れ子を受け付けた")
	}
}

func TestSetupFromNothing(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("画面からの導入は Windows だけ")
	}
	exe, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	f, _ := z.CreateHeader(&zip.FileHeader{Name: "llama-server.exe", Method: zip.Store})
	f.Write(exe)
	z.Close()
	sum := sha256.Sum256(archive.Bytes())
	dist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(archive.Bytes()) }))
	defer dist.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	load := func() (Config, error) {
		c, err := LoadServeConfig(path)
		c.Port, c.Engine.PortMin, c.Engine.PortMax = port, 24330, 24340
		return c, err
	}
	cfg, err := load()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, cfg, load, l, Options{Version: "test",
			EnginePlan: func(k engineget.Kind) (engineget.Plan, error) {
				return engineget.Plan{Tag: "t1", Kind: k, Base: dist.URL + "/",
					Files: []engineget.File{{Name: "a.zip", Size: int64(archive.Len()), SHA256: hex.EncodeToString(sum[:])}}}, nil
			},
			DetectEngine: func(context.Context) engineget.Kind { return engineget.CPU },
		})
	}()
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
	hc := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	do := func(method, url, body string, head map[string]string) (int, string) {
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range head {
			if k == "Host" {
				req.Host = v
			} else {
				req.Header.Set(k, v)
			}
		}
		res, err := hc.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	call := func(method, p, body string) (int, string) { return do(method, base+p, body, nil) }
	ok := func(method, p, body string) string {
		t.Helper()
		code, res := call(method, p, body)
		if code/100 != 2 {
			t.Fatal(method, p, code, res)
		}
		return res
	}
	wait := func(what, p, want string) string {
		t.Helper()
		var body string
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if _, body = call("GET", p, ""); strings.Contains(body, want) {
				return body
			}
		}
		t.Fatal(what, body)
		return ""
	}
	chat := func(model, extra string) (int, string) {
		return call("POST", "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}],"n":2`+extra+`}`)
	}

	wait("設定なしで起動", "/admin/api/state", `"firstRun":true`)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("起動しただけで設定を作った")
	}
	wait("初回の状態", "/admin/api/setup", `"found":false`)

	// 導入: 確認した内容と違えば取得しない
	var plan admin.EnginePlan
	json.Unmarshal([]byte(ok("GET", "/admin/api/setup/engine/plan", "")), &plan)
	if plan.ID == "" || plan.Kind != "cpu" || plan.Total != int64(archive.Len()) {
		t.Fatalf("%+v", plan)
	}
	if code, body := call("POST", "/admin/api/setup/engine/install", `{"planId":"`+plan.ID+`","kind":"vulkan"}`); code != 409 || !strings.Contains(body, "plan_changed") {
		t.Fatal(code, body)
	}

	// 別の元・別の名前からは操作できない
	for _, head := range []map[string]string{{"Origin": "http://evil.example"}, {"Sec-Fetch-Site": "cross-site"}, {"Host": "evil.example"}} {
		for _, p := range []string{"/admin/api/setup/engine/install", "/admin/api/setup/models", "/admin/api/restart"} {
			if code, body := do("POST", base+p, `{}`, head); code != 403 {
				t.Error("受け付けた", head, p, code, body)
			}
		}
	}
	ok("POST", "/admin/api/setup/engine/install", `{"planId":"`+plan.ID+`","kind":"cpu"}`)
	wait("導入", "/admin/api/setup", `"state":"done"`)
	wait("導入後", "/admin/api/setup", `"found":true`)

	// 悪意ある入力
	model := filepath.Join(dir, "tiny.gguf")
	os.WriteFile(model, fakeGGUF("Tiny Model"), 0o600)
	os.WriteFile(filepath.Join(dir, "broken.gguf"), []byte("GGUF\x03"), 0o600)
	os.WriteFile(filepath.Join(dir, "text.gguf"), []byte("hello world, not a model"), 0o600)
	os.Mkdir(filepath.Join(dir, "folder.gguf"), 0o700)
	quote := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	for input, code := range map[string]string{
		"tiny.gguf": "path_relative", `\\server\share\a.gguf`: "path_network", `//server/share/a.gguf`: "path_network",
		`\\?\C:\a.gguf`: "path_network", strings.Repeat("a", 2000): "path_invalid", "C:\\a\x00.gguf": "path_invalid",
		os.Args[0]: "not_gguf", filepath.Join(dir, "none.gguf"): "path_missing", filepath.Join(dir, "folder.gguf"): "path_invalid",
		filepath.Join(dir, "broken.gguf"): "gguf_broken", filepath.Join(dir, "text.gguf"): "not_gguf",
	} {
		status, body := call("POST", "/admin/api/setup/models/inspect", `{"path":`+quote(input)+`}`)
		if status != 400 || !strings.Contains(body, `"code":"`+code+`"`) {
			t.Error(input[:min(len(input), 60)], code, status, body)
		}
	}
	for _, body := range []string{
		`{"path":` + quote(model) + `,"name":"a","ctxSize":2048,"serverPath":"C:\\evil.exe"}`,
		`{"path":` + quote(model) + `,"name":"a","ctxSize":2048,"extraArgs":["--x"]}`,
		`{"path":` + quote(model) + `,"name":"@gpu","ctxSize":2048}`,
		`{"path":` + quote(model) + `,"name":"` + strings.Repeat("n", 500) + `","ctxSize":2048}`,
		`{"path":` + quote(model) + `,"name":"a","ctxSize":999999999}`,
		`{"path":` + quote(model) + `,"name":"a","ctxSize":2048,"gpuLayers":-1}`,
	} {
		if status, res := call("POST", "/admin/api/setup/models", body); status != 400 {
			t.Error("受け付けた", body[:min(len(body), 200)], status, res)
		}
	}
	if code, _ := call("PATCH", "/admin/api/settings", `{"version":1,"engine":{"serverPath":"x"}}`); code != 400 {
		t.Error("設定から serverPath を変えられる", code)
	}

	// 登録して反映すると応答できる
	probe := ok("POST", "/admin/api/setup/models/inspect", `{"path":`+quote(`"`+model+`"`)+`}`)
	if !strings.Contains(probe, `"name":"Tiny-Model"`) || !strings.Contains(probe, `"ctxSize":4096`) {
		t.Fatal(probe)
	}
	ok("POST", "/admin/api/setup/models", `{"path":`+quote(model)+`,"name":"tiny","ctxSize":2048}`)
	if code, body := call("POST", "/admin/api/setup/models", `{"path":`+quote(model)+`,"name":"TINY","ctxSize":2048}`); code != 400 {
		t.Fatal("同じ名前", code, body)
	}
	wait("反映待ち", "/admin/api/setup", `"needsRestart":true`)
	ok("POST", "/admin/api/restart", `{}`)
	wait("再起動", "/admin/api/setup", `"needsRestart":false`)
	if code, body := chat("tiny", ""); code != 200 {
		t.Fatal(code, body)
	}
	wait("能力", "/admin/api/state", `"firstRun":false`)
	if code, body := call("POST", "/api/show", `{"model":"tiny"}`); code != 200 || !strings.Contains(body, `"tools"`) || !strings.Contains(body, `"thinking"`) {
		t.Fatal(code, body)
	}

	// 別名と既定モデルは再起動なしで反映する
	var set struct{ Version int }
	json.Unmarshal([]byte(ok("GET", "/admin/api/settings", "")), &set)
	res := ok("PATCH", "/admin/api/settings", `{"version":`+jsonInt(set.Version)+`,"aliases":{"smart":"tiny"}}`)
	if strings.Contains(res, `"aliases","`) || !strings.Contains(res, `"restartRequired":["cloud.currency"]`) {
		t.Fatal(res)
	}
	if code, body := chat("smart", ""); code != 200 {
		t.Fatal("別名", code, body)
	}

	// 応答中の依頼と受付番号の仕事を失わずに再起動する
	var job struct{ ID string }
	json.Unmarshal([]byte(ok("POST", "/orca/v1/jobs", `{"app":"e2e","request":{"model":"tiny","messages":[],"delayMs":2500}}`)), &job)
	slow := make(chan int, 1)
	go func() {
		code, _ := chat("tiny", `,"delayMs":1500`)
		slow <- code
	}()
	time.Sleep(300 * time.Millisecond)
	if body := ok("POST", "/admin/api/restart", `{}`); !strings.Contains(body, `"pending":true`) {
		t.Fatal(body)
	}
	if code, body := chat("tiny", ""); code != 503 || !strings.Contains(body, "restarting") {
		t.Fatal("待つ間の新しい依頼", code, body)
	}
	if code := <-slow; code != 200 {
		t.Fatal("応答中の依頼が切れた", code)
	}
	wait("仕事の復元", "/orca/v1/jobs/"+job.ID, `"state":"done"`)

	// 登録を外してもファイルは残る
	ok("POST", "/admin/api/setup/models/tiny/remove", `{}`)
	if _, err := os.Stat(model); err != nil {
		t.Fatal("ファイルが消えた")
	}
	ok("POST", "/admin/api/restart", `{}`)
	wait("削除の反映", "/admin/api/setup", `"models":[],"defaultModel":"","needsRestart":false`)

	// 壊れた設定では再起動せず、作り直さない
	broken := []byte(`{"engine":`)
	os.WriteFile(path, broken, 0o600)
	if code, body := call("POST", "/admin/api/restart", `{}`); code != 400 || !strings.Contains(body, "config_invalid") {
		t.Fatal(code, body)
	}
	if code, _ := call("POST", "/admin/api/setup/models", `{"path":`+quote(model)+`,"name":"x","ctxSize":2048}`); code != 409 {
		t.Fatal(code)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, broken) {
		t.Fatal("壊れた設定を書き換えた")
	}
	if _, err := LoadServeConfig(path); err == nil {
		t.Fatal("壊れた設定を読めた")
	}
}

func jsonInt(v int) string { b, _ := json.Marshal(v); return string(b) }
