package app

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/core"
	"orcaport/internal/gateway"
	"orcaport/internal/lease"
	"orcaport/internal/remote"
	"orcaport/internal/sched"
)

// api は拡張APIの中身。
type api struct{ a *App }

var _ admin.API = api{}

func (x api) Extra() admin.Extra {
	a := x.a
	v := a.settings.get()
	gate := a.engine.Snapshot().Gate
	listening, phoneProblem := a.phone.status()
	f := &admin.Features{
		Cloud: a.cloud != nil && a.cloudEnabled(), Remote: listening, RPAC: true,
		GameMode: v.GameMode.Enabled, Store: "memory",
	}
	issues := slices.Clone(a.problems)
	if a.saved != nil && a.saved.Persistent() {
		f.Store = "persistent"
	}
	if phoneProblem != "" {
		issues = append(issues, admin.Issue{Code: "phone", Detail: phoneProblem})
	}
	f.Issues = issues
	for _, i := range issues {
		f.Problems = append(f.Problems, i.Detail)
	}
	reasons := a.sup.gateReasons()
	if a.engine.Snapshot().Paused {
		reasons = append(reasons, admin.GateReason{Code: "manual", Detail: "一時停止中です"})
	}
	if reasons == nil {
		reasons = []admin.GateReason{}
	}
	e := admin.Extra{Gate: &admin.Gate{Local: gate.LocalStopped, Background: gate.BackgroundStopped, Detail: gate.Detail, Reasons: reasons}, Features: f}
	e.Setup, e.ModelErrors = a.checkSetup()
	if a.ledger != nil {
		spent, _, unknown := a.ledger.Spent("")
		e.Cost = &admin.Cost{Month: time.Now().Format("2006-01"), Spent: money(spent), Limit: v.Cloud.MonthlyLimit,
			Currency: a.ledger.Currency(), Unknown: unknown}
	}
	return e
}

func (x api) Where(model string) string {
	if x.a.remotes[model] {
		return "cloud"
	}
	return "local"
}

func (x api) WhereReason(bundleID string) (string, string) {
	r, ok := x.a.gw.BundleRoute(bundleID)
	if !ok || r.Reason == "" {
		return "", ""
	}
	// 受け口は理由を文でだけ返すので、実行先から符号を付ける
	code := r.Where
	if strings.Contains(r.Reason, "お試し比較") {
		code = "trial"
	}
	return r.Reason, code
}

func (x api) Watch() (<-chan struct{}, func()) { return x.a.watch() }

func (x api) History(limit int, before time.Time) (admin.History, error) {
	return x.a.records.history(limit, before), nil
}

func (x api) Usage(days int) (admin.Usage, error) {
	u := x.a.records.usage(days)
	u.Currency = x.a.settings.get().Cloud.Currency
	if x.a.ledger != nil {
		u.Currency = x.a.ledger.Currency()
	}
	return u, nil
}

// restartRequired は変えても再起動まで効かない項目。
func (a *App) restartRequired() []string {
	return []string{"cloud.currency"}
}

func (x api) Settings() admin.SettingsView {
	a := x.a
	v := a.settings.get()
	names := a.records.apps()
	a.mu.Lock()
	maps.Copy(names, a.seen)
	if a.auth != nil { // まだ接続していなくても、鍵を発行したアプリは設定できるようにする
		for _, k := range a.auth.Apps() {
			names[k.ID] = true
		}
	}
	a.mu.Unlock()
	for _, j := range a.engine.Snapshot().Jobs {
		names[j.App] = true
	}
	for _, s := range v.Apps {
		delete(names, s.App)
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if name != "" && !internalApp(name) && !strings.HasSuffix(name, gateway.UnkeyedSuffix) && len(v.Apps) < 200 {
			v.Apps = append(v.Apps, defaultApp(name))
		}
	}
	v.GameMode.Suggestion = a.sup.suggestions()
	return admin.SettingsView{Settings: v, RestartRequired: a.restartRequired()}
}

func (x api) PatchSettings(body []byte) (admin.SettingsView, error) {
	a := x.a
	before, after, err := a.settings.patch(body)
	if err != nil {
		return admin.SettingsView{}, err
	}
	a.apply()
	if before.Remote != after.Remote {
		a.log.Printf("設定を変えました(版%d、スマホの入口: %v)", after.Version, after.Remote.Enabled)
	} else {
		a.log.Printf("設定を変えました(版%d)", after.Version)
	}
	return x.Settings(), nil
}

func (x api) ModelList() []admin.ModelDetail {
	a := x.a
	v := a.settings.get()
	out := []admin.ModelDetail{}
	_, codes := a.checkSetup()
	for _, m := range lease.Hide(a.engine).Models() {
		d := admin.ModelDetail{Name: m.Spec.Name, Where: x.Where(m.Spec.Name), State: m.State, VRAMMB: m.Spec.VRAMMB,
			CtxSize: m.CtxSize, LastError: m.LastError, ErrorCode: codes[m.Spec.Name], Aliases: []string{}}
		if d.Where == "local" && d.VRAMMB == 0 {
			d.VRAMMB = EstimateVRAM(m.SizeBytes)
		}
		for _, alias := range slices.Sorted(maps.Keys(v.Aliases)) {
			if v.Aliases[alias] == m.Spec.Name {
				d.Aliases = append(d.Aliases, alias)
			}
		}
		out = append(out, d)
	}
	return out
}

// manual は画面からの読み込みと解放。順番待ちを通すので、VRAMの勘定はずれない。
func (x api) manual(name string, op func(core.Manual) error) error {
	i := slices.IndexFunc(x.ModelList(), func(m admin.ModelDetail) bool { return m.Name == name })
	if i < 0 {
		return admin.NewError(404, "not_found", "そのモデルは登録されていません")
	}
	if x.a.remotes[name] {
		return admin.NewError(400, "invalid", "クラウドのモデルには読み込みと解放がありません")
	}
	m, ok := x.a.engine.(core.Manual)
	if !ok {
		return admin.NewError(503, "unavailable", "手動の操作は使えません")
	}
	err := op(m)
	var ee *core.EngineError
	switch {
	case err == nil:
		x.a.broadcast()
		return nil
	case errors.Is(err, sched.ErrBusy):
		return admin.NewError(409, "model_busy", sched.ErrBusy.Error())
	case errors.Is(err, sched.ErrNoRoom):
		return admin.NewError(409, "no_room", sched.ErrNoRoom.Error())
	case errors.As(err, &ee):
		return admin.NewError(503, "unavailable", ee.Reason)
	}
	return admin.NewError(409, "conflict", err.Error())
}

func (x api) LoadModel(ctx context.Context, name string) error {
	return x.manual(name, func(m core.Manual) error { return m.LoadModel(ctx, name) })
}

func (x api) UnloadModel(ctx context.Context, name string) error {
	return x.manual(name, func(m core.Manual) error { return m.UnloadModel(ctx, name) })
}

func (x api) Providers() []admin.Provider {
	a := x.a
	out := []admin.Provider{}
	for _, p := range a.cfg.Cloud.Providers {
		v := admin.Provider{Name: p.Name, Kind: string(p.Kind), Command: "orcaport key set " + p.Name, Models: []admin.CloudModel{}}
		if a.keys != nil {
			if i, err := a.keys.Viewer().Status(p.Name); err == nil {
				v.Registered, v.Last4 = i.Registered, i.Last4
			}
		}
		for _, m := range a.cfg.Cloud.Models {
			if m.Provider != p.Name {
				continue
			}
			c := admin.CloudModel{Name: m.Name, Upstream: m.Upstream}
			if price, ok := a.prices.Lookup(p, m.Upstream, time.Now()); ok {
				c.Input, c.Output, c.Currency = moneyPtr(price.Input), moneyPtr(price.Output), price.Currency
			}
			v.Models = append(v.Models, c)
		}
		out = append(out, v)
	}
	return out
}

func (x api) RemoteStatus(ctx context.Context) admin.RemoteStatus {
	a := x.a
	s := admin.RemoteStatus{Enabled: a.settings.get().Remote.Enabled, Port: a.cfg.RemotePort}
	s.Listening, s.Error = a.phone.status()
	ts, err := remote.TailscaleStatus(ctx, a.opts.Tailscale)
	s.Installed, s.LoggedIn, s.State, s.Name, s.URL = ts.Installed, ts.LoggedIn, ts.State, ts.Name, ts.URL
	if err != nil && s.Error == "" {
		s.Error = err.Error()
	}
	s.Commands.On, s.Commands.Status, s.Commands.Off = remote.ServeCommands(a.cfg.RemotePort)
	return s
}
