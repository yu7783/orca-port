package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/apikey"
	"orcaport/internal/auth"
	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/engineget"
	"orcaport/internal/gateway"
	"orcaport/internal/hostmon"
	"orcaport/internal/lease"
	"orcaport/internal/multi"
	"orcaport/internal/push"
	"orcaport/internal/remote"
	"orcaport/internal/rpac"
	"orcaport/internal/sched"
	"orcaport/internal/secret"
	"orcaport/internal/store"
	"orcaport/web"
)

// Options は起動の調整。ゼロ値で使える。
type Options struct {
	Version string
	Console io.Writer // ログを画面にも出す先

	// 以下はテストで差し替える
	Sampler       admin.Sampler
	ListProcesses func() ([]hostmon.Process, error)
	GameInterval  time.Duration
	Tailscale     remote.Runner
	EnginePlan    func(engineget.Kind) (engineget.Plan, error)
	DetectEngine  func(context.Context) engineget.Kind
	ProbeEngine   func(context.Context, string) error
	Download      *http.Client

	// Paused は一時停止の状態で始める(再起動をまたいで保つ)
	Paused      bool
	OpenSecrets func(dir string) (secret.Store, error)
}

// App は動いている本体。
type App struct {
	cfg  Config
	opts Options
	log  *log.Logger

	settings *settingsStore
	problems []admin.Issue // 使えなくなった機能と理由。起動後は変えない
	setup    setupCache
	remotes  map[string]bool

	secrets secret.Store
	keys    *apikey.Manager
	saved   *store.Store
	backend core.Backend
	cloud   *cloud.Backend
	ledger  *cloud.Ledger
	batcher *cloud.Batcher
	prices  cloud.PriceTable
	engine  core.Engine
	records *records
	gw      *gateway.Gateway
	auth    *auth.Auth
	push    *push.Service
	admin   http.Handler
	phone   *phone
	sup     *supervisor
	sampler admin.Sampler
	costs   costs
	compare compares

	caps    map[string][]string // モデルの能力。起動後は変えない
	applied string              // 起動時に読んだエンジンの構成
	vramMB  int
	install installer
	restart restarter

	applyMu sync.Mutex
	sent    func(push.Kind, string) // 通知の確認用(テスト)

	mu       sync.Mutex
	watchers map[chan struct{}]bool
	seen     map[string]bool // この起動で接続のあったアプリ
}

// SecretsDir は鍵の置き場所。
func SecretsDir(dir string) string { return filepath.Join(dir, "secrets") }

type noSecret struct{ err error }

func (n noSecret) Get(string) (secret.Value, error) { return secret.Value{}, n.err }
func (n noSecret) Set(string, secret.Value) error   { return n.err }
func (n noSecret) Delete(string) error              { return n.err }
func (n noSecret) Names() ([]string, error)         { return nil, n.err }

// openSecrets は開けることと読めることを確かめる。
func openSecrets(open func(string) (secret.Store, error), dir string) (secret.Store, error) {
	if open == nil {
		open = secret.Open
	}
	s, err := open(SecretsDir(dir))
	if err != nil {
		return nil, err
	}
	if _, err := s.Names(); err != nil {
		return nil, err
	}
	return s, nil
}

func (a *App) problem(code, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	a.problems = append(a.problems, admin.Issue{Code: code, Detail: msg})
	a.log.Print(msg)
}

// Run は ctx が終わるまで l で受け付け、llama-server をすべて止めてから戻る。
func Run(ctx context.Context, cfg Config, l net.Listener, opts Options) (err error) {
	defer l.Close()
	a := &App{cfg: cfg, opts: opts, log: newLogger(cfg.Dir, opts.Console),
		remotes: map[string]bool{}, watchers: map[chan struct{}]bool{}, seen: map[string]bool{}}
	for _, m := range cfg.Cloud.Models {
		a.remotes[m.Name] = true
	}
	defer func() {
		var again *Restart
		if err != nil && !errors.As(err, &again) {
			a.log.Printf("終了しました: %v", err)
		}
	}()

	// closers は開いた順の逆に閉じる。起動に失敗しても何も残さない。
	var closers []func() error
	closeAll := func() error {
		var errs []error
		for _, f := range slices.Backward(closers) {
			errs = append(errs, f())
		}
		closers = nil
		return errors.Join(errs...)
	}
	defer func() { err = errors.Join(err, closeAll()) }()

	if a.secrets, err = openSecrets(opts.OpenSecrets, cfg.Dir); err != nil {
		a.problem("secrets", "鍵の保存先を使えないため、クラウド・スマホ接続・通知は止めます: %v", err)
		a.secrets = nil
	}
	a.saved, err = store.Open(store.Options{Dir: filepath.Join(cfg.Dir, "store")})
	switch {
	case errors.Is(err, store.ErrLocked):
		return err
	case err != nil:
		a.problem("store", "仕事の保存先を使えないため、受け付けた仕事は再起動で消えます: %v", err)
		a.saved = nil
	default:
		closers = append(closers, a.saved.Close)
		if !a.saved.Persistent() {
			a.problem("store", "この環境では暗号化して保存できないため、受け付けた仕事は再起動で消えます")
		}
	}
	err = nil

	var problem string
	if a.settings, problem = openSettings(&a.cfg); problem != "" {
		a.problem("settings", "%s", problem)
	}
	set := a.settings.get()
	a.openAuth() // アプリの鍵は外部送信の許可の判定に要るので、クラウドより先に開く

	a.applied = engineSignature(cfg)
	parts, sizes, err := a.localBackends()
	if err != nil {
		return err
	}
	var cloudSpecs []sched.ModelSpec
	if len(cfg.Cloud.Models) > 0 {
		if err := a.openCloud(set, &closers); err != nil {
			closeBackends(parts)
			return err
		}
		parts = append(parts, gatedCloud{a.cloud, a})
		for _, m := range a.cloud.Models() {
			cloudSpecs = append(cloudSpecs, m.Spec)
		}
	}
	all, err := multi.New(parts...)
	if err != nil {
		for _, p := range parts {
			p.Close()
		}
		return err
	}
	a.backend = lease.Wrap(all)
	a.capabilities()
	if cfg.VRAMMB == 0 {
		cfg.VRAMMB = detectVRAM()
	}
	a.vramMB = cfg.VRAMMB
	s, err := sched.New(cfg.schedConfig(sizes, cloudSpecs, time.Duration(set.IdleUnloadMinutes)*time.Minute))
	if err != nil {
		all.Close()
		return err
	}
	a.records, err = openRecords(cfg.RecordFile, cfg.RecordMonths, int64(cfg.RecordMaxMB)<<20, a.item)
	if err != nil {
		all.Close()
		return fmt.Errorf("記録ファイルを開けません: %w", err)
	}
	a.engine = core.New(s, a.backend, a.records, core.Options{})
	engineOpen := true
	closeEngine := func() error {
		if !engineOpen {
			return nil
		}
		engineOpen = false
		return a.engine.Close()
	}

	a.sampler = opts.Sampler
	if a.sampler == nil {
		a.sampler = hostmon.NewSampler(2 * time.Second)
	}
	bg, stopBg := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	stopBackground := func() error {
		stopBg()
		wg.Wait()
		return nil
	}

	public := lease.Hide(a.engine)
	o := gateway.Options{
		Backend: a.backend, Aliases: set.Aliases, DefaultModel: set.DefaultModel, Version: opts.Version,
		Store: a.saved, Policy: policy{a}, RPAC: &rpac.Options{}, Apps: appKeys{a},
		Capabilities: func(model string) []string { return a.caps[model] },
	}
	if a.cloud != nil {
		o.Estimate, o.Samples = a.cloud.Estimate, 5
		if a.batcher != nil {
			o.Batcher = a.batcher
		}
	}
	a.gw = gateway.New(public, o)
	// 終了の順番: Engine → 受け口 → 保存先(closers の逆順)
	closers = append(closers, a.gw.Close, closeEngine)

	a.sup = newSupervisor(a)
	closers = append(closers, func() error { a.sup.awake.Close(); return nil }, stopBackground)

	if a.auth != nil {
		a.auth.OnAppsChange(a.apply) // 鍵の失効を一括処理などの許可へすぐ反映する
	}
	done := make(chan struct{})
	a.admin = admin.New(public, web.Assets, admin.Options{Done: done, Sampler: a.sampler, API: api{a}})
	a.phone = &phone{a: a}

	// 停止条件は、積み直す前に反映する。起動前からゲームが動いていることがある。
	a.sup.configure(set)
	a.sup.monitor.Poll()
	a.sup.evaluate(time.Now())

	ctx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	a.restart.stop = cancelRun
	closers = append(closers, func() error { a.install.close(); a.restart.close(); return nil })

	n, rerr := a.gw.Recover()
	if n > 0 {
		a.log.Printf("前回の未完了の仕事を%d件積み直しました", n)
	}
	if rerr != nil {
		a.log.Printf("積み直せない仕事がありました: %v", rerr)
	}

	if opts.Paused {
		a.engine.Pause(true)
	}

	leases := lease.New(a.engine, lease.Options{})
	mux := http.NewServeMux()
	mux.Handle("/", a.gw)
	mux.Handle("/admin/api/", a.admin)
	mux.Handle("/ui/", a.admin)
	if a.auth != nil {
		mux.Handle("/auth/", a.auth.Handler())
	}
	mux.Handle("/orca/v1/gpu-leases", leases)
	mux.Handle("/orca/v1/gpu-leases/", leases)

	wg.Go(func() { a.sup.monitor.Run(bg) })
	wg.Go(func() { a.sup.run(bg) })
	if a.batcher != nil {
		wg.Go(func() { a.sweepBatches(bg) })
	}
	if a.push != nil {
		wg.Go(func() { a.push.Run(bg) })
	}
	a.phone.set(set.Remote.Enabled)

	// 長い生成を切らないよう、書き込みの時間制限は付けない
	srv := &http.Server{Handler: a.drainable(mux), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: serverLog(a.log)}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	a.log.Printf("Orca Port %s: http://%s で待ち受けています(管理画面は /ui/)", opts.Version, l.Addr())

	var again *Restart
	select {
	case <-ctx.Done():
		if errors.As(context.Cause(ctx), &again) {
			a.log.Print("設定を反映するため、起動し直します")
		} else {
			a.log.Print("終了します。llama-server を止めています")
		}
	case err = <-served:
	}
	a.install.close()
	close(done)
	a.phone.set(false)
	// 先に仕事を終わらせると、待っている応答が戻り、Shutdown が進む
	a.engine.Pause(true)
	leases.Close()
	stopped := make(chan error, 1)
	go func() { stopped <- closeEngine() }()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if srv.Shutdown(shutdown) != nil {
		srv.Close()
	}
	closeErr := <-stopped
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if again != nil && err == nil {
		return errors.Join(again, closeErr)
	}
	return errors.Join(err, closeErr)
}

// openCloud はクラウドの接続先と費用の記録を開く。
func (a *App) openCloud(set admin.Settings, closers *[]func() error) error {
	store := a.secrets
	if store == nil {
		store = noSecret{errors.New("鍵の保存先が使えません")}
	}
	a.keys = apikey.New(store, a.cfg.KeyEnv)
	var err error
	if a.cfg.PriceFile != "" {
		a.prices, err = cloud.LoadPrices(a.cfg.PriceFile)
	} else {
		a.prices, err = cloud.DefaultPrices()
	}
	if err != nil {
		a.problem("prices", "価格表を読めないため、費用は不明になります: %v", err)
	}
	a.ledger, err = cloud.OpenLedger(filepath.Join(a.cfg.Dir, "ledger.jsonl"), set.Cloud.Currency, limits(set), nil)
	if err != nil {
		a.problem("ledger", "費用の記録を開けないため、クラウドは止めます: %v", err)
		a.ledger = nil
	} else {
		*closers = append(*closers, a.ledger.Close)
	}
	a.cloud, err = cloud.New(a.cfg.Cloud, a.keys, cloud.Options{Ledger: a.ledger, Prices: a.prices})
	if err != nil {
		return fmt.Errorf("クラウドの設定が不正です: %w", err)
	}
	if a.ledger != nil {
		a.batcher = a.cloud.Batcher(&cloud.FileBatchStore{Path: filepath.Join(a.cfg.Dir, "batches.json")}, a.batchPolicy(set))
	}
	return nil
}

func (a *App) batchPolicy(s admin.Settings) cloud.BatchPolicy {
	p := cloud.BatchPolicy{Enabled: s.Cloud.Enabled && s.Cloud.BatchDiscount}
	for _, x := range s.Apps {
		if _, keyed := (appKeys{a}).AppState(x.App); x.AllowExternal && keyed {
			p.Apps = append(p.Apps, x.App)
		}
	}
	return p
}

// openAuth は端末の認証と通知を用意する。使えなければ、その機能だけ止める。
func (a *App) openAuth() {
	if a.secrets == nil {
		return
	}
	au, err := auth.New(auth.Options{Store: a.secrets, Dir: filepath.Join(a.cfg.Dir, "auth"), TrustLoopback: true})
	if err != nil {
		a.problem("auth", "端末の認証を使えないため、スマホ接続と通知は止めます: %v", err)
		return
	}
	a.auth = au
	p, err := push.New(push.Options{Store: a.secrets, Active: func(id string) bool {
		_, ok := au.Role(id)
		return ok
	}})
	if err != nil {
		a.problem("push", "通知を使えません: %v", err)
		return
	}
	a.push = p
	au.OnRevoke(p.Remove)
}

func (a *App) notify(kind push.Kind, name string) {
	if a.sent != nil {
		a.sent(kind, name)
	}
	if a.push != nil {
		a.push.Notify(kind, name)
	}
}

func (a *App) cloudEnabled() bool {
	return a.ledger != nil && a.settings.get().Cloud.Enabled
}

// item は記録に実行先と費用を足す。順番待ちの排他の中で呼ばれるので、待たない。
func (a *App) item(r core.Record) admin.HistoryItem {
	it := admin.HistoryItem{Record: r, Where: "local", Cost: moneyPtr(0), ErrCode: errorCode(r.Err)}
	c, ok := a.costs.take(r.JobID)
	if a.remotes[r.Model] {
		it.Where = "cloud"
		switch {
		case ok && c.unknown, !ok && r.State == sched.Done:
			it.Cost = nil
		case ok:
			it.Cost = moneyPtr(c.v)
		}
	}
	if r.State == sched.Failed {
		a.log.Printf("仕事 %s が失敗しました(アプリ %s、モデル %s): %s", r.JobID, safe(r.App), safe(r.Model), r.Err)
	}
	return it
}

// safe はアプリから来た名前を1行にする。
func safe(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60])
	}
	return s
}

func (a *App) watch() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.watchers[ch] = true
	return ch, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.watchers, ch)
	}
}

func (a *App) broadcast() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// apply は変わった設定を動いている部品に反映する。
func (a *App) apply() {
	a.applyMu.Lock()
	defer a.applyMu.Unlock()
	v := a.settings.get()
	a.sup.configure(v)
	a.sup.monitor.Poll()
	a.sup.evaluate(time.Now())
	if m, ok := a.engine.(core.Manual); ok {
		m.SetIdleUnload(time.Duration(v.IdleUnloadMinutes) * time.Minute)
	}
	if a.ledger != nil {
		a.ledger.SetLimits(limits(v))
	}
	if a.batcher != nil {
		a.batcher.SetPolicy(a.batchPolicy(v))
	}
	a.gw.SetAliases(v.Aliases, v.DefaultModel)
	a.phone.set(v.Remote.Enabled)
	a.broadcast()
}

// sweepBatches は取り消した一括処理の後始末を、起動時と10分ごとに行う。
func (a *App) sweepBatches(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		a.batcher.Sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) housekeeping() {
	a.records.prune()
	if r := a.gw.RPAC(); r != nil {
		r.Purge()
	}
}

// appKeys は受け口からアプリの鍵を照合する。認証が使えなければ、鍵はすべて無効にする。
type appKeys struct{ a *App }

func (k appKeys) IdentifyApp(key string) (string, bool, bool) {
	if k.a.auth == nil {
		return "", false, false
	}
	return k.a.auth.IdentifyApp(key)
}

func (k appKeys) AppState(id string) (issued, active bool) {
	if k.a.auth == nil {
		return false, false
	}
	return k.a.auth.AppState(id)
}

// policy はアプリごとの方針を受け口に渡す。
type policy struct{ a *App }

func (p policy) App(app, bundle string) gateway.AppPolicy {
	a := p.a
	// 鍵なしで名乗った依頼には、外部送信以外の設定(優先度など)だけを使う
	app, unkeyed := strings.CutSuffix(app, gateway.UnkeyedSuffix)
	_, keyed := appKeys{a}.AppState(app)
	a.mu.Lock()
	if len(a.seen) < 200 && app != "" && !internalApp(app) {
		a.seen[app] = true
	}
	a.mu.Unlock()
	v := a.settings.get()
	s := defaultApp(app)
	if i := slices.IndexFunc(v.Apps, func(x admin.AppSetting) bool { return x.App == app }); i >= 0 {
		s = v.Apps[i]
	}
	enabled := a.cloudEnabled()
	out := gateway.AppPolicy{
		AllowExternal: enabled && s.AllowExternal && keyed && !unkeyed,
		AutoRoute:     s.AllowAutoRoute,
		RPAC:          s.RPAC,
		Prefer: map[string]cloud.Policy{"saving": cloud.PolicySave, "fast": cloud.PolicyFast,
			"quality": cloud.PolicyQuality}[v.Cloud.Policy],
	}
	out.Batch = out.AllowExternal && v.Cloud.BatchDiscount
	if c, ok := appClasses[s.Class]; ok {
		out.Class = &c
	}
	if a.ledger != nil {
		if left, ok := a.ledger.Remaining(app, bundle); ok {
			out.BudgetLeft = &left
		}
	}
	return out
}
