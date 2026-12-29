package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/apikey"
	"orcaport/internal/app"
	"orcaport/internal/auth"
	"orcaport/internal/cloud"
	"orcaport/internal/hostmon"
	"orcaport/internal/remote"
	"orcaport/internal/secret"
)

const keyUsage = `使い方:
  orcaport key set|remove|verify <接続先>
  orcaport key list
鍵の値は、実行後の入力か標準入力で渡します(引数には書けません)`

// keyCommand は鍵を扱う。鍵は1件1ファイルで置き換えるので、本体が動いていても安全。
func keyCommand(ctx context.Context, config string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	op := ""
	if len(args) > 0 {
		op = args[0]
	}
	if n := map[string]int{"set": 2, "remove": 2, "verify": 2, "list": 1}[op]; n == 0 || len(args) != n {
		// 余った引数は鍵の可能性があるので表示しない
		return errors.New(keyUsage)
	}
	cfg, err := app.ReadServeConfig(config)
	if err != nil {
		return err
	}
	store, err := secret.Open(app.SecretsDir(cfg.Dir))
	if err != nil {
		return fmt.Errorf("鍵の保存先を開けません: %w", err)
	}
	keys := apikey.New(store, cfg.KeyEnv)
	if op == "list" {
		if len(cfg.Cloud.Providers) == 0 {
			fmt.Fprintln(stdout, "config.json の cloud.providers に接続先がありません")
		}
		for _, p := range cfg.Cloud.Providers {
			i, err := keys.Status(p.Name)
			switch {
			case err != nil:
				fmt.Fprintf(stdout, "%s: 確認できません: %v\n", p.Name, err)
			case !i.Registered:
				fmt.Fprintf(stdout, "%s: 未登録\n", p.Name)
			case i.Last4 == "":
				fmt.Fprintf(stdout, "%s: 登録済み(%s)\n", p.Name, i.Source)
			default:
				fmt.Fprintf(stdout, "%s: 登録済み(%s、末尾 %s)\n", p.Name, i.Source, i.Last4)
			}
		}
		return nil
	}
	name := args[1]
	var provider *cloud.Provider
	for i := range cfg.Cloud.Providers {
		if cfg.Cloud.Providers[i].Name == name {
			provider = &cfg.Cloud.Providers[i]
		}
	}
	switch op {
	case "set":
		if err := keys.Register(name, stdin, stderr); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "保存しました")
		if provider == nil {
			fmt.Fprintln(stdout, "注意: config.json の cloud.providers にこの名前の接続先はありません")
		}
	case "remove":
		if err := keys.Remove(name); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "削除しました(環境変数の鍵は消せません)")
	case "verify":
		if provider == nil {
			return fmt.Errorf("config.json に接続先 %q がありません", name)
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := keys.Verify(ctx, *provider, nil); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "鍵は使えます")
	}
	return nil
}

var deviceID = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

func (c client) devices(w io.Writer, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "list":
		var list []auth.Device
		if err := c.call(http.MethodGet, "/auth/admin/devices", nil, &list); err != nil {
			return err
		}
		n := 0
		for _, d := range list {
			if d.Revoked {
				continue
			}
			n++
			fmt.Fprintf(w, "%s  %s  権限 %s  最終接続 %s\n", d.ID, d.Name, d.Role, d.LastSeen.Local().Format("2006-01-02 15:04"))
		}
		if n == 0 {
			fmt.Fprintln(w, "登録した端末はありません")
		}
		return nil
	case len(args) == 2 && args[0] == "revoke" && deviceID.MatchString(args[1]):
		if err := c.call(http.MethodPost, "/auth/admin/devices/"+args[1]+"/revoke", map[string]any{}, nil); err != nil {
			return err
		}
		fmt.Fprintln(w, "失効させました")
		return nil
	}
	return errors.New("使い方: orcaport devices list|revoke <端末ID>")
}

var appID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// app はアプリの鍵の発行と失効。鍵は発行した時に1回だけ表示する。
func (c client) app(w io.Writer, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "list":
		var list []auth.AppInfo
		if err := c.call(http.MethodGet, "/auth/admin/apps", nil, &list); err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Fprintln(w, "鍵を発行したアプリはありません")
		}
		for _, a := range list {
			state := "有効"
			if !a.Active {
				state = "失効"
			}
			fmt.Fprintf(w, "%s  鍵 %s\n", a.ID, state)
		}
		return nil
	case len(args) == 2 && args[0] == "key" && appID.MatchString(args[1]):
		var v struct {
			Key string `json:"key"`
		}
		if err := c.call(http.MethodPost, "/auth/admin/apps/"+args[1]+"/key", map[string]any{}, &v); err != nil {
			return err
		}
		fmt.Fprintf(w, "%s\n\nこの鍵を %s の APIキー の欄に入れてください。もう一度は表示できません。前の鍵は使えなくなりました。\n", v.Key, args[1])
		return nil
	case len(args) == 2 && args[0] == "revoke" && appID.MatchString(args[1]):
		if err := c.call(http.MethodPost, "/auth/admin/apps/"+args[1]+"/revoke", map[string]any{}, nil); err != nil {
			return err
		}
		fmt.Fprintln(w, "失効させました")
		return nil
	}
	return errors.New("使い方: orcaport app list|key <アプリ名>|revoke <アプリ名>(アプリ名は英数字と - _)")
}

func (c client) remote(w io.Writer, args []string) error {
	if len(args) != 1 || args[0] != "on" && args[0] != "off" && args[0] != "status" {
		return errors.New("使い方: orcaport remote on|off|status")
	}
	if args[0] != "status" {
		var v admin.SettingsView
		if err := c.call(http.MethodGet, "/admin/api/settings", nil, &v); err != nil {
			return err
		}
		body := map[string]any{"version": v.Version, "remote": map[string]any{"enabled": args[0] == "on"}}
		if err := c.call(http.MethodPatch, "/admin/api/settings", body, nil); err != nil {
			return err
		}
	}
	var s admin.RemoteStatus
	if err := c.call(http.MethodGet, "/admin/api/remote/status", nil, &s); err != nil {
		return err
	}
	state := "閉じています"
	if s.Listening {
		state = fmt.Sprintf("開いています(127.0.0.1:%d)", s.Port)
	}
	fmt.Fprintln(w, "スマホの入口: "+state)
	if s.Error != "" {
		fmt.Fprintln(w, s.Error)
	}
	fmt.Fprintln(w, tailscaleLine(remote.Tailscale{Installed: s.Installed, LoggedIn: s.LoggedIn, State: s.State, URL: s.URL}))
	if s.Listening {
		fmt.Fprintf(w, "公開するコマンド(ご自身で実行してください):\n  %s\nやめる:\n  %s\n", s.Commands.On, s.Commands.Off)
	}
	return nil
}

func tailscaleLine(t remote.Tailscale) string {
	switch {
	case !t.Installed:
		return "Tailscale: 導入されていません"
	case !t.LoggedIn:
		return "Tailscale: ログインしていないか停止しています " + t.State
	case t.URL == "":
		return "Tailscale: ログイン済み。HTTPS証明書が無効です(管理画面のDNS設定で有効にしてください)"
	}
	return "Tailscale: ログイン済み " + t.URL
}

// doctor は動作環境を点検する。秘密の値は読み出さない。
func doctor(ctx context.Context, config string, w io.Writer) error {
	bad := 0
	ok := func(f string, a ...any) { fmt.Fprintf(w, "  OK    "+f+"\n", a...) }
	warn := func(f string, a ...any) { fmt.Fprintf(w, "  注意  "+f+"\n", a...) }
	ng := func(f string, a ...any) { bad++; fmt.Fprintf(w, "  NG    "+f+"\n", a...) }

	cfg, err := app.ReadConfig(config)
	if err != nil {
		ng("%v", err)
		return errors.New("点検で問題が見つかりました")
	}
	if err := cfg.Validate(); err != nil {
		ng("設定: %v", err)
	} else {
		ok("設定ファイル %s", config)
	}

	if _, err := os.Stat(cfg.Engine.ServerPath); err != nil {
		ng("llama-server がありません: %s", cfg.Engine.ServerPath)
	} else {
		vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, err := exec.CommandContext(vctx, cfg.Engine.ServerPath, "--version").CombinedOutput()
		cancel()
		line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		if err != nil {
			ng("llama-server を実行できません: %v", err)
		} else {
			ok("llama-server %s", strings.TrimSpace(line))
		}
	}
	// 通知領域の見張り役が導入した llama-server
	engines := []string{app.EnginePath(cfg.Dir)}
	if d, err := app.DefaultDir(); err == nil && app.EnginePath(d) != engines[0] {
		engines = append(engines, app.EnginePath(d))
	}
	for _, path := range engines {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(cfg.Engine.ServerPath)) {
			ok("導入済みの llama-server を使っています")
		} else {
			warn("導入済みの llama-server があります。使う場合は config.json の engine.serverPath に指定してください: %s", path)
		}
	}
	for _, m := range cfg.Engine.Models {
		if st, err := os.Stat(m.Path); err != nil || st.IsDir() {
			ng("モデル %s のファイルがありません: %s", m.Name, m.Path)
		} else {
			ok("モデル %s(%d MB)", m.Name, st.Size()>>20)
		}
	}

	gctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	gpus, err := hostmon.ReadGPUs(gctx)
	cancel()
	if err != nil {
		warn("GPUの状態を取得できません(nvidia-smi)。温度での停止と使用量の表示は使えません")
	}
	for _, g := range gpus {
		mem, temp := "不明", "不明"
		if g.MemTotalMB != nil {
			mem = fmt.Sprintf("%d MB", *g.MemTotalMB)
		}
		if g.TempC != nil {
			temp = fmt.Sprintf("%d℃", *g.TempC)
		}
		ok("GPU %s(VRAM %s、温度 %s)", g.Name, mem, temp)
	}

	c := client{base: "http://" + cfg.Addr()}
	var info struct {
		Name string `json:"name"`
	}
	running := c.call(http.MethodGet, "/orca/v1/info", nil, &info) == nil && info.Name == "orcaport"
	free := func(port int) bool {
		l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return false
		}
		l.Close()
		return true
	}
	switch {
	case running:
		ok("Orca Port は動作中です(%s)", cfg.Addr())
		var s struct {
			Features *admin.Features `json:"features"`
		}
		if c.call(http.MethodGet, "/admin/api/state", nil, &s) == nil && s.Features != nil {
			for _, p := range s.Features.Problems {
				warn("%s", p)
			}
		}
	case free(cfg.Port):
		ok("ポート %d は空いています(本体は止まっています)", cfg.Port)
	default:
		ng("ポート %d を他のアプリが使っています", cfg.Port)
	}
	if !running {
		if !free(cfg.RemotePort) {
			warn("スマホの入口のポート %d を他のアプリが使っています", cfg.RemotePort)
		}
		n := 0
		for p := cfg.Engine.PortMin; p <= cfg.Engine.PortMax; p++ {
			if free(p) {
				n++
			}
		}
		if n < len(cfg.Engine.Models) {
			ng("llama-server 用のポート(%d-%d)の空きが足りません", cfg.Engine.PortMin, cfg.Engine.PortMax)
		} else {
			ok("llama-server 用のポートの空き %d個", n)
		}
	}

	if _, err := secret.Open(app.SecretsDir(cfg.Dir)); err != nil {
		warn("鍵の保存先を使えません(クラウド・スマホ接続・通知は使えません): %v", err)
	} else {
		ok("鍵の保存先を開けます")
	}
	if problem := app.CheckSettings(cfg); problem != "" {
		warn("%s", problem)
	} else {
		ok("画面の設定")
	}
	ts, err := remote.TailscaleStatus(ctx, nil)
	switch {
	case err != nil:
		warn("Tailscale の状態を読めません")
	case !ts.LoggedIn || ts.URL == "":
		warn("%s(スマホから使わなければ不要です)", tailscaleLine(ts))
	default:
		ok("%s", tailscaleLine(ts))
	}
	if bad > 0 {
		return fmt.Errorf("点検で%d件の問題が見つかりました", bad)
	}
	return nil
}

const runKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

// runName は通知領域の見張り役と同じ名前にして、二重に登録されないようにする。
const runName = "OrcaPort"

// reg は reg.exe を実行する。テストで差し替えて、実際のレジストリを変えない。
var reg = func(args ...string) error {
	if runtime.GOOS != "windows" {
		return errors.New("この OS では使えません")
	}
	return exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "reg.exe"), args...).Run()
}

func autostart(config string, explicit bool, args []string, w io.Writer) error {
	if len(args) != 1 || args[0] != "on" && args[0] != "off" {
		return errors.New("使い方: orcaport autostart on|off")
	}
	if args[0] == "off" {
		if reg("query", runKey, "/v", runName) != nil {
			fmt.Fprintln(w, "自動起動は登録されていません")
			return nil
		}
		if err := reg("delete", runKey, "/v", runName, "/f"); err != nil {
			return fmt.Errorf("自動起動を解除できません: %w", err)
		}
		fmt.Fprintln(w, "自動起動を解除しました")
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if config, err = filepath.Abs(config); err != nil {
		return err
	}
	if _, err := os.Stat(config); err != nil {
		return fmt.Errorf("設定ファイル %s がありません。先に orcaport init を実行してください", config)
	}
	command := fmt.Sprintf(`"%s" -config "%s" serve`, exe, config)
	// 通知領域の見張り役があれば、そちらを登録する(窓が出ない)
	tray := filepath.Join(filepath.Dir(exe), "orcaport-tray.exe")
	if _, err := os.Stat(tray); err == nil {
		command = fmt.Sprintf(`"%s" -autostart`, tray)
		if explicit {
			command += fmt.Sprintf(` -data "%s"`, filepath.Dir(config))
		}
	}
	if err := reg("add", runKey, "/v", runName, "/t", "REG_SZ", "/d", command, "/f"); err != nil {
		return fmt.Errorf("自動起動を登録できません: %w", err)
	}
	fmt.Fprintf(w, "ログイン時に起動するようにしました: %s\n", command)
	return nil
}
