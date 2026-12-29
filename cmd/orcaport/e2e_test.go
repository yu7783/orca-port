package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// freePorts は今空いているポートを n 個返す。
func freePorts(t *testing.T, n int) []int {
	t.Helper()
	var out []int
	for range n {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		out = append(out, l.Addr().(*net.TCPAddr).Port)
	}
	return out
}

// engineRange は連続して空いているポートの範囲を探す。
func engineRange(t *testing.T) (int, int) {
	t.Helper()
	for base := 23110; base < 40000; base += 97 {
		ok := true
		for p := base; p < base+4 && ok; p++ {
			l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", p))
			if ok = err == nil; ok {
				l.Close()
			}
		}
		if ok {
			return base, base + 3
		}
	}
	t.Fatal("空きポートがない")
	return 0, 0
}

type proc struct {
	t            *testing.T
	config, base string
	phone        string
	cmd          *exec.Cmd
	out          *strings.Builder
	done         chan error
}

func (p *proc) start() {
	p.t.Helper()
	p.out = &strings.Builder{}
	// 通知領域の見張り役と同じ起動の形
	p.cmd = exec.Command(os.Args[0], "serve", "-config", p.config)
	ownGroup(p.cmd)
	p.cmd.Env = append(os.Environ(), "ORCAPORT_TEST_MAIN=1")
	p.cmd.Stdout, p.cmd.Stderr = p.out, p.out
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	p.done = make(chan error, 1)
	done, cmd := p.done, p.cmd
	go func() { done <- cmd.Wait(); close(done) }()
	p.wait("起動", func() bool {
		select {
		case err := <-done:
			p.t.Fatal("起動に失敗した", err, p.out.String())
		default:
		}
		code, _ := p.call("GET", p.base+"/health", "", nil)
		return code == 200
	})
}

// stop は見張り役と同じ合図(CTRL_BREAK)で正常に終了させる。
func (p *proc) stop() {
	p.t.Helper()
	if err := interrupt(p.cmd.Process); err != nil {
		p.t.Fatal("合図を送れない", err)
	}
	select {
	case err := <-p.done:
		if err != nil {
			p.t.Fatal("正常に終了しない", err, p.out.String())
		}
	case <-time.After(20 * time.Second):
		p.t.Fatal("終了しない", p.out.String())
	}
}

// kill は後始末をさせずに止める。
func (p *proc) kill() {
	p.cmd.Process.Kill()
	<-p.done
}

func (p *proc) wait(what string, ok func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatal("時間内に終わらない: ", what, "\n", p.out.String())
		}
	}
}

var hc = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

func (p *proc) call(method, url, body string, head map[string]string) (int, string) {
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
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

func (p *proc) ok(method, path, body string) map[string]any {
	p.t.Helper()
	code, b := p.call(method, p.base+path, body, nil)
	if code/100 != 2 {
		p.t.Fatal(method, path, code, b)
	}
	var v map[string]any
	json.Unmarshal([]byte(b), &v)
	return v
}

// llamaPorts は動いている偽 llama-server のポート。鍵が無いので401が返る。
func (p *proc) llamaPorts(lo, hi int) (out []int) {
	for port := lo; port <= hi; port++ {
		if code, body := p.call("GET", "http://127.0.0.1:"+strconv.Itoa(port)+"/status", "", nil); code == 401 && strings.Contains(body, "Invalid API Key") {
			out = append(out, port)
		}
	}
	return out
}

func TestEndToEnd(t *testing.T) {
	path := makeConfig(t)
	ports := freePorts(t, 2)
	lo, hi := engineRange(t)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["port"], cfg["remotePort"] = ports[0], ports[1]
	engine := cfg["engine"].(map[string]any)
	engine["portMin"], engine["portMax"] = lo, hi
	b, _ = json.Marshal(cfg)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	p := &proc{t: t, config: path, base: fmt.Sprintf("http://127.0.0.1:%d", ports[0]), phone: fmt.Sprintf("http://127.0.0.1:%d", ports[1])}
	ver := exec.Command(os.Args[0], "version")
	ver.Env = append(os.Environ(), "ORCAPORT_TEST_MAIN=1")
	if out, err := ver.Output(); err != nil || strings.TrimSpace(string(out)) != version {
		t.Fatal("version", string(out), err)
	}
	p.start()
	defer func() { p.kill() }()

	// 見張り役が読む形と、一時停止の操作
	trayState := func() (paused bool) {
		var v struct {
			Snapshot struct {
				Paused *bool
				Gate   map[string]any
			}
		}
		_, body := p.call("GET", p.base+"/admin/api/state", "", nil)
		if err := json.Unmarshal([]byte(body), &v); err != nil || v.Snapshot.Paused == nil {
			t.Fatal("state の形", body)
		}
		for _, k := range []string{"localStopped", "backgroundStopped", "detail"} {
			if _, ok := v.Snapshot.Gate[k]; !ok {
				t.Fatal("gate に無い項目", k, body)
			}
		}
		return *v.Snapshot.Paused
	}
	for _, on := range []bool{true, false} {
		p.ok("POST", "/admin/api/pause", fmt.Sprintf(`{"paused":%v}`, on))
		if trayState() != on {
			t.Fatal("一時停止が反映されない", on)
		}
	}

	// 互換API
	const chat = `{"model":"main","messages":[{"role":"user","content":"SECRET-BODY-TEXT"}],"n":3}`
	for _, path := range []string{"/v1/chat/completions", "/api/chat"} {
		body := chat
		if path == "/api/chat" {
			body = `{"model":"main","stream":false,"messages":[{"role":"user","content":"SECRET-BODY-TEXT"}]}`
		}
		if code, res := p.call("POST", p.base+path, body, nil); code != 200 {
			// 偽 llama-server の応答は Ollama の形に直せないので、経路が通れば十分
			if path == "/v1/chat/completions" || code == 404 {
				t.Fatal(path, code, res)
			}
		}
	}

	// 記録、設定、モデル
	p.wait("履歴", func() bool {
		_, body := p.call("GET", p.base+"/admin/api/history?limit=1", "", nil)
		return strings.Contains(body, `"app":`) && strings.Contains(body, `"where":"local"`)
	})
	if u := p.ok("GET", "/admin/api/usage?days=7", ""); u["total"].(map[string]any)["count"].(float64) < 1 {
		t.Fatal("集計", u)
	}
	set := p.ok("GET", "/admin/api/settings", "")
	version := int(set["version"].(float64))
	if code, body := p.call("PATCH", p.base+"/admin/api/settings", fmt.Sprintf(`{"version":%d,"thermal":{"stopC":10}}`, version), nil); code != 400 || !strings.Contains(body, "thermal.stopC") {
		t.Fatal(code, body)
	}
	if code, body := p.call("PATCH", p.base+"/admin/api/settings", `{"version":99,"keepAwake":true}`, nil); code != 409 {
		t.Fatal(code, body)
	}
	if runtime.GOOS != "windows" {
		t.Skip("ここから先(ゲームの検出、鍵の保管、強制終了後の後始末)は Windows だけの機能")
	}
	// ゲームモード: 自分自身の実行ファイル名を登録すると、ローカルが止まる
	self := filepath.Base(os.Args[0])
	p.ok("PATCH", "/admin/api/settings", fmt.Sprintf(`{"version":%d,"gameMode":{"apps":[%q],"graceSeconds":0}}`, version, self))
	p.wait("ゲームの停止条件", func() bool {
		_, body := p.call("GET", p.base+"/admin/api/state", "", nil)
		return strings.Contains(body, `"gate":{"local":true`) && strings.Contains(body, "ゲーム中")
	})
	p.ok("PATCH", "/admin/api/settings", fmt.Sprintf(`{"version":%d,"gameMode":{"enabled":false}}`, version+1))
	p.wait("停止の解除", func() bool {
		_, body := p.call("GET", p.base+"/admin/api/state", "", nil)
		return strings.Contains(body, `"gate":{"local":false`)
	})
	p.wait("解放", func() bool {
		code, _ := p.call("POST", p.base+"/admin/api/models/main/unload", "{}", nil)
		return code == 200 && len(p.llamaPorts(lo, hi)) == 0
	})
	p.ok("POST", "/admin/api/models/main/load", "{}")
	if len(p.llamaPorts(lo, hi)) != 1 {
		t.Fatal("読み込まれていない")
	}

	// 受付番号方式の仕事を、実行中に本体を強制終了しても復元できる
	job := p.ok("POST", "/orca/v1/jobs", `{"app":"e2e","request":{"model":"main","messages":[{"role":"user","content":"SECRET-BODY-TEXT"}],"delayMs":2500}}`)
	id := job["id"].(string)
	if job["persistent"] != true {
		t.Fatal("保存されない", job)
	}
	p.wait("実行開始", func() bool { return p.ok("GET", "/orca/v1/jobs/"+id, "")["state"] == "running" })
	p.kill()
	// 強制終了でも llama-server は残らない
	p.wait("llama-server の終了", func() bool { return len(p.llamaPorts(lo, hi)) == 0 })
	p.start()
	p.wait("復元した仕事の完了", func() bool { return p.ok("GET", "/orca/v1/jobs/"+id, "")["state"] == "done" })
	p.ok("GET", "/orca/v1/jobs/"+id+"/result", "")

	// スマホの入口は、有効にするまで開かない
	if code, _ := p.call("GET", p.phone+"/ui/", "", nil); code != 0 {
		t.Fatal("初期状態で開いている", code)
	}
	var out strings.Builder
	cli := client{base: p.base}
	if err := cli.remote(&out, []string{"on"}); err != nil || !strings.Contains(out.String(), "開いています") {
		t.Fatal(err, out.String())
	}
	host := map[string]string{"Host": "pc.tail.ts.net"}
	phone := func(method, path, body, key string) (int, string) {
		h := map[string]string{"Host": "pc.tail.ts.net"}
		if key != "" {
			h["Authorization"] = "Bearer " + key
		}
		return p.call(method, p.phone+path, body, h)
	}
	// 端末を登録する
	code := p.ok("POST", "/auth/admin/codes", "{}")
	long, _ := code["long"].(string)
	if long == "" {
		long, _ = code["short"].(string)
	}
	st, body := p.call("POST", p.phone+"/auth/pair", fmt.Sprintf(`{"code":%q,"name":"test"}`, long), host)
	if st != 200 {
		t.Fatal("登録", st, body, code)
	}
	var ticket struct{ RequestID, PollToken string }
	json.Unmarshal([]byte(body), &ticket)
	p.ok("POST", "/auth/admin/pending/"+ticket.RequestID+"/approve", `{"role":"view"}`)
	st, body = phone("POST", "/auth/pair/status", fmt.Sprintf(`{"requestId":%q,"pollToken":%q}`, ticket.RequestID, ticket.PollToken), "")
	var granted struct{ Key string }
	json.Unmarshal([]byte(body), &granted)
	if st != 200 || granted.Key == "" {
		t.Fatal("承認後の鍵がない", st)
	}
	key := granted.Key

	if st, body := phone("GET", "/admin/api/state", "", key); st != 200 || !strings.Contains(body, `"role":"view"`) {
		t.Fatal(st, body)
	}
	for _, path := range []string{"/admin/api/history", "/admin/api/usage"} {
		if st, body := phone("GET", path, "", key); st != 200 {
			t.Error(path, st, body)
		}
	}
	// 禁止の経路には、鍵があっても届かない
	for _, c := range [][2]string{
		{"POST", "/v1/chat/completions"}, {"POST", "/api/chat"}, {"POST", "/orca/v1/jobs"}, {"GET", "/orca/v1/jobs/" + id + "/result"},
		{"POST", "/orca/v1/gpu-leases"}, {"GET", "/admin/api/settings"}, {"PATCH", "/admin/api/settings"}, {"GET", "/admin/api/models"},
		{"POST", "/admin/api/models/main/unload"}, {"GET", "/admin/api/cloud/providers"}, {"POST", "/admin/api/compare"},
		{"GET", "/admin/api/compare/x"}, {"GET", "/admin/api/remote/status"}, {"GET", "/auth/admin/devices"},
		{"POST", "/auth/admin/codes"}, {"POST", "/auth/session"}, {"GET", "/admin/api/setup"}, {"GET", "/admin/api/setup/engine/plan"},
		{"POST", "/admin/api/setup/engine/install"}, {"POST", "/admin/api/setup/models/inspect"}, {"POST", "/admin/api/setup/models"},
		{"POST", "/admin/api/setup/models/main/remove"}, {"POST", "/admin/api/restart"},
	} {
		if st, body := phone(c[0], c[1], "{}", key); st != 404 && st != 405 {
			t.Error("届いた", c, st, body)
		}
	}
	if st, body := phone("GET", "/admin/api/state", "", ""); st != 401 || !strings.Contains(body, `"code":"unauthorized"`) {
		t.Error("鍵なし", st, body)
	}
	if st, _ := phone("POST", "/admin/api/pause", `{"paused":true}`, key); st != 403 {
		t.Error("閲覧の権限で操作できた", st)
	}

	// 閉じると、つながっている配信も切れる
	req, _ := http.NewRequest("GET", p.phone+"/admin/api/events", nil)
	req.Host = "pc.tail.ts.net"
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := (&http.Client{}).Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatal("配信", err, res)
	}
	defer res.Body.Close()
	ended := make(chan struct{})
	go func() {
		br := bufio.NewReader(res.Body)
		for {
			if _, err := br.ReadString('\n'); err != nil {
				close(ended)
				return
			}
		}
	}()
	out.Reset()
	if err := cli.devices(&out, []string{"list"}); err != nil || !strings.Contains(out.String(), "test") {
		t.Fatal(err, out.String())
	}
	if err := cli.remote(&out, []string{"off"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("配信が切れない")
	}
	if code, _ := p.call("GET", p.phone+"/ui/", "", host); code != 0 {
		t.Fatal("閉じていない", code)
	}

	// 記録に本文と鍵が出ない
	logs, err := os.ReadFile(filepath.Join(filepath.Dir(path), "logs", "core.log"))
	if err != nil {
		t.Fatal(err)
	}
	records, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "records-*.jsonl"))
	for _, f := range records {
		r, _ := os.ReadFile(f)
		logs = append(logs, r...)
	}
	if s := string(logs) + p.out.String(); strings.Contains(s, "SECRET-BODY") || strings.Contains(s, key) || strings.Contains(s, long) {
		t.Fatal("秘密が記録に出た")
	}

	// CTRL_BREAK で正常に終了し、llama-server が残らない
	p.ok("POST", "/admin/api/models/main/load", "{}")
	if len(p.llamaPorts(lo, hi)) != 1 {
		t.Fatal("読み込まれていない")
	}
	p.stop()
	p.wait("正常終了後の llama-server", func() bool { return len(p.llamaPorts(lo, hi)) == 0 })
}

// モデルが1つも無い設定でも起動し、壊れた設定では理由を出して止まる。
func TestServeWithoutModels(t *testing.T) {
	ports := freePorts(t, 2)
	lo, hi := engineRange(t)
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := fmt.Sprintf(`{"port":%d,"remotePort":%d,"engine":{"portMin":%d,"portMax":%d,"models":[]}}`, ports[0], ports[1], lo, hi)
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &proc{t: t, config: path, base: fmt.Sprintf("http://127.0.0.1:%d", ports[0])}
	p.start()
	if code, body := p.call("GET", p.base+"/admin/api/state", "", nil); code != 200 || !strings.Contains(body, `"firstRun":true`) {
		t.Error(code, body)
	}
	p.stop()

	os.WriteFile(path, []byte(`{"engine":`), 0o600)
	cmd := exec.Command(os.Args[0], "serve", "-config", path)
	cmd.Env = append(os.Environ(), "ORCAPORT_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "書き方が不正") {
		t.Fatal(err, string(out))
	}
	if b, _ := os.ReadFile(path); string(b) != `{"engine":` {
		t.Fatal("作り直した")
	}
}
