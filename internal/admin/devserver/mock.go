//go:build devserver

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// mock は拡張APIの模擬データ。設定の変更と比較の承認は覚える。
type mock struct {
	e     *fake
	blank bool // 何も登録していない状態
	clean bool // 警告を出さない(READMEの画面用)
	su    setupMock

	mu       sync.Mutex
	set      admin.Settings
	cmp      admin.Compare
	approved time.Time
	subs     map[chan struct{}]bool
}

func newMock(e *fake) *mock {
	limit := 3.0
	return &mock{e: e, subs: map[chan struct{}]bool{}, set: admin.Settings{
		Version:  1,
		GameMode: admin.GameMode{Enabled: true, Apps: []string{"game.exe"}, GraceSeconds: 30},
		Schedule: admin.Schedule{Background: []admin.Window{{Days: []int{1, 2, 3, 4, 5}, From: "23:00", To: "07:00"}}},
		Thermal:  admin.Thermal{Enabled: true, StopC: 83, ResumeC: 75},
		Cloud:    admin.Cloud{Policy: "saving", MonthlyLimit: 10, Currency: "USD"},
		Apps: []admin.AppSetting{
			{App: "orca-novel", Class: "auto", RPAC: true},
			{App: "minutes", Class: "background", AllowExternal: true, MonthlyLimit: &limit},
			{App: "mail", Class: "auto"},
		},
		IdleUnloadMinutes: 5,
		Aliases:           map[string]string{"smart": "qwen3-8b"},
		DefaultModel:      "qwen3-8b",
	}}
}

func num(v float64) *float64 { return &v }
func ms(v int64) *int64      { return &v }

func (m *mock) Extra() admin.Extra {
	if m.clean {
		return admin.Extra{
			Gate:     &admin.Gate{},
			Cost:     &admin.Cost{Month: time.Now().Format("2006-01"), Spent: 1.23, Limit: 10, Currency: "USD"},
			Setup:    &admin.Setup{EngineFound: true},
			Features: &admin.Features{Cloud: true, RPAC: true, GameMode: true, Store: "persistent"},
		}
	}
	return admin.Extra{
		Gate: &admin.Gate{Background: true, Detail: "時間帯の設定により裏方は待っています(23:00から)",
			Reasons: []admin.GateReason{{Code: "schedule", Detail: "時間帯の設定により裏方は待っています(23:00から)", Vars: map[string]string{"next": "23:00"}}}},
		Cost:  &admin.Cost{Month: time.Now().Format("2006-01"), Spent: 1.23, Limit: 10, Currency: "USD", Unknown: 1},
		Setup: &admin.Setup{EngineFound: !m.blank, MissingModels: []string{"gemma3-4b"}, FirstRun: m.blank},
		Features: &admin.Features{Cloud: true, RPAC: true, GameMode: true, Store: "persistent",
			Problems: []string{"(模擬)通知の準備に失敗しました"}, Issues: []admin.Issue{{Code: "push", Detail: "(模擬)通知の準備に失敗しました"}}},
		ModelErrors: map[string]string{"gemma3-4b": "cooldown"},
	}
}
func (m *mock) Where(model string) string {
	if model == "claude-sonnet" {
		return "cloud"
	}
	return "local"
}
func (m *mock) WhereReason(id string) (string, string) {
	if id == "b1" && !m.clean {
		return "節約を優先し、費用が最も小さいため「qwen3-8b」(このPC内)を選びました", "local"
	}
	return "", ""
}
func (m *mock) Watch() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.subs[ch] = true
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.subs, ch)
	}
}

var apps = []string{"orca-novel", "minutes", "mail", "photo"}

func (m *mock) History(limit int, before time.Time) (admin.History, error) {
	now := time.Now().Truncate(time.Minute)
	h := admin.History{Items: []admin.HistoryItem{}}
	for i := range 120 {
		t := now.Add(-time.Duration(i) * 7 * time.Minute)
		if !before.IsZero() && !t.Before(before) {
			continue
		}
		if len(h.Items) == limit {
			h.Next = h.Items[limit-1].Time.Format(time.RFC3339Nano)
			break
		}
		it := admin.HistoryItem{Where: "local", Cost: num(0), Record: core.Record{
			Time: t, JobID: fmt.Sprintf("h%d", i), App: apps[i%4], Model: "qwen3-8b", Class: sched.Class(i % 3),
			State: sched.Done, PromptTokens: 800 + i, OutputTokens: 300 + i, QueueMs: int64(i * 90), FirstSentMs: int64(i*90 + 400), TotalMs: 12000,
		}}
		switch {
		case i%11 == 5:
			it.State, it.Err, it.FirstSentMs = sched.Failed, "モデルの読み込みに失敗しました", -1
		case i%13 == 7:
			it.State = sched.Cancelled
		case i%5 == 2:
			it.Model, it.Where, it.Cost = "claude-sonnet", "local", num(0.0123)
		case i == 4:
			it.Model, it.Where, it.Cost = "claude-sonnet", "local", nil
		}
		h.Items = append(h.Items, it)
	}
	return h, nil
}

func (m *mock) Usage(days int) (admin.Usage, error) {
	row := func(key string, n int) admin.UsageRow {
		return admin.UsageRow{Key: key, Count: n, PromptTokens: n * 900, OutputTokens: n * 400,
			Cost: num(float64(n) / 400), UnknownCost: n % 3, WaitMedianMs: ms(int64(200 + n*3)), WaitP95Ms: ms(int64(900 + n*20))}
	}
	u := admin.Usage{Days: days, Currency: "USD", Total: row("", 412)}
	for i := days - 1; i >= 0; i-- {
		u.ByDay = append(u.ByDay, row(time.Now().AddDate(0, 0, -i).Format("2006-01-02"), (i*37)%41+1))
	}
	for i, a := range apps {
		u.ByApp = append(u.ByApp, row(a, 180-i*40))
	}
	u.ByModel = []admin.UsageRow{row("qwen3-8b", 300), row("gemma3-4b", 90), row("claude-sonnet", 22)}
	return u, nil
}

func (m *mock) Settings() admin.SettingsView {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := admin.SettingsView{Settings: m.set, RestartRequired: []string{"cloud.currency"}}
	v.GameMode.Suggestion = []string{"eldenring.exe"}
	return v
}

// PatchSettings は模擬。stopC が 200 のような値の時に項目ごとの理由を返す。
func (m *mock) PatchSettings(body []byte) (admin.SettingsView, error) {
	m.mu.Lock()
	next := m.set
	b, _ := json.Marshal(m.set)
	json.Unmarshal(b, &next)
	version := next.Version
	next.Version = 0
	err := json.Unmarshal(body, &next)
	var fail *admin.Error
	switch {
	case err != nil:
		fail = admin.NewError(400, "invalid", "リクエストの内容を読めません")
	case next.Version != version:
		fail = admin.NewError(409, "conflict", "画面の表示後に設定が変わりました")
	case next.Thermal.StopC > 110 || next.Thermal.ResumeC >= next.Thermal.StopC:
		fail = admin.NewError(400, "invalid", "設定に誤りがあります")
		fail.Fields = map[string]string{"thermal.stopC": "再開の温度より高く、110以下にしてください"}
	}
	if fail != nil {
		m.mu.Unlock()
		return admin.SettingsView{}, fail
	}
	next.Version = version + 1
	m.set = next
	for ch := range m.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	m.mu.Unlock()
	return m.Settings(), nil
}

func (m *mock) ModelList() []admin.ModelDetail {
	return []admin.ModelDetail{
		{Name: "qwen3-8b", Where: "local", State: core.ModelReady, VRAMMB: 6000, CtxSize: 8192, Aliases: []string{"smart"}},
		{Name: "gemma3-4b", Where: "local", State: core.ModelFailed, VRAMMB: 3500, CtxSize: 8192, LastError: "起動に続けて失敗したため止めています", ErrorCode: "cooldown", Aliases: []string{}},
		{Name: "claude-sonnet", Where: "cloud", State: core.ModelReady, CtxSize: 200000, Aliases: []string{}},
	}
}
func (m *mock) LoadModel(_ context.Context, name string) error {
	if name == "gemma3-4b" {
		return admin.NewError(503, "unavailable", "(模擬)起動に失敗しました")
	}
	return nil
}
func (m *mock) UnloadModel(_ context.Context, name string) error {
	if name == "qwen3-8b" {
		return admin.NewError(409, "conflict", "使用中のモデルは解放できません")
	}
	return nil
}

func (m *mock) Providers() []admin.Provider {
	return []admin.Provider{
		{Name: "anthropic", Kind: "anthropic", Registered: true, Last4: "a1b2", Command: "orcaport key set anthropic",
			Models: []admin.CloudModel{{Name: "claude-sonnet", Upstream: "claude-sonnet-5-6", Input: num(2), Output: num(10), Currency: "USD"}}},
		{Name: "lan", Kind: "compatible", Command: "orcaport key set lan",
			Models: []admin.CloudModel{{Name: "lan-model", Upstream: "x"}}},
	}
}

func (m *mock) view() admin.Compare {
	c := m.cmp
	c.Items = append([]admin.CompareItem{}, m.cmp.Items...)
	if c.State == "running" && time.Since(m.approved) > 4*time.Second {
		c.State = "done"
		for i := range c.Items {
			c.Items[i].Local = admin.CompareSide{Done: true, Content: "このPC内の回答の例です。\n要点を3つにまとめます。", Ms: 8200, Cost: num(0)}
			c.Items[i].Cloud = admin.CompareSide{Done: true, Content: "クラウドの回答の例です。<b>タグは文字として表示</b>", Ms: 2100, Cost: num(0.004)}
		}
		c.LocalMs, c.CloudMs, c.CloudCost = &admin.Span{Min: 8200e3, Max: 9100e3}, &admin.Span{Min: 2100e3, Max: 2600e3}, &admin.Span{Min: 0.35, Max: 0.52}
		m.cmp = c
	}
	return c
}

func (m *mock) CreateCompare(q admin.CompareRequest) (admin.Compare, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := min(max(q.Samples, 1), 5)
	m.cmp = admin.Compare{ID: "cmp1", BundleID: q.BundleID, LocalModel: "qwen3-8b", CloudModel: q.CloudModel, State: "draft",
		Estimate: num(0.012), Currency: "USD", Remaining: 117, Items: []admin.CompareItem{}}
	for i := range n {
		m.cmp.Items = append(m.cmp.Items, admin.CompareItem{ID: fmt.Sprintf("o-%d", i+1)})
	}
	return m.cmp, nil
}

func (m *mock) with(id string, f func() error) (admin.Compare, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id != m.cmp.ID || id == "" {
		return admin.Compare{}, admin.NewError(404, "not_found", "比較が見つかりません")
	}
	if err := f(); err != nil {
		return admin.Compare{}, err
	}
	return m.view(), nil
}
func (m *mock) ApproveCompare(id string) (admin.Compare, error) {
	return m.with(id, func() error { m.cmp.State, m.approved = "running", time.Now(); return nil })
}
func (m *mock) Compare(id string) (admin.Compare, error) {
	return m.with(id, func() error { return nil })
}
func (m *mock) ChooseCompare(id, where string) (admin.Compare, error) {
	return m.with(id, func() error {
		if where != "local" && where != "cloud" {
			return admin.NewError(400, "invalid", "where は local か cloud です")
		}
		m.cmp.Choice = where
		return nil
	})
}

func (m *mock) RemoteStatus(context.Context) admin.RemoteStatus {
	s := admin.RemoteStatus{Port: 18101, Installed: true, LoggedIn: true, State: "Running",
		Name: "pc.example.ts.net", URL: "https://pc.example.ts.net"}
	m.mu.Lock()
	s.Enabled, s.Listening = m.set.Remote.Enabled, m.set.Remote.Enabled
	m.mu.Unlock()
	s.Commands.On = "tailscale serve --bg --https=443 localhost:18101"
	s.Commands.Status = "tailscale serve status"
	s.Commands.Off = s.Commands.On + " off"
	return s
}
