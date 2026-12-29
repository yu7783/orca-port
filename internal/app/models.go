package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"orcaport/internal/admin"
	"orcaport/internal/hostmon"
	"orcaport/internal/lease"
)

const (
	maxPathLen = 1024
	maxNameLen = 100
)

var configMu sync.Mutex

// rawConfig は config.json を、知らない形を作らずに書き換えるための形。
type rawConfig struct {
	top, engine map[string]json.RawMessage
	models      []map[string]json.RawMessage
}

// editConfig は書き換えた内容を検証してから置き換える。壊れた設定は書き換えない。
func editConfig(path string, edit func(*rawConfig) error) error {
	configMu.Lock()
	defer configMu.Unlock()
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		b = []byte("{}")
	case err != nil:
		return admin.NewError(500, "internal", "設定ファイルを読めません")
	default:
		if _, err := LoadServeConfig(path); err != nil {
			return admin.NewError(409, "config_invalid", err.Error())
		}
	}
	c := rawConfig{top: map[string]json.RawMessage{}, engine: map[string]json.RawMessage{}}
	if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &c.top); err != nil {
		return admin.NewError(409, "config_invalid", "設定ファイルの書き方が不正です")
	}
	// 項目名は大文字と小文字を区別せずに読まれるので、書き換える項目は名前をそろえる
	normalize := func(m map[string]json.RawMessage, names ...string) {
		for k, v := range m {
			for _, n := range names {
				if k != n && strings.EqualFold(k, n) {
					delete(m, k)
					m[n] = v
				}
			}
		}
	}
	normalize(c.top, "engine", "aliases", "defaultModel", "capabilities")
	if raw := c.top["engine"]; raw != nil {
		json.Unmarshal(raw, &c.engine)
	}
	if c.engine == nil {
		c.engine = map[string]json.RawMessage{}
	}
	normalize(c.engine, "serverPath", "models")
	if raw := c.engine["models"]; raw != nil {
		json.Unmarshal(raw, &c.models)
	}
	if err := edit(&c); err != nil {
		return err
	}
	if c.models == nil {
		c.models = []map[string]json.RawMessage{}
	}
	c.engine["models"], _ = json.Marshal(c.models)
	c.top["engine"], _ = json.Marshal(c.engine)
	out, err := json.MarshalIndent(c.top, "", "  ")
	if err != nil {
		return admin.NewError(500, "internal", "設定を書き出せません")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return admin.NewError(500, "internal", "設定を保存できません")
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return admin.NewError(500, "internal", "設定を保存できません")
	}
	defer os.Remove(tmp)
	if _, err := LoadServeConfig(tmp); err != nil {
		return admin.NewError(400, "value_invalid", err.Error())
	}
	if err := os.Rename(tmp, path); err != nil {
		return admin.NewError(500, "internal", "設定を保存できません")
	}
	return nil
}

func network(p string) bool { return strings.HasPrefix(strings.ReplaceAll(p, `\`, "/"), "//") }

// modelPath は貼り付けられたパスを確かめる。
func modelPath(input string) (string, error) {
	bad := func(code, msg string) (string, error) { return "", admin.NewError(400, code, msg) }
	p := strings.TrimSpace(input)
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' { // エクスプローラーの「パスのコピー」
		p = p[1 : len(p)-1]
	}
	switch {
	case p == "" || len(p) > maxPathLen || strings.ContainsFunc(p, unicode.IsControl):
		return bad("path_invalid", "パスが空か、長すぎるか、使えない文字があります")
	// ネットワークの場所は、調べるだけで外へ接続するので先に断る
	case network(p):
		return bad("path_network", "ネットワークの場所は指定できません。このPCのドライブに置いてください")
	case !filepath.IsAbs(p):
		return bad("path_relative", `ドライブから始まる絶対パスで指定してください(例: D:\models\a.gguf)`)
	}
	p = filepath.Clean(p)
	if target, err := os.Readlink(p); err == nil && network(target) {
		return bad("path_network", "ネットワークの場所は指定できません。このPCのドライブに置いてください")
	}
	if !strings.EqualFold(filepath.Ext(p), ".gguf") {
		return bad("not_gguf", "拡張子が .gguf のファイルを指定してください")
	}
	st, err := os.Stat(p)
	switch {
	case err != nil:
		return bad("path_missing", "ファイルがありません")
	case !st.Mode().IsRegular():
		return bad("path_invalid", "通常のファイルを指定してください")
	}
	return p, nil
}

func inspect(input string) (string, ggufInfo, int64, error) {
	p, err := modelPath(input)
	if err != nil {
		return "", ggufInfo{}, 0, err
	}
	info, size, err := readGGUF(p)
	switch {
	case errors.Is(err, errNotGGUF):
		return "", info, 0, admin.NewError(400, "not_gguf", "GGUF ファイルではありません")
	case err != nil:
		return "", info, 0, admin.NewError(400, "gguf_broken", "GGUF ファイルが壊れているか、対応していない形式です")
	}
	return p, info, size, nil
}

// modelName は表示名から登録名にできる形を作る。
func modelName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return '-'
		case unicode.IsControl(r) || strings.ContainsRune(`<>:"/\|?*@`, r):
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60])
	}
	return strings.Trim(s, ".-")
}

func validName(name string) bool {
	return name != "" && len([]rune(name)) <= maxNameLen && name == strings.TrimSpace(name) && name != "." && name != ".." &&
		!strings.ContainsFunc(name, unicode.IsControl) && !strings.ContainsAny(name, `<>"\|?*`) && !lease.Hidden(name)
}

func (a *App) freeVRAM() *int {
	stats, ok := a.sampler.Latest()
	gpus := stats.GPUs
	if !ok || len(gpus) == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		gpus, _ = hostmon.ReadGPUs(ctx)
	}
	if len(gpus) == 0 || gpus[0].MemTotalMB == nil || gpus[0].MemUsedMB == nil {
		return nil
	}
	v := max(*gpus[0].MemTotalMB-*gpus[0].MemUsedMB, 0)
	return &v
}

// suggest は文脈長と GPU に載せる層数の初期値を決める。層数の nil は llama-server の自動。
func suggest(info ggufInfo, sizeMB int, free *int) (ctxSize int, layers *int) {
	ctxSize = 8192
	budget := 0
	if free != nil {
		budget = *free
		if budget < sizeMB*12/10+1024 {
			ctxSize = 4096
		}
		if need := sizeMB*12/10 + 512; budget < need && info.Layers > 0 {
			n := info.Layers * max(budget-512, 0) / max(need-512, 1)
			layers = &n
		}
	}
	if info.CtxLength > 0 {
		ctxSize = min(ctxSize, info.CtxLength)
	}
	return max(ctxSize, 256), layers
}

func (x api) InspectModel(input string) (admin.ModelProbe, error) {
	p, info, size, err := inspect(input)
	if err != nil {
		return admin.ModelProbe{}, err
	}
	out := admin.ModelProbe{Path: p, SizeBytes: size, Arch: info.Arch, CtxLength: info.CtxLength, Layers: info.Layers,
		Slots: 1, FreeVRAMMB: x.a.freeVRAM(), Capabilities: info.capabilities()}
	if out.Name = modelName(info.Name); out.Name == "" {
		out.Name = modelName(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)))
	}
	out.CtxSize, out.GPULayers = suggest(info, int(size>>20), out.FreeVRAMMB)
	return out, nil
}

func field(name string, m map[string]json.RawMessage) string {
	var s string
	json.Unmarshal(m[name], &s)
	return s
}

// AddModel は登録する。受け取るのはモデルのファイルと数値だけ。
func (x api) AddModel(q admin.ModelAdd) error {
	a := x.a
	p, info, size, err := inspect(q.Path)
	if err != nil {
		return err
	}
	bad := func(code, msg string) error { return admin.NewError(400, code, msg) }
	if q.Slots == 0 {
		q.Slots = 1
	}
	switch {
	case !validName(q.Name):
		return bad("name_invalid", "名前が空か、長すぎるか、使えない文字があります")
	case q.CtxSize < 256 || q.CtxSize > 1<<20:
		return bad("value_invalid", fmt.Sprintf("文脈長は256から%dで指定してください", 1<<20))
	case q.Slots < 1 || q.Slots > 16:
		return bad("value_invalid", "同時実行数は1から16で指定してください")
	case q.GPULayers != nil && (*q.GPULayers < 0 || *q.GPULayers > 10000):
		return bad("value_invalid", "GPUに載せる層数は0から10000で指定してください")
	}
	sizeMB := int(size >> 20)
	vram := EstimateVRAM(size)
	if q.GPULayers != nil && info.Layers > 0 && *q.GPULayers < info.Layers {
		vram = sizeMB*12/10**q.GPULayers/info.Layers + 512
	}
	err = editConfig(a.cfg.Path, func(c *rawConfig) error {
		var aliases map[string]string
		json.Unmarshal(c.top["aliases"], &aliases)
		taken := aliases[q.Name] != "" || aliases[strings.TrimSuffix(q.Name, ":latest")] != ""
		registered := map[string]bool{}
		for _, m := range c.models {
			registered[strings.ToLower(field("name", m))] = true
		}
		for _, m := range a.cfg.Cloud.Models {
			registered[strings.ToLower(m.Name)] = true
		}
		if taken || hasModel(registered, strings.ToLower(q.Name)) {
			return bad("name_taken", "この名前はすでに使われています")
		}
		entry := map[string]any{"name": q.Name, "path": p, "ctxSize": q.CtxSize, "slots": q.Slots, "spec": map[string]any{"vramMB": vram}}
		if q.GPULayers != nil {
			entry["gpuLayers"] = *q.GPULayers
		}
		b, _ := json.Marshal(entry)
		var raw map[string]json.RawMessage
		json.Unmarshal(b, &raw)
		c.models = append(c.models, raw)
		if field("defaultModel", c.top) == "" && !slices.Contains(info.capabilities(), "embedding") {
			c.top["defaultModel"], _ = json.Marshal(q.Name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	a.log.Printf("モデル %s を登録しました", safe(q.Name))
	a.forgetSetup()
	a.broadcast()
	return nil
}

// RemoveModel は登録だけを外す。ファイルは消さない。
func (x api) RemoveModel(name string) error {
	a := x.a
	for _, j := range a.engine.Snapshot().Jobs {
		if j.Model == name {
			return admin.NewError(409, "model_busy", "このモデルの依頼が残っています。終わるか取り消してから外してください")
		}
	}
	err := editConfig(a.cfg.Path, func(c *rawConfig) error {
		n := len(c.models)
		c.models = slices.DeleteFunc(c.models, func(m map[string]json.RawMessage) bool { return field("name", m) == name })
		if len(c.models) == n {
			return admin.NewError(404, "not_found", "そのモデルは登録されていません")
		}
		var aliases map[string]string
		json.Unmarshal(c.top["aliases"], &aliases)
		removed := []string{name}
		for alias, to := range aliases {
			if strings.TrimSuffix(to, ":latest") == strings.TrimSuffix(name, ":latest") {
				delete(aliases, alias)
				removed = append(removed, alias)
			}
		}
		if aliases != nil {
			c.top["aliases"], _ = json.Marshal(aliases)
		}
		if slices.Contains(removed, field("defaultModel", c.top)) {
			delete(c.top, "defaultModel")
			if len(c.models) > 0 {
				c.top["defaultModel"], _ = json.Marshal(field("name", c.models[0]))
			}
		}
		var caps map[string][]string
		if json.Unmarshal(c.top["capabilities"], &caps) == nil && caps != nil {
			delete(caps, name)
			c.top["capabilities"], _ = json.Marshal(caps)
		}
		return nil
	})
	if err != nil {
		return err
	}
	a.log.Printf("モデル %s の登録を外しました", safe(name))
	a.forgetSetup()
	a.broadcast()
	return nil
}

func (x api) SetupView() admin.SetupView {
	a := x.a
	cfg := a.diskConfig()
	v := admin.SetupView{Engine: engineInfo(cfg), Install: a.install.get(), Models: []admin.SetupModel{},
		DefaultModel: cfg.DefaultModel, NeedsRestart: engineSignature(cfg) != a.applied, Restart: a.restartState(), ConfigPath: cfg.Path}
	for _, m := range cfg.Engine.Models {
		v.Models = append(v.Models, admin.SetupModel{Name: m.Name, Path: m.Path, CtxSize: m.CtxSize, GPULayers: m.GPULayers,
			Slots: m.Slots, Missing: !isFile(m.Path)})
	}
	return v
}

// capabilities はモデルの能力を調べる。分からないものは無いとする。
func (a *App) capabilities() {
	a.caps = map[string][]string{}
	for _, m := range a.cfg.Engine.Models {
		var c []string
		if isFile(m.Path) {
			if info, _, err := readGGUF(m.Path); err == nil {
				c = info.capabilities()
			}
		}
		if slices.ContainsFunc(m.ExtraArgs, func(s string) bool { return strings.HasPrefix(s, "--mmproj") }) {
			c = append(c, "vision")
		}
		a.caps[m.Name] = c
	}
	for name, c := range a.cfg.Capabilities {
		a.caps[name] = slices.Clone(c)
	}
}
