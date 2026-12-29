//go:build devserver

// Command devserver は画面の開発用。模擬の Engine(順番の決定は本物の sched)で
// 管理APIと画面を配る。本体には含めない。
//
//	go run -tags devserver ./internal/admin/devserver [-scenario demo|many|empty|setup|show-ja|show-en]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/core"
	"orcaport/internal/sched"
	"orcaport/web"
)

type fake struct {
	core.Engine // Submit は使わない

	took time.Duration // 1件にかける時間
	mu   sync.Mutex
	s    sched.Scheduler
	subs map[chan struct{}]bool
	ends map[string]time.Time
	n    int
}

var specs = []sched.ModelSpec{
	{Name: "qwen3-8b", VRAMMB: 6000, Slots: 1, LoadTime: 8 * time.Second, PrefillTPS: 800, GenerateTPS: 40, DefaultOutTk: 600},
	{Name: "gemma3-4b", VRAMMB: 3500, Slots: 1, LoadTime: 4 * time.Second, PrefillTPS: 1500, GenerateTPS: 80, DefaultOutTk: 300},
}

func newFake(scenario string) *fake {
	cfg := sched.DefaultConfig()
	cfg.Models, cfg.VRAMMB, cfg.MaxParallel = specs, 12000, 1
	cfg.BundleIdle = 10 * time.Minute
	s, err := sched.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	f := &fake{took: 25 * time.Second, s: s, subs: map[chan struct{}]bool{}, ends: map[string]time.Time{}}
	bg, normal := sched.Background, sched.Normal
	add := func(app, key, label, model string, total, jobs int, c *sched.Class) {
		for range jobs {
			f.n++
			_, err := s.Submit(time.Now(), sched.Request{
				JobID: fmt.Sprintf("j%d", f.n), App: app, BundleKey: key, BundleLabel: label,
				BundleTotal: total, Model: model, Class: c, PromptTokens: 1000, MaxTokens: 1200,
			})
			if err != nil {
				log.Fatal(err)
			}
		}
	}
	switch scenario {
	case "demo":
		add("minutes", "min", "議事録の要約", "qwen3-8b", 120, 8, &normal)
		add("orca-novel", "novel", "小説の下書き", "qwen3-8b", 12, 12, &normal)
		add("photo", "photo", "写真の説明", "gemma3-4b", 0, 6, nil)
		add("mail", "mail", "メールの仕分け", "gemma3-4b", 40, 20, &bg)
		add("evil<img src=x onerror=alert(1)>", "long", "<b>とても長い名前の束</b> "+strings.Repeat("四半期報告書の下書きと校正", 5)+" "+strings.Repeat("x", 80), "qwen3-8b", 3, 3, &bg)
	case "show-ja", "show-en": // READMEの画面用
		t := map[string]string{"chat": "チャット", "min": "議事録の要約", "novel": "第3章の下書き", "photo": "写真の説明", "mail": "メールの仕分け"}
		if scenario == "show-en" {
			t = map[string]string{"chat": "Chat", "min": "Meeting summaries", "novel": "Chapter 3 draft", "photo": "Photo captions", "mail": "Mail sorting"}
		}
		f.took = 2 * time.Second
		add("minutes", "min", t["min"], "qwen3-8b", 120, 40, &normal)
		add("orca-novel", "novel", t["novel"], "qwen3-8b", 12, 12, &normal)
		add("photo", "photo", t["photo"], "gemma3-4b", 60, 20, &bg)
		add("mail", "mail", t["mail"], "gemma3-4b", 40, 20, &bg)
	case "many":
		for i := range 30 {
			c := sched.Class(i % 3)
			add(fmt.Sprintf("app%d", i), "k", fmt.Sprintf("一括処理 %02d", i+1), specs[i%2].Name, 10+i, 2, &c)
		}
	}
	go f.loop()
	return f
}

func (f *fake) notify() {
	for ch := range f.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// loop は順番の来た仕事を、一定時間かけて終えたことにする。
func (f *fake) loop() {
	for now := range time.Tick(200 * time.Millisecond) {
		f.mu.Lock()
		changed := false
		for id, end := range f.ends {
			if now.After(end) {
				delete(f.ends, id)
				_ = f.s.Finish(now, id, sched.Result{State: sched.Done, PromptTokens: 1000, OutputTokens: 600, PrefillTime: time.Second, GenerateTime: 15 * time.Second})
				changed = true
			}
		}
		for {
			a := f.s.Next(now)
			if a.Kind == sched.ActWait {
				break
			}
			changed = true
			switch a.Kind {
			case sched.ActStart:
				for _, m := range a.Unload {
					f.s.ModelUnloaded(now, m)
				}
				f.s.ModelLoaded(now, a.Model, 0)
				f.ends[a.JobID] = now.Add(f.took)
			case sched.ActPreempt:
				delete(f.ends, a.JobID)
				_ = f.s.Released(now, a.JobID)
			}
		}
		if changed {
			f.notify()
		}
		f.mu.Unlock()
	}
}

func (f *fake) Snapshot() sched.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.s.Snapshot(time.Now())
}

func (f *fake) Models() []core.ModelInfo {
	var out []core.ModelInfo
	for _, s := range specs {
		out = append(out, core.ModelInfo{Spec: s, State: core.ModelReady})
	}
	return out
}

func (f *fake) do(op func() error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := op()
	f.notify()
	return err
}

func (f *fake) ResetClass(v int64, id string) error {
	return f.do(func() error { return f.s.ResetClass(time.Now(), v, id) })
}
func (f *fake) SetGate(g sched.Gate) {
	_ = f.do(func() error { f.s.SetGate(time.Now(), g); return nil })
}
func (f *fake) SetClass(v int64, id string, c sched.Class) error {
	return f.do(func() error { return f.s.SetClass(time.Now(), v, id, c) })
}
func (f *fake) Hold(v int64, id string, held bool) error {
	return f.do(func() error { return f.s.Hold(time.Now(), v, id, held) })
}
func (f *fake) Move(v int64, m sched.Move) error {
	return f.do(func() error { return f.s.MoveBundle(time.Now(), v, m) })
}
func (f *fake) PreviewMove(m sched.Move) ([]sched.Impact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.s.PreviewMove(time.Now(), m)
}
func (f *fake) Pause(p bool) {
	_ = f.do(func() error { f.s.Pause(time.Now(), p); return nil })
}
func (f *fake) CancelJob(id string) error {
	return f.do(func() error {
		running, err := f.s.CancelJob(time.Now(), id)
		if running {
			delete(f.ends, id)
			return f.s.Finish(time.Now(), id, sched.Result{State: sched.Cancelled})
		}
		return err
	})
}
func (f *fake) CancelBundle(v int64, id string) error {
	return f.do(func() error {
		running, err := f.s.CancelBundle(time.Now(), v, id)
		for _, j := range running {
			delete(f.ends, j)
			_ = f.s.Finish(time.Now(), j, sched.Result{State: sched.Cancelled})
		}
		return err
	})
}
func (f *fake) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs[ch] = true
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.subs, ch)
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18190", "待ち受けるアドレス")
	scenario := flag.String("scenario", "demo", "demo, many, empty, setup, show-ja, show-en")
	dir := flag.String("web", "", "画面をこのフォルダーから読む(作り直さずに確かめる)")
	flag.Parse()
	var assets fs.FS = web.Assets
	if *dir != "" {
		assets = os.DirFS(*dir)
	}
	eng := newFake(*scenario)
	api := newMock(eng)
	api.blank = *scenario == "setup"
	api.clean = strings.HasPrefix(*scenario, "show-")
	h := admin.New(eng, assets, admin.Options{API: api})
	log.Printf("http://%s/ui/ (%s)", *addr, *scenario)
	mux := http.NewServeMux()
	mux.Handle("/", h)
	mockAppKeys(mux)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

// mockAppKeys はアプリの鍵の発行と失効の模擬。
func mockAppKeys(mux *http.ServeMux) {
	var mu sync.Mutex
	active := map[string]bool{}
	n := 0
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /auth/admin/apps", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		out := []map[string]any{}
		for id, ok := range active {
			out = append(out, map[string]any{"id": id, "active": ok})
		}
		reply(w, out)
	})
	mux.HandleFunc("POST /auth/admin/apps/{id}/key", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		n++
		active[r.PathValue("id")] = true
		reply(w, map[string]string{"key": fmt.Sprintf("orca.app.%s.%d.%s", r.PathValue("id"), n, strings.Repeat("mock", 11))})
	})
	mux.HandleFunc("POST /auth/admin/apps/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		active[r.PathValue("id")] = false
		reply(w, struct{}{})
	})
}
