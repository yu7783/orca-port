//go:build devserver

package main

import (
	"strings"
	"time"

	"orcaport/internal/admin"
)

var _ admin.SetupAPI = (*mock)(nil)

// setupMock は画面開発用の初回案内。-scenario setup では何も無い状態から始める。
type setupMock struct {
	started time.Time
	models  []admin.SetupModel
	found   bool
	dirty   bool
	init    bool
}

const mockTotal = 656_000_000

func (m *mock) setupState() *setupMock {
	if !m.su.init {
		m.su.init = true
		if !m.blank {
			m.su.found = true
			m.su.models = []admin.SetupModel{
				{Name: "qwen3-8b", Path: `D:\models\qwen3-8b-q4_k_m.gguf`, CtxSize: 8192, Slots: 1},
				{Name: "gemma3-4b", Path: `D:\models\とても長いフォルダー名の例\gemma-3-4b-it-qat-q4_0.gguf`, CtxSize: 8192, Slots: 1, Missing: true},
			}
		}
	}
	return &m.su
}

func (m *mock) install() admin.InstallState {
	s := m.setupState()
	if s.started.IsZero() {
		return admin.InstallState{State: "idle"}
	}
	done := int64(time.Since(s.started).Seconds() * mockTotal / 30)
	if done >= mockTotal {
		s.found, s.dirty = true, true
		return admin.InstallState{State: "done", Done: mockTotal, Total: mockTotal}
	}
	return admin.InstallState{State: "running", Done: done, Total: mockTotal}
}

func (m *mock) SetupView() admin.SetupView {
	m.mu.Lock()
	defer m.mu.Unlock()
	install := m.install()
	s := m.setupState()
	def := ""
	if len(s.models) > 0 {
		def = s.models[0].Name
	}
	return admin.SetupView{Engine: admin.EngineInfo{Found: s.found, Supported: true,
		Path: `C:\Users\user\AppData\Local\OrcaPort\engine\current\llama-server.exe`},
		Install: install, Models: append([]admin.SetupModel{}, s.models...), DefaultModel: def, NeedsRestart: s.dirty}
}

func (m *mock) EnginePlan(kind string) (admin.EnginePlan, error) {
	if kind == "" {
		kind = "cuda-13"
	}
	base := "https://github.com/ggml-org/llama.cpp/releases/download/b13368/"
	files := []admin.PlanFile{
		{Name: "llama-b13368-bin-win-cuda-13.5-x64.zip", Size: 229711961},
		{Name: "cudart-llama-bin-win-cuda-13.5-x64.zip", Size: 426314199},
	}
	for i := range files {
		files[i].URL = base + files[i].Name
	}
	return admin.EnginePlan{ID: "mock", Tag: "b13368", Kind: kind, Kinds: []string{"cuda-13", "cuda-12", "vulkan", "cpu"},
		Files: files, Total: mockTotal, Licenses: []string{"llama.cpp", "cuda"}}, nil
}

func (m *mock) InstallEngine(string, string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setupState().started = time.Now()
	return nil
}

func (m *mock) CancelInstall() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.su.started = time.Time{}
}

func (m *mock) InspectModel(path string) (admin.ModelProbe, error) {
	path = strings.Trim(strings.TrimSpace(path), `"`)
	if !strings.HasSuffix(strings.ToLower(path), ".gguf") {
		return admin.ModelProbe{}, admin.NewError(400, "not_gguf", "拡張子が .gguf のファイルを指定してください")
	}
	layers, free := 28, 4200
	return admin.ModelProbe{Name: "Qwen3-8B-Instruct", Path: path, SizeBytes: 5_020_000_000, Arch: "qwen3", CtxLength: 40960,
		Layers: 36, CtxSize: 4096, GPULayers: &layers, Slots: 1, FreeVRAMMB: &free, Capabilities: []string{"tools", "thinking"}}, nil
}

func (m *mock) AddModel(q admin.ModelAdd) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.setupState()
	s.models = append(s.models, admin.SetupModel{Name: q.Name, Path: q.Path, CtxSize: q.CtxSize, GPULayers: q.GPULayers, Slots: q.Slots})
	s.dirty = true
	return nil
}

func (m *mock) RemoveModel(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.setupState()
	for i, x := range s.models {
		if x.Name == name {
			s.models = append(s.models[:i], s.models[i+1:]...)
			s.dirty = true
			return nil
		}
	}
	return admin.NewError(404, "not_found", "そのモデルは登録されていません")
}

func (m *mock) Restart(cancel bool) (admin.RestartState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !cancel {
		m.su.dirty = false
	}
	return admin.RestartState{}, nil
}
