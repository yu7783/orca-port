package app

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"orcaport/internal/backend"
	"orcaport/internal/core"
	"orcaport/internal/hostmon"
)

// defaultVRAMMB は GPU を調べられない場合の見積もり。
const defaultVRAMMB = 8192

func detectVRAM() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if gpus, err := hostmon.ReadGPUs(ctx); err == nil && len(gpus) > 0 && gpus[0].MemTotalMB != nil {
		return *gpus[0].MemTotalMB
	}
	return defaultVRAMMB
}

// engineSignature はエンジンの作り直しが要る構成。ファイルの有無も含める。
func engineSignature(c Config) string {
	type model struct {
		Name, Path     string
		GPULayers      *int
		CtxSize, Slots int
		Args           []string
		Found          bool
	}
	v := struct {
		Server string
		Found  bool
		Models []model
	}{Models: []model{}}
	if len(c.Engine.Models) > 0 {
		v.Server, v.Found = c.Engine.ServerPath, isFile(c.Engine.ServerPath)
	}
	for _, m := range c.Engine.Models {
		v.Models = append(v.Models, model{m.Name, m.Path, m.GPULayers, m.CtxSize, m.Slots, m.ExtraArgs, isFile(m.Path)})
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// localBackends は使えるモデルを llama-server に、足りないファイルがあるモデルを
// 理由を返すだけの代わりに割り当てる。
func (a *App) localBackends() ([]core.Backend, map[string]int64, error) {
	cfg := a.cfg.Engine
	missing := &unavailable{events: make(chan core.Event)}
	var usable []backend.ModelConfig
	server := isFile(cfg.ServerPath)
	for _, m := range cfg.Models {
		switch {
		case !server:
			missing.add(m, "llama-server が見つかりません")
		case !isFile(m.Path):
			missing.add(m, "モデルのファイルが見つかりません")
		default:
			usable = append(usable, m)
		}
	}
	var parts []core.Backend
	sizes := map[string]int64{}
	if len(usable) > 0 {
		cfg.Models = usable
		llama, err := backend.New(cfg)
		if err != nil {
			return nil, nil, err
		}
		parts = append(parts, llama)
		for _, m := range llama.Models() {
			sizes[m.Spec.Name] = m.SizeBytes
		}
	}
	if len(missing.models) > 0 {
		parts = append(parts, missing)
	}
	return parts, sizes, nil
}

func closeBackends(parts []core.Backend) {
	for _, p := range parts {
		p.Close()
	}
}

// unavailable は今は動かせないモデル。
type unavailable struct {
	models []core.ModelInfo
	events chan core.Event
	closed bool
}

func (u *unavailable) add(m backend.ModelConfig, reason string) {
	spec := m.Spec
	spec.Name, spec.Slots = m.Name, m.Slots
	u.models = append(u.models, core.ModelInfo{Spec: spec, Path: m.Path, CtxSize: m.CtxSize, State: core.ModelFailed, LastError: reason})
}

func (u *unavailable) Models() []core.ModelInfo { return slices.Clone(u.models) }

func (u *unavailable) err(name string) error {
	for _, m := range u.models {
		if m.Spec.Name == name {
			return &core.EngineError{Model: name, Reason: m.LastError}
		}
	}
	return &core.EngineError{Model: name, Reason: "モデルは登録されていません"}
}

func (u *unavailable) Load(_ context.Context, name string) (time.Duration, error) {
	return 0, u.err(name)
}
func (u *unavailable) Unload(context.Context, string) error { return nil }
func (u *unavailable) Do(_ context.Context, name, _ string, _ http.Header, _ []byte) (*http.Response, error) {
	return nil, u.err(name)
}
func (u *unavailable) Events() <-chan core.Event { return u.events }

func (u *unavailable) Close() error {
	if !u.closed {
		u.closed = true
		close(u.events)
	}
	return nil
}
