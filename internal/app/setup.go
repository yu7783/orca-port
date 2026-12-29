package app

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/core"
	"orcaport/internal/lease"
)

type setupCache struct {
	mu    sync.Mutex
	at    time.Time
	setup admin.Setup
}

// checkSetup は足りないファイルと、モデルごとのエラーの符号を返す。
func (a *App) checkSetup() (*admin.Setup, map[string]string) {
	c := &a.setup
	c.mu.Lock()
	// 状態は何度も送るので、ファイルの確認は間を空ける
	if time.Since(c.at) > 2*time.Second {
		cfg := a.diskConfig()
		c.setup = admin.Setup{EngineFound: isFile(cfg.Engine.ServerPath), MissingModels: []string{}}
		for _, m := range cfg.Engine.Models {
			if !isFile(m.Path) {
				c.setup.MissingModels = append(c.setup.MissingModels, m.Name)
			}
		}
		c.setup.FirstRun = len(cfg.Engine.Models)+len(cfg.Cloud.Models) == 0
		c.setup.NeedsRestart = engineSignature(cfg) != a.applied
		c.at = time.Now()
	}
	s := c.setup
	s.MissingModels = slices.Clone(s.MissingModels)
	c.mu.Unlock()

	codes := map[string]string{}
	for _, m := range lease.Hide(a.engine).Models() {
		name := m.Spec.Name
		switch {
		case m.LastError == "" && m.State != core.ModelFailed, a.remotes[name]:
		case !s.EngineFound:
			codes[name] = "engine_missing"
		case slices.Contains(s.MissingModels, name):
			codes[name] = "model_missing"
		default:
			codes[name] = errorCode(m.LastError)
		}
	}
	maps.DeleteFunc(codes, func(_, v string) bool { return v == "" })
	return &s, codes
}

// errorCode は失敗の文を、画面で訳すための符号にする。分からなければ空。
func errorCode(msg string) string {
	switch {
	case msg == "":
		return ""
	case msg == core.ErrCancelled.Error():
		return "cancelled"
	case msg == core.ErrClosed.Error():
		return "closed"
	case strings.Contains(msg, "再起動を止めています"):
		return "cooldown"
	case strings.Contains(msg, "予期せず終了"):
		return "crashed"
	case strings.Contains(msg, "登録されていません"):
		return "unknown_model"
	case strings.Contains(msg, "読み込め"), strings.Contains(msg, "起動"):
		return "load_failed"
	}
	return ""
}

// diskConfig は今の config.json。読めなければ起動時の値。
func (a *App) diskConfig() Config {
	if a.cfg.Path != "" {
		if c, err := ReadServeConfig(a.cfg.Path); err == nil {
			return c
		}
	}
	return a.cfg
}
