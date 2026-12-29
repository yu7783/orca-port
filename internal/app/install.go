package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/core"
	"orcaport/internal/engineget"
)

var engineKinds = []engineget.Kind{engineget.CUDA13, engineget.CUDA12, engineget.Vulkan, engineget.CPU}

// installer は llama-server の導入を1つずつ行う。
type installer struct {
	mu     sync.Mutex
	state  admin.InstallState
	cancel context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

func (i *installer) get() admin.InstallState {
	i.mu.Lock()
	defer i.mu.Unlock()
	s := i.state
	if s.State == "" {
		s.State = "idle"
	}
	return s
}

func (i *installer) close() {
	i.mu.Lock()
	i.closed = true
	if i.cancel != nil {
		i.cancel()
	}
	i.mu.Unlock()
	i.wg.Wait()
}

func (a *App) plan(kind string) (engineget.Plan, string, error) {
	newPlan := a.opts.EnginePlan
	if newPlan == nil {
		newPlan = engineget.NewPlan
	}
	if kind == "" {
		detect := a.opts.DetectEngine
		if detect == nil {
			detect = engineget.Detect
		}
		kind = string(detect(context.Background()))
	}
	if !slices.Contains(engineKinds, engineget.Kind(kind)) {
		return engineget.Plan{}, "", admin.NewError(400, "value_invalid", "知らない種類です")
	}
	p, err := newPlan(engineget.Kind(kind))
	if err != nil {
		return engineget.Plan{}, "", admin.NewError(400, "unsupported", err.Error())
	}
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return p, hex.EncodeToString(sum[:16]), nil
}

func (x api) EnginePlan(kind string) (admin.EnginePlan, error) {
	p, id, err := x.a.plan(kind)
	if err != nil {
		return admin.EnginePlan{}, err
	}
	out := admin.EnginePlan{ID: id, Tag: p.Tag, Kind: string(p.Kind), Total: p.Total(), Files: []admin.PlanFile{}, Licenses: []string{"llama.cpp"}}
	for _, k := range engineKinds {
		out.Kinds = append(out.Kinds, string(k))
	}
	for _, f := range p.Files {
		out.Files = append(out.Files, admin.PlanFile{Name: f.Name, URL: p.URL(f), Size: f.Size})
	}
	if p.Kind == engineget.CUDA13 || p.Kind == engineget.CUDA12 {
		out.Licenses = append(out.Licenses, "cuda")
	}
	return out, nil
}

// InstallEngine は利用者が確認した内容と同じ場合だけ取得を始める。
func (x api) InstallEngine(planID, kind string) error {
	a := x.a
	if kind == "" {
		return admin.NewError(400, "value_invalid", "種類を指定してください")
	}
	p, id, err := a.plan(kind)
	if err != nil {
		return err
	}
	if id != planID {
		return admin.NewError(409, "plan_changed", "取得する内容が、確認した内容と違います。読み直して確認してください")
	}
	i := &a.install
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.state.State == "running" || i.closed {
		return admin.NewError(409, "installing", "導入はすでに進んでいます")
	}
	ctx, cancel := context.WithCancel(context.Background())
	i.cancel = cancel
	i.state = admin.InstallState{State: "running", Total: p.Total()}
	i.wg.Go(func() { a.runInstall(ctx, cancel, p) })
	return nil
}

func (a *App) runInstall(ctx context.Context, cancel context.CancelFunc, p engineget.Plan) {
	defer cancel()
	i := &a.install
	var last time.Time
	in := &engineget.Installer{
		Root: filepath.Join(a.cfg.Dir, "engine"), Client: a.opts.Download, Probe: a.opts.ProbeEngine,
		Switch: func() func() { return a.releaseEngine(ctx) },
		Progress: func(done, total int64) {
			i.mu.Lock()
			i.state.Done, i.state.Total = done, total
			i.mu.Unlock()
			if time.Since(last) > 300*time.Millisecond {
				last = time.Now()
				a.broadcast()
			}
		},
	}
	a.log.Printf("llama-server %s (%s) の取得を始めます", p.Tag, p.Kind)
	err := in.Install(ctx, p, func(engineget.Plan) bool { return true })
	if err == nil {
		err = a.useInstalledEngine()
	}
	i.mu.Lock()
	switch {
	case err == nil:
		i.state = admin.InstallState{State: "done", Done: p.Total(), Total: p.Total()}
	case errors.Is(err, context.Canceled):
		i.state = admin.InstallState{State: "cancelled"}
	default:
		i.state = admin.InstallState{State: "failed", Error: err.Error()}
		a.log.Printf("llama-server を導入できません: %v", err)
	}
	i.mu.Unlock()
	a.forgetSetup()
	a.broadcast()
}

// releaseEngine は版を入れ替える間、llama-server を止める。
func (a *App) releaseEngine(ctx context.Context) (resume func()) {
	m, ok := a.engine.(core.Manual)
	if !ok {
		return func() {}
	}
	paused := a.engine.Snapshot().Paused
	a.engine.Pause(true)
	for end := time.Now().Add(5 * time.Minute); ctx.Err() == nil && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		busy := false
		for _, info := range a.engine.Models() {
			if !a.remotes[info.Spec.Name] && (info.State == core.ModelReady || info.State == core.ModelLoading) {
				busy = m.UnloadModel(ctx, info.Spec.Name) != nil || busy
			}
		}
		if !busy {
			break
		}
	}
	return func() { a.engine.Pause(paused) }
}

// useInstalledEngine は、指定先に llama-server が無ければ導入した版を使うようにする。
// 指定先を画面から受け取ることはない。
func (a *App) useInstalledEngine() error {
	return editConfig(a.cfg.Path, func(c *rawConfig) error {
		var path string
		json.Unmarshal(c.engine["serverPath"], &path)
		if path == "" {
			return nil
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(a.cfg.Dir, path)
		}
		if !isFile(path) {
			delete(c.engine, "serverPath")
		}
		return nil
	})
}

func (a *App) forgetSetup() {
	a.setup.mu.Lock()
	a.setup.at = time.Time{}
	a.setup.mu.Unlock()
}

func (x api) CancelInstall() {
	i := &x.a.install
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cancel != nil {
		i.cancel()
	}
}

func engineInfo(c Config) admin.EngineInfo {
	info := admin.EngineInfo{Path: c.Engine.ServerPath, Found: isFile(c.Engine.ServerPath),
		Custom: !strings.EqualFold(filepath.Clean(c.Engine.ServerPath), EnginePath(c.Dir)), Supported: runtime.GOOS == "windows" && runtime.GOARCH == "amd64"}
	if b, err := os.ReadFile(filepath.Join(c.Dir, "engine", "current", "version.txt")); err == nil && !info.Custom {
		info.Version = strings.TrimSpace(string(b[:min(len(b), 100)]))
	}
	return info
}
