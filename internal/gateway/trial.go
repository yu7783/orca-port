package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/sched"
	"orcaport/internal/store"
)

const (
	sampleBundles = 20      // 控えを持つ束の数の上限
	sampleCount   = 5       // 1つの束で控える件数の上限
	sampleBytes   = 1 << 20 // 1件の本文の上限
)

type sampleSet struct {
	app, key, model string
	bodies          [][]byte
	until           time.Time
	timer           *time.Timer
}

type samples struct {
	mu     sync.Mutex
	sets   map[string]*sampleSet // Engine の束ID
	trials []*Trial
}

// keepSample は束の最初の数件をメモリに控える。Options.Samples が0なら何もしない。
func (g *Gateway) keepSample(bundleID string, req sched.Request, body []byte) {
	n := min(g.opts.Samples, sampleCount)
	if n <= 0 || bundleID == "" || len(body) > sampleBytes || g.remote(req.Model) ||
		!g.policy(req.App, req.BundleKey).AllowExternal { // 比較できないアプリの本文は持たない
		return
	}
	t := g.samples
	t.mu.Lock()
	defer t.mu.Unlock()
	now := g.opts.Now()
	for id, s := range t.sets {
		if !now.Before(s.until) {
			s.timer.Stop()
			delete(t.sets, id)
		}
	}
	s := t.sets[bundleID]
	if s == nil {
		if len(t.sets) >= sampleBundles {
			return
		}
		s = &sampleSet{app: req.App, key: req.BundleKey, model: req.Model, until: now.Add(g.opts.SampleTTL)}
		set := s
		// 使われなくても期限で消す。
		s.timer = time.AfterFunc(g.opts.SampleTTL, func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.sets[bundleID] == set {
				delete(t.sets, bundleID)
			}
		})
		t.sets[bundleID] = s
	}
	// 許可はアプリごとなので、別のアプリや束の本文は混ぜない。
	if len(s.bodies) < n && s.model == req.Model && s.app == req.App && s.key == req.BundleKey {
		s.bodies = append(s.bodies, bytes.Clone(body))
	}
}

// Trial はお試し比較。管理APIから使う。
type Trial struct {
	g        *Gateway
	compare  *cloud.Compare
	bundleID string
	app, key string
	local    string
	cloud    string
	ids      []string
	done     chan struct{}
	start    sync.Once
}

var (
	ErrNoSamples     = errors.New("この束の依頼の控えがありません(控えが無効か、期限切れです)")
	ErrNotCloudModel = errors.New("クラウドのモデルを指定してください")
	ErrNoExternal    = errors.New("このアプリには外部送信が許可されていません。設定で許可してから比較してください")
)

// NewTrial は控えた依頼で比較を用意する。まだどこにも送らない。
func (g *Gateway) NewTrial(bundleID, cloudModel string, items int) (*Trial, error) {
	if !g.remote(cloudModel) {
		return nil, ErrNotCloudModel
	}
	t := g.samples
	t.mu.Lock()
	s := t.sets[bundleID]
	var bodies [][]byte
	if s != nil && g.opts.Now().Before(s.until) {
		bodies = slices.Clone(s.bodies)
	}
	t.mu.Unlock()
	if len(bodies) == 0 {
		return nil, ErrNoSamples
	}
	if !g.policy(s.app, s.key).AllowExternal {
		return nil, ErrNoExternal
	}
	if items <= 0 {
		items = 3
	}
	total := 0
	for _, b := range g.e.Snapshot().Bundles {
		if b.ID == bundleID {
			total = b.Total
		}
	}
	tr := &Trial{g: g, bundleID: bundleID, app: s.app, key: s.key, local: s.model, cloud: cloudModel, done: make(chan struct{})}
	tr.compare = cloud.NewCompare(cloud.CompareConfig{App: s.app, Bundle: s.key, LocalModel: s.model, CloudModel: cloudModel,
		Items: items, Total: total, TTL: g.opts.SampleTTL, Estimate: g.opts.Estimate, Now: g.opts.Now})
	for i, body := range bodies {
		id := strconv.Itoa(i + 1)
		if tr.compare.Add(id, body) {
			tr.ids = append(tr.ids, id)
		}
	}
	t.mu.Lock()
	t.trials = append(t.trials, tr)
	if len(t.trials) > sampleBundles {
		t.trials[0].compare.Clear()
		t.trials = t.trials[1:]
	}
	t.mu.Unlock()
	return tr, nil
}

// Estimate は試し分のクラウドの費用の見積もり。
func (t *Trial) Estimate() (int64, bool) { return t.compare.CloudEstimate() }

// Report は進み具合と結果。結果の本文を含むので、このPCの画面にだけ返すこと。
func (t *Trial) Report() cloud.CompareReport { return t.compare.Report() }

// Done は承認後の実行がすべて終わると閉じる。
func (t *Trial) Done() <-chan struct{} { return t.done }

// Approve は利用者の承認を記録し、両方での実行を始める。
func (t *Trial) Approve() error {
	pol := t.g.policy(t.app, t.key)
	if !pol.AllowExternal {
		return ErrNoExternal
	}
	if err := t.compare.Approve(pol.BudgetLeft); err != nil {
		return err
	}
	t.start.Do(func() {
		var wg sync.WaitGroup
		for _, id := range t.ids {
			for _, cloudSide := range []bool{false, true} {
				wg.Go(func() { t.compare.Run(t.g.root, id, cloudSide, t.exec) })
			}
		}
		go func() { wg.Wait(); close(t.done) }()
	})
	return nil
}

func (t *Trial) exec(ctx context.Context, model string, body []byte) (*http.Response, error) {
	g := t.g
	req := sched.Request{App: t.app + " (お試し比較)", Model: model, BundleKey: "trial:" + t.bundleID,
		BundleLabel: "お試し比較", PromptTokens: estimateTokens(string(body))}
	var out captured
	h, err := g.e.Submit(req, g.guard(t.app, t.key, model, func(run context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
		// guard が載せた依頼元を優先し、費用の通知などは呼び出し元の ctx から引く。
		res, err := be.Do(valueContext{run, ctx}, model, chatPath, http.Header{"Content-Type": {"application/json"}}, body)
		if err != nil {
			return failed(run, sched.Result{}, err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(io.LimitReader(res.Body, g.opts.MaxBodyBytes))
		if err != nil {
			return failed(run, sched.Result{}, errTruncated)
		}
		if !ctl.Sent() {
			return failed(run, sched.Result{}, core.ErrPreempted)
		}
		out = captured{res.StatusCode, res.Header, b}
		return sched.Result{State: sched.Done}, nil
	}))
	if err != nil {
		return nil, err
	}
	if _, err := h.Wait(ctx); err != nil {
		h.Cancel()
		return nil, err
	}
	return &http.Response{StatusCode: out.status, Header: out.header, Body: io.NopCloser(bytes.NewReader(out.body))}, nil
}

// Choose は残りの実行先を決める。以後の同じ束の依頼に適用し、クラウドを選んだ場合は
// 順番待ちの受付番号方式の仕事も移す。moved は移した件数。
func (t *Trial) Choose(useCloud bool) (moved int, err error) {
	g := t.g
	model := t.local
	if useCloud {
		if !g.policy(t.app, t.key).AllowExternal {
			return 0, ErrNoExternal
		}
		model = t.cloud
	}
	g.routes.mu.Lock()
	if len(g.routes.overrides) >= pinMax {
		clear(g.routes.overrides)
	}
	g.routes.overrides[overrideKey(t.app, t.key, t.local)] = pin{model, g.opts.Now().Add(pinTTL)}
	g.routes.mu.Unlock()
	if !useCloud {
		return 0, nil
	}
	s := g.orca
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	for _, j := range s.st.Jobs() {
		if j.State != store.Accepted {
			continue
		}
		var old core.Handle
		s.mu.Lock()
		live := s.live[j.ID]
		if live != nil && !live.done && live.bundle == t.bundleID {
			old = live.h
		}
		s.mu.Unlock()
		if old == nil {
			continue
		}
		p, body, err := g.savedJob(j)
		if err != nil || p.Model == model || j.App != t.app || p.Key != t.key {
			continue
		}
		p.Model = model
		s.mu.Lock()
		live.runs++ // 前の回を無効にしてから取り消す。保存した状態は変えない
		s.mu.Unlock()
		old.Cancel()
		s.st.Requeue(j.ID)
		if err := g.launch(j.ID, j.App, p, body); err != nil {
			s.st.Fail(j.ID, "クラウドに移せません: "+err.Error())
			continue
		}
		moved++
	}
	return moved, nil
}
