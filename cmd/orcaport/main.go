// Command orcaport はローカルLLMへの要求を順番待ちさせて中継する。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"orcaport/internal/app"
	"orcaport/internal/hostmon"
	"orcaport/internal/sched"
)

// version はビルド時に -ldflags "-X main.version=…" で差し替えられる。
var version = "0.1.0"

const usage = `使い方: orcaport [-config ファイル] <コマンド>
  serve [-policy fifo|priority|orca]   受け付けを始める(省略時)
  status                               動作状況
  queue [list|move|priority|hold|resume|cancel|pause|unpause]
  init [-server <llama-server>] -model [名前=]<GGUF> [-model …] [-vram MB] [-ctx N] [-slots N]
  key set|remove|verify <接続先> / key list   クラウドの鍵(値は標準入力だけで受け取る)
  app list|key|revoke <アプリ名>         外部へ送るアプリの鍵
  devices list|revoke <端末ID>          登録した端末
  remote on|off|status                  スマホの入口
  doctor                                動作環境の点検
  autostart on|off                      Windowsへのログイン時に起動
  version`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "エラー:", err)
		os.Exit(1)
	}
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var config, policy, server string
	var models list
	var vram, ctxSize, slots int
	fs := flag.NewFlagSet("orcaport", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&config, "config", "", "設定ファイル")
	fs.StringVar(&policy, "policy", "", "規則")
	fs.StringVar(&server, "server", "", "llama-server の場所")
	fs.Var(&models, "model", "モデル")
	fs.IntVar(&vram, "vram", 0, "VRAM(MB)")
	fs.IntVar(&ctxSize, "ctx", 8192, "1スロットの文脈長")
	fs.IntVar(&slots, "slots", 1, "同時実行数")

	// フラグはコマンドの前後どちらでもよい
	var words []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprintln(stdout, usage)
				return nil
			}
			return fmt.Errorf("%w\n%s", err, usage)
		}
		if args = fs.Args(); len(args) == 0 {
			break
		}
		words, args = append(words, args[0]), args[1:]
	}
	cmd := "serve"
	if len(words) > 0 {
		cmd, words = words[0], words[1:]
	}
	takes := map[string]bool{"queue": true, "key": true, "devices": true, "app": true, "remote": true, "autostart": true}
	if !takes[cmd] && len(words) > 0 {
		return fmt.Errorf("余分な引数があります: %v\n%s", words, usage)
	}
	if cmd == "version" {
		fmt.Fprintln(stdout, version)
		return nil
	}

	explicit := config != ""
	if config == "" {
		dir, err := app.DefaultDir()
		if err != nil {
			return err
		}
		config = filepath.Join(dir, "config.json")
	}
	// 動作中の本体の場所は設定ファイルから分かる
	c := client{base: "http://127.0.0.1:" + strconv.Itoa(app.DefaultPort)}
	if cfg, err := app.ReadServeConfig(config); err == nil {
		c.base = "http://" + cfg.Addr()
	}
	switch cmd {
	case "status":
		return c.status(stdout)
	case "queue":
		return c.queue(stdout, words)
	case "app":
		return c.app(stdout, words)
	case "devices":
		return c.devices(stdout, words)
	case "remote":
		return c.remote(stdout, words)
	case "key":
		return keyCommand(ctx, config, words, stdin, stdout, stderr)
	case "doctor":
		return doctor(ctx, config, stdout)
	case "autostart":
		return autostart(config, explicit, words, stdout)
	case "init":
		return initConfig(stdout, config, server, models, vram, ctxSize, slots)
	case "serve":
	default:
		return fmt.Errorf("不明なコマンド %q\n%s", cmd, usage)
	}

	// 設定が無ければモデルの無い状態で始め、画面で用意してもらう
	load := func() (app.Config, error) {
		cfg, err := app.LoadServeConfig(config)
		if err == nil && policy != "" {
			cfg.Policy = sched.PolicyKind(policy)
		}
		return cfg, err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	// 二重起動を、何も始めないうちに調べる
	l, err := net.Listen("tcp4", cfg.Addr())
	if err != nil {
		return fmt.Errorf("%s で待ち受けできません。Orca Port がすでに動いているか、他のアプリが使っています: %w", cfg.Addr(), err)
	}
	return app.Serve(ctx, cfg, load, l, app.Options{Version: version, Console: stderr})
}

// initConfig は設定ファイルを作る。既存のファイルは変えない。
func initConfig(w io.Writer, path, server string, models []string, vram, ctxSize, slots int) error {
	// -server を省くと、通知領域から導入した llama-server を使う
	if server == "" {
		if _, err := os.Stat(app.EnginePath(filepath.Dir(path))); err == nil {
			server = app.EnginePath(filepath.Dir(path))
		}
	}
	if server == "" || len(models) == 0 {
		return errors.New("-server と -model を指定してください\n" + usage)
	}
	if vram == 0 {
		var err error
		if vram, err = gpuMemory(); err != nil {
			return fmt.Errorf("VRAMの量を調べられません。-vram で指定してください: %w", err)
		}
	}
	server, err := filepath.Abs(server)
	if err != nil {
		return err
	}
	var list []map[string]any
	for _, m := range models {
		name, file, ok := strings.Cut(m, "=")
		if !ok {
			name, file = strings.TrimSuffix(filepath.Base(m), filepath.Ext(m)), m
		}
		if file, err = filepath.Abs(file); err != nil {
			return err
		}
		st, err := os.Stat(file)
		if err != nil {
			return fmt.Errorf("モデルを開けません: %w", err)
		}
		list = append(list, map[string]any{
			"name": name, "path": file, "ctxSize": ctxSize, "slots": slots,
			"spec": map[string]any{"vramMB": app.EstimateVRAM(st.Size())},
		})
	}
	b, err := json.MarshalIndent(map[string]any{
		"engine":       map[string]any{"serverPath": server, "logDir": "logs", "portMin": app.PortMin, "portMax": app.PortMax, "models": list},
		"vramMB":       vram,
		"maxParallel":  slots,
		"policy":       sched.PolicyOrca,
		"defaultModel": list[0]["name"],
		"aliases":      map[string]string{},
		"recordFile":   "records.jsonl",
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s はすでにあります。上書きしません", path)
	}
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if _, err := app.LoadConfig(path); err != nil {
		os.Remove(path) // 今作ったものだけを消す
		return err
	}
	fmt.Fprintf(w, "設定を作りました: %s\nVRAMの見積もり(spec.vramMB)はファイルの大きさからの概算です。必要なら直してください。\n", path)
	return nil
}

func gpuMemory() (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	gpus, err := hostmon.ReadGPUs(ctx)
	if err != nil {
		return 0, err
	}
	if gpus[0].MemTotalMB == nil {
		return 0, errors.New("nvidia-smi がVRAMの量を返しません")
	}
	return *gpus[0].MemTotalMB, nil
}
