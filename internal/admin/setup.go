package admin

import (
	"net/http"
)

// SetupAPI は画面だけで使い始めるための操作。このPCの画面に限る。
// API がこれも実装していれば経路を作る。
type SetupAPI interface {
	SetupView() SetupView
	EnginePlan(kind string) (EnginePlan, error)
	InstallEngine(planID, kind string) error
	CancelInstall()
	InspectModel(path string) (ModelProbe, error)
	AddModel(ModelAdd) error
	RemoveModel(name string) error
	Restart(cancel bool) (RestartState, error)
}

// SetupView は初回案内の画面の中身。
type SetupView struct {
	Engine       EngineInfo   `json:"engine"`
	Install      InstallState `json:"install"`
	Models       []SetupModel `json:"models"`
	DefaultModel string       `json:"defaultModel"`
	NeedsRestart bool         `json:"needsRestart"` // 設定ファイルの変更がまだ反映されていない
	Restart      RestartState `json:"restart"`
	ConfigPath   string       `json:"configPath"`
}

// EngineInfo は llama-server の今の状態。
type EngineInfo struct {
	Found     bool   `json:"found"`
	Path      string `json:"path"`
	Version   string `json:"version,omitempty"` // 画面から導入した版
	Custom    bool   `json:"custom"`            // config.json で別の場所を指定している
	Supported bool   `json:"supported"`         // この環境は画面から導入できる
}

// PlanFile は取得する1ファイル。
type PlanFile struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
}

// EnginePlan は取得の内容。ID は確認した内容と実際の取得が同じことを確かめる。
type EnginePlan struct {
	ID       string     `json:"id"`
	Tag      string     `json:"tag"`
	Kind     string     `json:"kind"`
	Kinds    []string   `json:"kinds"`
	Files    []PlanFile `json:"files"`
	Total    int64      `json:"total"`
	Licenses []string   `json:"licenses"` // 符号: llama.cpp / cuda
}

// InstallState は導入の進み具合。State は idle / running / done / failed / cancelled。
type InstallState struct {
	State string `json:"state"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
	Error string `json:"error,omitempty"`
}

// SetupModel は config.json に登録したローカルのモデル。
type SetupModel struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	CtxSize   int    `json:"ctxSize"`
	GPULayers *int   `json:"gpuLayers"`
	Slots     int    `json:"slots"`
	Missing   bool   `json:"missing"`
}

// ModelProbe は登録前に読んだ内容と提案。
type ModelProbe struct {
	Name         string   `json:"name"`
	Path         string   `json:"path"`
	SizeBytes    int64    `json:"sizeBytes"`
	Arch         string   `json:"arch"`
	CtxLength    int      `json:"ctxLength"` // モデルが扱える長さ。0 は不明
	Layers       int      `json:"layers"`
	CtxSize      int      `json:"ctxSize"`   // 提案
	GPULayers    *int     `json:"gpuLayers"` // 提案。null は自動
	Slots        int      `json:"slots"`
	FreeVRAMMB   *int     `json:"freeVramMB"`
	Capabilities []string `json:"capabilities"`
}

// ModelAdd は登録の依頼。実行するプログラムや引数は指定できない。
type ModelAdd struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	CtxSize   int    `json:"ctxSize"`
	GPULayers *int   `json:"gpuLayers"`
	Slots     int    `json:"slots"`
}

// RestartState は反映のための再起動。Waiting は終わるのを待っている依頼の数。
type RestartState struct {
	Pending bool `json:"pending"`
	Waiting int  `json:"waiting"`
}

func (s *server) setupRoutes(mux *http.ServeMux, a SetupAPI) {
	local := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if viewer(r).Role != "admin" {
				fail(w, http.StatusForbidden, "このPCからだけ使えます")
				return
			}
			h(w, r)
		})
	}
	view := func(w http.ResponseWriter, err error) {
		if err != nil {
			apiReply[any](w, nil, err)
			return
		}
		reply(w, http.StatusOK, a.SetupView())
	}
	local("GET /admin/api/setup", func(w http.ResponseWriter, _ *http.Request) { view(w, nil) })
	local("GET /admin/api/setup/engine/plan", func(w http.ResponseWriter, r *http.Request) {
		p, err := a.EnginePlan(r.URL.Query().Get("kind"))
		apiReply(w, p, err)
	})
	local("POST /admin/api/setup/engine/install", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			PlanID string `json:"planId"`
			Kind   string `json:"kind"`
		}
		if decode(w, r, &q) {
			view(w, a.InstallEngine(q.PlanID, q.Kind))
		}
	})
	local("POST /admin/api/setup/engine/cancel", func(w http.ResponseWriter, r *http.Request) {
		var q struct{}
		if decode(w, r, &q) {
			a.CancelInstall()
			view(w, nil)
		}
	})
	local("POST /admin/api/setup/models/inspect", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Path string `json:"path"`
		}
		if decode(w, r, &q) {
			v, err := a.InspectModel(q.Path)
			apiReply(w, v, err)
		}
	})
	local("POST /admin/api/setup/models", func(w http.ResponseWriter, r *http.Request) {
		var q ModelAdd
		if decode(w, r, &q) {
			view(w, a.AddModel(q))
		}
	})
	local("POST /admin/api/setup/models/{name}/remove", func(w http.ResponseWriter, r *http.Request) {
		var q struct{}
		if decode(w, r, &q) {
			view(w, a.RemoveModel(r.PathValue("name")))
		}
	})
	local("POST /admin/api/restart", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Cancel bool `json:"cancel"`
		}
		if decode(w, r, &q) {
			v, err := a.Restart(q.Cancel)
			apiReply(w, v, err)
		}
	})
}
