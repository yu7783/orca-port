// Package app は部品をまとめて1つのソフトにする。起動と終了の順番を受け持つ。
package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"orcaport/internal/backend"
	"orcaport/internal/cloud"
	"orcaport/internal/lease"
	"orcaport/internal/remote"
	"orcaport/internal/sched"
)

const (
	DefaultPort = 18100 // このPCの受け口。外部には公開しない
	PortMin     = 18110
	PortMax     = 18149
)

// Config は起動時の設定(config.json)。画面から変えられる値は settings.json が優先する。
type Config struct {
	Engine backend.Config `json:"engine"`

	Port       int `json:"port,omitempty"`       // 既定18100
	RemotePort int `json:"remotePort,omitempty"` // スマホの入口。既定18101

	VRAMMB             int                 `json:"vramMB"`
	VRAMReserve        float64             `json:"vramReserve"`
	MaxParallel        int                 `json:"maxParallel"`
	MaxRemote          int                 `json:"maxRemote"`
	IdleUnload         backend.Duration    `json:"idleUnload"`
	Policy             sched.PolicyKind    `json:"policy"`
	ReserveInteractive int                 `json:"reserveInteractive"`
	BundleIdle         backend.Duration    `json:"bundleIdle"`
	AgingAfter         backend.Duration    `json:"agingAfter"`
	ModelStickMax      backend.Duration    `json:"modelStickMax"`
	AppClass           map[string]appClass `json:"appClass"`

	Aliases      map[string]string `json:"aliases"`
	DefaultModel string            `json:"defaultModel"`
	RecordFile   string            `json:"recordFile"`   // 月ごとに 名前-YYYY-MM.jsonl に分ける
	RecordMonths int               `json:"recordMonths"` // 記録を残す月数。既定12
	RecordMaxMB  int               `json:"recordMaxMB"`  // 記録の合計の上限。既定100

	Cloud     cloud.Config      `json:"cloud"`     // クラウドの接続先とモデル
	KeyEnv    map[string]string `json:"keyEnv"`    // 接続先 → 鍵を読む環境変数名
	PriceFile string            `json:"priceFile"` // 価格表。空は同梱の値

	// Capabilities はモデルごとの能力("tools" "vision" "thinking" "insert" "embedding")。
	// 無いモデルは GGUF から分かる範囲を使い、分からないものは無いとする。
	Capabilities map[string][]string `json:"capabilities,omitempty"`

	Dir  string `json:"-"` // 設定ファイルのあるフォルダー。状態もここに置く
	Path string `json:"-"` // 設定ファイル
}

type appClass sched.Class

var appClasses = map[string]sched.Class{"background": sched.Background, "normal": sched.Normal, "interactive": sched.Interactive}

func (c *appClass) UnmarshalJSON(b []byte) error {
	var s string
	json.Unmarshal(b, &s)
	v, ok := appClasses[s]
	if !ok {
		return fmt.Errorf("appClass は background / normal / interactive で指定してください: %s", b)
	}
	*c = appClass(v)
	return nil
}

func className(c sched.Class) string {
	for n, v := range appClasses {
		if v == c {
			return n
		}
	}
	return "auto"
}

// DefaultDir は設定と記録の置き場所。
func DefaultDir() (string, error) {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		var err error
		if base, err = os.UserConfigDir(); err != nil {
			return "", fmt.Errorf("設定の置き場所が分かりません。-config で指定してください: %w", err)
		}
	}
	return filepath.Join(base, "OrcaPort"), nil
}

// EnginePath は通知領域の見張り役が llama-server を導入する場所。dir は設定のフォルダー。
func EnginePath(dir string) string {
	name := "llama-server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, "engine", "current", name)
}

// ReadConfig は読み込んで既定値を補う。内容は検証しない。
func ReadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("設定ファイル %s がありません。orcaport init で作ってください", path)
	}
	if err != nil {
		return c, fmt.Errorf("設定ファイルを読めません: %w", err)
	}
	return parseConfig(path, b)
}

// ReadServeConfig は本体の起動用。設定ファイルが無ければ、モデルの無い設定で始める。
func ReadServeConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return parseConfig(path, []byte("{}"))
	}
	if err != nil {
		return Config{}, fmt.Errorf("設定ファイルを読めません: %w", err)
	}
	return parseConfig(path, b)
}

// LoadServeConfig は読み込んで検証する。壊れた設定は作り直さずに理由を返す。
func LoadServeConfig(path string) (Config, error) {
	c, err := ReadServeConfig(path)
	if err != nil {
		return c, err
	}
	if err := c.Validate(); err != nil {
		return c, fmt.Errorf("設定ファイル %s に誤りがあります: %w", path, err)
	}
	return c, nil
}

func parseConfig(path string, b []byte) (Config, error) {
	var c Config
	d := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("設定ファイル %s の書き方が不正です: %w", path, err)
	}

	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return c, err
	}
	c.Dir, c.Path = dir, path
	abs := func(p *string, def string) {
		if *p == "" {
			*p = def
		}
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	abs(&c.Engine.ServerPath, EnginePath(dir))
	abs(&c.Engine.LogDir, "logs")
	abs(&c.RecordFile, "records.jsonl")
	abs(&c.PriceFile, "")
	for i := range c.Engine.Models {
		abs(&c.Engine.Models[i].Path, "")
	}
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	if c.Engine.PortMin == 0 && c.Engine.PortMax == 0 {
		c.Engine.PortMin, c.Engine.PortMax = PortMin, PortMax
	}
	def(&c.Port, DefaultPort)
	def(&c.RemotePort, remote.DefaultPort)
	def(&c.MaxParallel, 1)
	def(&c.RecordMonths, 12)
	def(&c.RecordMaxMB, 100)
	return c, nil
}

// LoadConfig は読み込んで検証する。相対パスは設定ファイルの場所から解く。
func LoadConfig(path string) (Config, error) {
	c, err := ReadConfig(path)
	if err != nil {
		return c, err
	}
	return c, c.Validate()
}

// Addr はこのPCの受け口。
func (c *Config) Addr() string { return "127.0.0.1:" + strconv.Itoa(c.Port) }

type noKeys struct{}

func (noKeys) Key(string) (string, error) { return "", errors.New("鍵がありません") }

// modelNames は登録した全モデル(クラウドを含む)。
func (c *Config) modelNames() map[string]bool {
	m := map[string]bool{}
	for _, x := range c.Engine.Models {
		m[x.Name] = true
	}
	for _, x := range c.Cloud.Models {
		m[x.Name] = true
	}
	return m
}

// 受け口は ":latest" の有無を区別しないので、同じ基準で調べる
func hasModel(registered map[string]bool, name string) bool {
	base := strings.TrimSuffix(name, ":latest")
	return registered[name] || registered[base] || registered[name+":latest"]
}

// checkNames は別名と既定のモデルを確かめ、項目ごとの理由を返す。
func checkNames(registered map[string]bool, aliases map[string]string, def string) map[string]string {
	bad := map[string]string{}
	for _, a := range slices.Sorted(maps.Keys(aliases)) {
		switch to := aliases[a]; {
		case a == "" || lease.Hidden(a):
			bad["aliases."+a] = fmt.Sprintf("%q は別名にできません", a)
		case hasModel(registered, a):
			bad["aliases."+a] = fmt.Sprintf("別名 %q が登録名と重なっています", a)
		case !hasModel(registered, to):
			bad["aliases."+a] = fmt.Sprintf("別名 %q の指すモデル %q は登録されていません", a, to)
		}
	}
	if def != "" && !hasModel(registered, def) && aliases[def] == "" {
		bad["defaultModel"] = fmt.Sprintf("defaultModel %q は登録されていません", def)
	}
	return bad
}

// Validate は不正な値を拒否する。
func (c *Config) Validate() error {
	// モデルが無ければエンジンは使わない。ファイルが無いことは起動後に画面で知らせるので、
	// ここでは値の誤りだけを調べる。
	if len(c.Engine.Models) > 0 {
		e := c.Engine
		self, err := os.Executable()
		if err != nil {
			return err
		}
		if !isFile(e.ServerPath) {
			e.ServerPath = self
		}
		e.Models = slices.Clone(e.Models)
		for i := range e.Models {
			if e.Models[i].Path != "" && !isFile(e.Models[i].Path) {
				e.Models[i].Path = self
			}
		}
		if err := e.Validate(); err != nil {
			return err
		}
	} else if c.Engine.PortMin < 1 || c.Engine.PortMax > 65535 || c.Engine.PortMin > c.Engine.PortMax {
		return fmt.Errorf("ポートの範囲が不正です(portMin=%d, portMax=%d)", c.Engine.PortMin, c.Engine.PortMax)
	}
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	for _, p := range []int{c.Port, c.RemotePort} {
		if p < 1 || p > 65535 {
			bad("ポート番号 %d が不正です", p)
		}
		if c.Engine.PortMin <= p && p <= c.Engine.PortMax {
			bad("engine のポート範囲に待受ポート %d を含められません", p)
		}
	}
	if c.Port == c.RemotePort {
		bad("port と remotePort を同じ値にできません(このPCの受け口は公開しません)")
	}
	if c.VRAMMB < 0 {
		bad("vramMB(使ってよいVRAMの総量、MB。0は自動)に負の値は指定できません")
	}
	seen := map[string]bool{}
	for _, m := range c.Engine.Models {
		seen[m.Name] = true
	}
	for _, m := range c.Cloud.Models {
		if seen[m.Name] {
			bad("モデル名 %q が重複しています", m.Name)
		}
		seen[m.Name] = true
	}
	for name := range seen {
		if lease.Hidden(name) {
			bad("モデル名 %q は予約されています", name)
		}
	}
	if len(c.Cloud.Providers)+len(c.Cloud.Models) > 0 {
		if b, err := cloud.New(c.Cloud, noKeys{}, cloud.Options{}); err != nil {
			bad("cloud: %v", err)
		} else {
			b.Close()
		}
	}
	names := checkNames(c.modelNames(), c.Aliases, c.DefaultModel)
	for _, k := range slices.Sorted(maps.Keys(names)) {
		bad("%s", names[k])
	}
	return errors.Join(errs...)
}

func isFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// EstimateVRAM はモデルファイルの大きさからの概算。実際より多めに見る。
func EstimateVRAM(sizeBytes int64) int { return int(sizeBytes>>20)*12/10 + 512 }

// schedConfig は sched の設定を作る。アプリの優先度は受け口の方針で渡すので入れない。
func (c *Config) schedConfig(sizes map[string]int64, remoteSpecs []sched.ModelSpec, idle time.Duration) sched.Config {
	s := sched.DefaultConfig()
	s.Policy = c.Policy // 空なら sched が orca にする
	s.VRAMMB, s.MaxParallel = c.VRAMMB, c.MaxParallel
	if c.VRAMReserve != 0 {
		s.VRAMReserve = c.VRAMReserve
	}
	if c.ReserveInteractive != 0 {
		s.ReserveInteractive = c.ReserveInteractive
	}
	set := func(d *time.Duration, v backend.Duration) {
		if v != 0 {
			*d = time.Duration(v)
		}
	}
	set(&s.BundleIdle, c.BundleIdle)
	if c.MaxRemote != 0 {
		s.MaxRemote = c.MaxRemote
	}
	set(&s.AgingAfter, c.AgingAfter)
	set(&s.ModelStickMax, c.ModelStickMax)
	if s.IdleUnload = idle; idle <= 0 {
		s.IdleUnload = -1
	}
	for _, m := range c.Engine.Models {
		spec := m.Spec
		spec.Name, spec.Slots = m.Name, m.Slots
		if spec.VRAMMB == 0 {
			// 0のままだと、どれとでも同居できる扱いになる
			spec.VRAMMB = EstimateVRAM(sizes[m.Name])
		}
		s.Models = append(s.Models, spec)
	}
	s.Models = append(s.Models, remoteSpecs...)
	s.Models = append(s.Models, lease.Spec(c.VRAMMB))
	return s
}
