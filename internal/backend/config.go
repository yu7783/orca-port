// Package backend は llama-server のプロセスを管理し、core.Backend を実装する。
package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"orcaport/internal/sched"
)

// Duration は JSON で "30s" や "5m" と書く時間。
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("時間は \"30s\" のような文字列で指定してください: %s", b)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("時間の書き方が不正です: %q", s)
	}
	*d = Duration(v)
	return nil
}

// Config はエンジンの設定。時間と大きさのゼロ値は既定値を使う。
type Config struct {
	ServerPath   string        `json:"serverPath"`
	LogDir       string        `json:"logDir"`
	PortMin      int           `json:"portMin"`
	PortMax      int           `json:"portMax"`
	StartTimeout Duration      `json:"startTimeout"` // 既定 5m
	FailWindow   Duration      `json:"failWindow"`   // この間に3回失敗したら止める。既定 5m
	FailCooldown Duration      `json:"failCooldown"` // 止めてから再び試すまで。既定 5m
	LogMaxBytes  int64         `json:"logMaxBytes"`  // 既定 10MiB。古い分は .log.1 に1世代残す
	Models       []ModelConfig `json:"models"`
}

// ModelConfig はモデルごとの設定。
type ModelConfig struct {
	Name      string
	Path      string
	GPULayers *int // nil は llama-server の自動
	CtxSize   int  // 1スロットあたり
	Slots     int
	ExtraArgs []string
	Spec      sched.ModelSpec // Name と Slots は上の値で埋める
}

type modelJSON struct {
	Name      string   `json:"name"`
	Path      string   `json:"path"`
	GPULayers *int     `json:"gpuLayers"`
	CtxSize   int      `json:"ctxSize"`
	Slots     int      `json:"slots"`
	ExtraArgs []string `json:"extraArgs"`
	Spec      struct {
		VRAMMB       int      `json:"vramMB"`
		LoadTime     Duration `json:"loadTime"`
		PrefillTPS   float64  `json:"prefillTPS"`
		GenerateTPS  float64  `json:"generateTPS"`
		DefaultOutTk int      `json:"defaultOutTokens"`
	} `json:"spec"`
}

func (m *ModelConfig) UnmarshalJSON(b []byte) error {
	var j modelJSON
	if err := strictDecode(b, &j); err != nil {
		return err
	}
	*m = ModelConfig{
		Name: j.Name, Path: j.Path, GPULayers: j.GPULayers, CtxSize: j.CtxSize,
		Slots: j.Slots, ExtraArgs: j.ExtraArgs,
		Spec: sched.ModelSpec{
			Name: j.Name, Slots: j.Slots, VRAMMB: j.Spec.VRAMMB,
			LoadTime: time.Duration(j.Spec.LoadTime), PrefillTPS: j.Spec.PrefillTPS,
			GenerateTPS: j.Spec.GenerateTPS, DefaultOutTk: j.Spec.DefaultOutTk,
		},
	}
	return nil
}

func strictDecode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// LoadConfig は JSON を読み、検証する。相対パスは設定ファイルの場所から解く。
func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("設定ファイルを読めません: %w", err)
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) // メモ帳などが付ける BOM
	if err := strictDecode(b, &c); err != nil {
		return c, fmt.Errorf("設定ファイル %s の書き方が不正です: %w", path, err)
	}
	dir := filepath.Dir(path)
	abs := func(p *string) {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	abs(&c.ServerPath)
	abs(&c.LogDir)
	for i := range c.Models {
		abs(&c.Models[i].Path)
	}
	return c, c.Validate()
}

// 設定項目が受け持つ引数、会話の本文をログやディスクに出す引数、外部操作を許す引数。
var forbiddenArgs = map[string]bool{}

func init() {
	for _, a := range strings.Fields(`-m --model -mu --model-url -hf -hfr --hf-repo --models-dir --models-preset
		--host --port --reuse-port --api-prefix --api-key --api-key-file --cors-origins --cors-methods --cors-headers --cors-credentials --no-cors-credentials --ssl-key-file --ssl-cert-file --connect
		-c --ctx-size -np --parallel -ngl --gpu-layers --n-gpu-layers
		-kvu --kv-unified -no-kvu --no-kv-unified --kv-unified-per-slot
		-v --verbose --log-verbose -lv --verbosity --log-verbosity --log-file --log-prompts-dir
		--slots --slot-save-path --ui --webui
		--tools --tools-runtime -ag --agent --mcp-servers-config --mcp-servers-json --ui-mcp-proxy --webui-mcp-proxy`) {
		forbiddenArgs[a] = true
	}
}

func forbiddenArg(a string) bool {
	name, _, _ := strings.Cut(a, "=")
	if strings.HasPrefix(name, "--") {
		name = strings.ReplaceAll(name, "_", "-") // llama-server は _ も受け付ける
	}
	return forbiddenArgs[name]
}

// logName はモデル名をログのファイル名にする。
func logName(model string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, model) + ".log"
}

func checkFile(p string) error {
	st, err := os.Stat(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return errors.New("ファイルがありません")
	case err != nil:
		return err
	case st.IsDir():
		return errors.New("ファイルではなくフォルダです")
	}
	return nil
}

// Validate は不正な値と存在しないファイルを拒否する。問題はまとめて返す。
func (c Config) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.ServerPath == "" {
		bad("serverPath がありません")
	} else if err := checkFile(c.ServerPath); err != nil {
		bad("serverPath %q: %v", c.ServerPath, err)
	}
	if c.LogDir == "" {
		bad("logDir がありません")
	}
	if c.PortMin < 1 || c.PortMax > 65535 || c.PortMin > c.PortMax {
		bad("ポートの範囲が不正です(portMin=%d, portMax=%d)", c.PortMin, c.PortMax)
	}
	if c.StartTimeout < 0 || c.FailWindow < 0 || c.FailCooldown < 0 || c.LogMaxBytes < 0 {
		bad("時間とログの大きさに負の値は指定できません")
	}
	if len(c.Models) == 0 {
		bad("models が空です")
	}
	names, logs := map[string]bool{}, map[string]bool{}
	for i, m := range c.Models {
		who := fmt.Sprintf("モデル %q", m.Name)
		if strings.TrimSpace(m.Name) == "" {
			bad("models[%d]: name がありません", i)
		} else if names[m.Name] {
			bad("%s: 名前が重複しています", who)
		} else if l := strings.ToLower(logName(m.Name)); logs[l] {
			bad("%s: ログのファイル名が他のモデルと重なります", who)
		} else {
			names[m.Name], logs[l] = true, true
		}
		if m.Path == "" {
			bad("%s: path がありません", who)
		} else if err := checkFile(m.Path); err != nil {
			bad("%s: path %q: %v", who, m.Path, err)
		}
		if m.GPULayers != nil && *m.GPULayers < 0 {
			bad("%s: gpuLayers は0以上にしてください", who)
		}
		if m.Slots < 1 || m.Slots > 256 {
			bad("%s: slots は1から256にしてください", who)
		}
		if m.CtxSize < 1 || m.CtxSize > 1<<24 {
			bad("%s: ctxSize(1スロットあたり)は1から%dにしてください", who, 1<<24)
		}
		s := m.Spec
		if s.VRAMMB < 0 || s.LoadTime < 0 || s.PrefillTPS < 0 || s.GenerateTPS < 0 || s.DefaultOutTk < 0 {
			bad("%s: spec に負の値は指定できません", who)
		}
		for _, a := range m.ExtraArgs {
			if forbiddenArg(a) {
				bad("%s: extraArgs の %q は指定できません(設定項目で指定するか、本文の記録や外部操作につながる引数です)", who, a)
			}
		}
	}
	return errors.Join(errs...)
}
