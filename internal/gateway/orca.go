package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
	"orcaport/internal/store"
)

// orcaParams は本文の外の指定。再起動後に同じ形で積み直すために保存する。
type orcaParams struct {
	Model  string       `json:"model"`
	Class  *sched.Class `json:"class,omitempty"`
	Key    string       `json:"key,omitempty"` // アプリが付けた束のID
	Label  string       `json:"label,omitempty"`
	Total  int          `json:"total,omitempty"`
	Prompt int          `json:"prompt,omitempty"`
	Max    int          `json:"max,omitempty"`
	Idem   string       `json:"idem,omitempty"`
	Hash   string       `json:"hash,omitempty"` // 依頼の本文の同一性の確認用
	Auto   bool         `json:"auto,omitempty"` // 自動の別名が指定された
}

// liveJob はこのプロセスで Engine に積んだ仕事。
type liveJob struct {
	h        core.Handle
	engineID string
	bundle   string // Engine の束ID
	sid      string // 保存する束ID
	key      string
	runs     int
	done     bool
	output   int
	restarts int
	errText  string // 保存先に書けなかった失敗
}

type orcaState struct {
	st jobStore

	submitMu sync.Mutex // 冪等キーの確認と受付、再実行を1つずつ行う
	mu       sync.Mutex
	live     map[string]*liveJob
	wg       sync.WaitGroup

	syncMu sync.Mutex // 束の状態の保存と復元
	stop   func()
}

func newOrcaState(opts Options) *orcaState {
	s := &orcaState{live: map[string]*liveJob{}, st: newMemStore(opts.Now)}
	if opts.Store != nil {
		s.st = opts.Store
	}
	return s
}

// bundleID は束の保存用ID。Engine の束IDは再起動で変わるので、まとめ方と同じ材料から作る。
func bundleID(app, model, key string) string {
	if key != "" {
		model = ""
	}
	sum := sha256.Sum256([]byte(app + "\x00" + model + "\x00" + key))
	return "s" + hex.EncodeToString(sum[:8])
}

// launch は保存済みの仕事を Engine に積む。
func (g *Gateway) launch(id string, app string, p orcaParams, body []byte) error {
	s := g.orca
	s.mu.Lock()
	j := s.live[id]
	if j == nil {
		j = &liveJob{}
		s.live[id] = j
	}
	previous := j.runs
	runs := previous + 1
	j.runs = runs
	s.mu.Unlock()
	// Engine は終わったIDを受け付けないので、再実行には別のIDを使う。
	engineID := id
	if runs > 1 {
		engineID += "." + strconv.Itoa(runs)
	}
	req := sched.Request{JobID: engineID, App: app, Model: p.Model, Class: p.Class, BundleKey: p.Key,
		BundleLabel: p.Label, BundleTotal: p.Total, PromptTokens: p.Prompt, MaxTokens: p.Max}
	// stale は別の実行先へ積み直して、この回が無効になったこと。
	stale := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return j.runs > runs
	}

	var mu sync.Mutex
	var res []byte
	deliver := func(b []byte) {
		mu.Lock()
		res = b
		mu.Unlock()
	}
	requeue := func(ctx context.Context) {
		if errors.Is(context.Cause(ctx), core.ErrPreempted) && !stale() {
			s.st.Requeue(id)
		}
	}
	exec := g.guard(app, p.Key, p.Model, func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
		if stale() {
			return sched.Result{State: sched.Cancelled}, core.ErrCancelled
		}
		// 実行開始を保存してから実行する。
		if err := s.st.Start(id); err != nil {
			saved, ok := s.st.Get(id)
			switch {
			case ok && saved.State == store.Running: // Engine による同じ仕事のやり直し
			case ok && saved.State == store.Cancelled:
				return sched.Result{State: sched.Cancelled}, core.ErrCancelled
			default:
				return failed(ctx, sched.Result{}, errors.New("実行の開始を保存できません: "+err.Error()))
			}
		}
		c, result, err := fetch(ctx, be, p.Model, chatPath, body)
		if err != nil {
			requeue(ctx)
			return failed(ctx, result, err)
		}
		if !ctl.Sent() {
			if !stale() {
				s.st.Requeue(id)
			}
			return failed(ctx, result, core.ErrPreempted)
		}
		deliver(c.body)
		return result, nil
	})

	var h core.Handle
	var err error
	if g.batchable(app, p) {
		h = g.startBatch(id, engineID, app, p, body, deliver, func() (core.Handle, error) {
			s.st.Requeue(id)
			return g.e.Submit(req, exec)
		})
	} else if h, err = g.e.Submit(req, exec); err != nil {
		s.mu.Lock()
		j.runs = previous
		if previous == 0 {
			delete(s.live, id)
		}
		s.mu.Unlock()
		return err
	}
	view, _ := g.e.Job(h.ID())
	s.mu.Lock()
	*j = liveJob{h: h, engineID: engineID, bundle: view.BundleID, sid: bundleID(app, p.Model, p.Key), key: p.Key, runs: runs}
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		result, err := h.Wait(context.Background())
		if stale() {
			return
		}
		view, _ := g.e.Job(engineID)
		mu.Lock()
		out := res
		mu.Unlock()
		if out != nil && err == nil {
			out, result, err = g.escalateJob(id, engineID, req, p, body, out, result)
		}

		var saveErr error
		switch {
		case out != nil && (err == nil || errors.Is(err, core.ErrClosed)):
			saveErr = s.st.Finish(id, out)
		case errors.Is(err, core.ErrClosed):
			// 本体の終了は取り消しではない。待機に戻して次の起動で続ける。
			if saved, ok := s.st.Get(id); ok && saved.State == store.Running && g.unsafeResend(app, p) {
				s.st.Fail(id, unsafeResendText)
			} else {
				s.st.Requeue(id)
			}
		case errors.Is(err, core.ErrCancelled) || result.State == sched.Cancelled:
			saveErr = s.st.Cancel(id)
		case err != nil:
			saveErr = s.st.Fail(id, err.Error())
		}
		errText := ""
		// ErrState は先に取り消された場合で、保存した状態が正しい。
		if saveErr != nil && !errors.Is(saveErr, store.ErrState) && !errors.Is(saveErr, store.ErrNotFound) && !errors.Is(saveErr, store.ErrClosed) {
			errText = "結果を保存できませんでした: " + saveErr.Error()
			s.st.Fail(id, errText)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if j.runs == runs {
			j.done, j.errText = true, errText
			j.output, j.restarts = max(result.OutputTokens, view.OutputTokens), view.Restarts
		}
	}()
	return nil
}

const unsafeResendText = "クラウドへ送った後に本体が止まり、課金されたか分かりません。二重に課金しないよう、自動では送り直しません。必要なら再実行してください"

// unsafeResend は、送り直すと二重に課金されうる仕事か。
// 一括処理は仕事の番号で続きを確かめるので、送り直しにならない。
func (g *Gateway) unsafeResend(app string, p orcaParams) bool {
	return g.remote(p.Model) && !g.batchable(app, p)
}

// escalateJob はローカルの結果が失敗なら、別の仕事としてクラウドでやり直す。
// やり直しが失敗した場合は、ローカルの結果を返す。
func (g *Gateway) escalateJob(id, engineID string, req sched.Request, p orcaParams, body, local []byte, result sched.Result) ([]byte, sched.Result, error) {
	m, ok := find(g.models(), p.Model)
	if !ok || m.Spec.Remote {
		return local, result, nil
	}
	bad := badResponse(local, newAsk(body).wantJSON)
	g.outcome(req.App, p.Model, bad)
	if !bad {
		return local, result, nil
	}
	cm, ok := g.escalation(req, p.Auto, m, body)
	if !ok {
		return local, result, nil
	}
	req.JobID, req.Model = engineID+".e", cm.Spec.Name
	next, _ := rewriteBody(body, cm.Spec.Name)
	var up []byte
	h, err := g.e.Submit(req, g.guard(req.App, p.Key, cm.Spec.Name, func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
		c, r, err := fetch(ctx, be, cm.Spec.Name, chatPath, next)
		if err != nil {
			return failed(ctx, r, err)
		}
		if !ctl.Sent() {
			return failed(ctx, r, core.ErrPreempted)
		}
		up = c.body
		return r, nil
	}))
	if err != nil {
		if errors.Is(err, core.ErrClosed) {
			return nil, result, err
		}
		return local, result, nil
	}
	s := g.orca
	s.mu.Lock()
	if j := s.live[id]; j != nil {
		j.h, j.engineID = h, req.JobID
	}
	s.mu.Unlock()
	// 差し替える前に取り消されていた場合。
	if saved, ok := s.st.Get(id); ok && saved.State == store.Cancelled {
		h.Cancel()
	}
	r, err := h.Wait(context.Background())
	switch {
	case errors.Is(err, core.ErrCancelled):
		return nil, r, err
	case err != nil: // 本体の終了も含む。積み直すとクラウドへ二重に送りうるので、手元の結果で終える
		return local, result, nil
	}
	return markEscalated(up), r, nil
}

// savedJob は保存した仕事の指定と本文を読む。
func (g *Gateway) savedJob(j store.Job) (p orcaParams, body []byte, err error) {
	if err = json.Unmarshal(j.Params, &p); err == nil {
		body, err = g.orca.st.Request(j.ID)
	}
	return p, body, err
}

// findIdem は同じアプリの同じ冪等キーの仕事を探す。
func (g *Gateway) findIdem(app, key string) (store.Job, orcaParams, bool) {
	for _, j := range g.orca.st.Jobs() {
		var p orcaParams
		if j.App == app && json.Unmarshal(j.Params, &p) == nil && p.Idem == key {
			return j, p, true
		}
	}
	return store.Job{}, orcaParams{}, false
}

func (g *Gateway) orcaSubmit(w http.ResponseWriter, r *http.Request) {
	var f struct {
		App    string `json:"app"`
		Bundle struct {
			ID    string `json:"id"`
			Label string `json:"label"`
			Total int    `json:"total"`
		} `json:"bundle"`
		Priority       string          `json:"priority"`
		IdempotencyKey string          `json:"idempotencyKey"`
		Request        json.RawMessage `json:"request"`
	}
	if _, ok := g.readBody(w, r, &f); !ok {
		return
	}
	bad := func(msg string) { writeError(w, styleOpenAI, http.StatusBadRequest, msg) }
	req, ok := g.meta(w, r, styleOpenAI, f.App)
	if !ok {
		return
	}
	var err error
	var inner chatFields
	if len(f.Request) == 0 || json.Unmarshal(f.Request, &inner) != nil {
		bad("request は /v1/chat/completions と同じ形のオブジェクトで指定してください")
		return
	}
	if inner.Stream != nil && *inner.Stream {
		bad("受付番号方式では stream=true を使えません")
		return
	}
	// 本文の指定はヘッダーより優先する。
	if f.Bundle.ID != "" {
		req.BundleKey = f.Bundle.ID
	}
	if f.Bundle.Label != "" {
		req.BundleLabel = f.Bundle.Label
	}
	if f.Bundle.Total < 0 {
		bad("bundle.total は0以上で指定してください")
		return
	}
	if f.Bundle.Total > 0 {
		req.BundleTotal = f.Bundle.Total
	}
	if f.Priority != "" {
		if req.Class, err = parseClass(f.Priority); err != nil {
			bad(err.Error())
			return
		}
	}
	if len(f.IdempotencyKey) > 256 {
		bad("idempotencyKey は256バイト以内にしてください")
		return
	}
	inner.apply(&req)
	a := newAsk(f.Request)
	c, ok := g.choose(w, styleOpenAI, inner.Model, &req, a)
	if !ok {
		return
	}
	m := c.m
	var compact bytes.Buffer
	json.Compact(&compact, f.Request)
	sum := sha256.Sum256(compact.Bytes())
	p := orcaParams{Model: m.Spec.Name, Class: req.Class, Key: req.BundleKey, Label: req.BundleLabel,
		Total: req.BundleTotal, Prompt: req.PromptTokens, Max: req.MaxTokens,
		Idem: f.IdempotencyKey, Hash: hex.EncodeToString(sum[:]), Auto: c.auto}
	body := upstreamBody(w, f.Request, m, c.aliased)

	s := g.orca
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	g.sweepLive()
	if p.Idem != "" {
		if old, saved, found := g.findIdem(req.App, p.Idem); found {
			if saved.Hash != p.Hash {
				writeError(w, styleOpenAI, http.StatusConflict, "同じ idempotencyKey で本文の違う依頼が受付済みです")
				return
			}
			g.writeAccepted(w, old.ID)
			return
		}
	}
	id := "o-" + rand.Text()
	sid := bundleID(req.App, p.Model, p.Key)
	err = s.st.Accept(store.NewJob{ID: id, BundleID: sid, App: req.App, Params: encode(p), Request: body})
	if err != nil {
		writeError(w, styleOpenAI, http.StatusServiceUnavailable, "仕事を保存できないため受け付けられません: "+err.Error())
		return
	}
	if err := g.launch(id, req.App, p, body); err != nil {
		// 積めなかった仕事は残さない。残すと次の起動で勝手に実行される。
		s.st.Delete(id)
		status, msg := g.submitError(err, p.Model)
		writeError(w, styleOpenAI, status, msg)
		return
	}
	g.noteJob(id, req, p, c.reason, body)
	g.saveBundle(sid, req.App, p)
	g.writeAccepted(w, id)
}

// noteJob は受付番号方式の仕事の選んだ理由と、お試し比較の控えを残す。
func (g *Gateway) noteJob(id string, req sched.Request, p orcaParams, reason string, body []byte) {
	s := g.orca
	s.mu.Lock()
	var bundle, engineID string
	if j := s.live[id]; j != nil {
		bundle, engineID = j.bundle, j.engineID
	}
	s.mu.Unlock()
	req.Model = p.Model
	if reason != "" {
		where := "local"
		if g.remote(p.Model) {
			where = "cloud"
		}
		g.record(RouteInfo{JobID: engineID, BundleID: bundle, App: req.App, Model: p.Model, Where: where, Reason: reason, Time: g.opts.Now()})
	}
	g.keepSample(bundle, req, body)
}

// saveBundle は束の名前と件数を残す。保留などは保存済みの値を保つ。
func (g *Gateway) saveBundle(sid, app string, p orcaParams) {
	s := g.orca
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	b := store.Bundle{ID: sid, App: app}
	var last int64
	for _, old := range s.st.Bundles() {
		last = max(last, old.Order)
		if old.ID == sid {
			b = old
		}
	}
	if b.Order == 0 {
		b.Order = last + 1
	}
	if p.Label != "" {
		b.Label = p.Label
	}
	if p.Total > 0 {
		b.Total = p.Total
	}
	// 失敗しても仕事は保存済みなので、受付は取り消さない。
	s.st.PutBundle(b)
}

// sweepLive は保存先から消えた仕事の控えを捨てる。
func (g *Gateway) sweepLive() {
	s := g.orca
	s.mu.Lock()
	var done []string
	for id, j := range s.live {
		if j.done {
			done = append(done, id)
		}
	}
	s.mu.Unlock()
	for _, id := range done {
		if _, ok := s.st.Get(id); !ok {
			s.mu.Lock()
			delete(s.live, id)
			s.mu.Unlock()
		}
	}
}

// Recover は保存された未完了の仕事を受付順に積み直し、束の優先度・保留・順番を戻す。
// 起動時に、接続を受け始める前に呼ぶ。実行途中だった仕事はもう一度実行される。
func (g *Gateway) Recover() (int, error) {
	s := g.orca
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	saved := s.st.Bundles() // 積み直しで変わる前に読む
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	// 保留や順番を戻し終える前に実行が始まらないようにする。
	if !g.e.Snapshot().Paused {
		g.e.Pause(true)
		defer g.e.Pause(false)
	}

	n := 0
	var errs []error
	engineIDs := map[string]string{} // 保存の束ID→Engine の束ID
	for _, j := range s.st.Jobs() {
		s.mu.Lock()
		_, running := s.live[j.ID]
		s.mu.Unlock()
		if running || j.State.Finished() {
			continue
		}
		p, body, err := g.savedJob(j)
		// Attempts は、実行を始めたまま終わりを記録できなかった回数
		if err == nil && j.Attempts > 0 && g.unsafeResend(j.App, p) {
			s.st.Fail(j.ID, unsafeResendText)
			continue
		}
		if err == nil {
			// 正常に終了しなかった場合は running のままのことがある。
			s.st.Requeue(j.ID)
			err = g.launch(j.ID, j.App, p, body)
		}
		if err != nil {
			errs = append(errs, err)
			if !errors.Is(err, core.ErrClosed) {
				s.st.Fail(j.ID, "再起動後に積み直せません: "+err.Error())
			}
			continue
		}
		n++
		s.mu.Lock()
		engineIDs[s.live[j.ID].sid] = s.live[j.ID].bundle
		s.mu.Unlock()
	}

	var prev string
	for _, b := range saved {
		eid := engineIDs[b.ID]
		if eid == "" {
			continue
		}
		switch c, ok := classByName[b.Priority]; {
		case b.Priority == pinnedTop:
			errs = append(errs, g.e.Move(0, sched.Move{BundleID: eid, Top: true}))
		case ok:
			errs = append(errs, g.e.SetClass(0, eid, c))
		}
		if b.Held {
			errs = append(errs, g.e.Hold(0, eid, true))
		}
		// 同じ優先度で順番が逆転している場合だけ直す。むやみに手動扱いにしない。
		if prev != "" {
			views := g.e.Snapshot().Bundles
			i := slices.IndexFunc(views, func(v sched.BundleView) bool { return v.ID == prev })
			k := slices.IndexFunc(views, func(v sched.BundleView) bool { return v.ID == eid })
			if i >= 0 && k >= 0 && k < i && views[i].Class == views[k].Class {
				errs = append(errs, g.e.Move(0, sched.Move{BundleID: eid, After: prev}))
			}
		}
		prev = eid
	}
	return n, errors.Join(errs...)
}

const pinnedTop = "top"

var classByName = map[string]sched.Class{"background": sched.Background, "normal": sched.Normal, "interactive": sched.Interactive, "urgent": sched.Urgent}

// watchBundles は画面などで変えた束の状態を、変化のたびに保存する。
func (g *Gateway) watchBundles() {
	changed, unsubscribe := g.e.Subscribe()
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		// 期限切れの仕事を保存先から消す。
		sweep := time.NewTicker(10 * time.Minute)
		defer sweep.Stop()
		for {
			select {
			case <-changed:
				g.syncBundles()
			case <-sweep.C:
				g.opts.Store.Sweep()
			case <-quit:
				return
			}
		}
	}()
	g.orca.stop = sync.OnceFunc(func() {
		close(quit)
		<-done
		unsubscribe()
	})
}

func (g *Gateway) syncBundles() {
	s := g.orca
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	s.mu.Lock()
	sids := map[string]string{} // Engine の束ID→保存の束ID
	for _, j := range s.live {
		if !j.done && j.bundle != "" {
			sids[j.bundle] = j.sid
		}
	}
	s.mu.Unlock()
	saved := map[string]store.Bundle{}
	for _, b := range s.st.Bundles() {
		saved[b.ID] = b
	}

	var now []store.Bundle
	var orders []int64
	for _, v := range g.e.Snapshot().Bundles {
		b, ok := saved[sids[v.ID]]
		if !ok || v.Waiting+v.Running == 0 {
			continue
		}
		b.Held, b.Priority = v.Held, ""
		switch {
		case v.Pinned:
			b.Priority = pinnedTop
		case v.Source == sched.ByUser:
			for name, c := range classByName {
				if c == v.Class {
					b.Priority = name
				}
			}
		}
		now = append(now, b)
		orders = append(orders, b.Order)
	}
	// 持っている並びの番号を、現在の順に配り直す。
	slices.Sort(orders)
	for i, b := range now {
		b.Order = orders[i]
		old := saved[b.ID]
		if b.Held != old.Held || b.Priority != old.Priority || b.Order != old.Order {
			s.st.PutBundle(b)
		}
	}
}

// Close は束の監視を止め、終了した仕事の保存を待つ。
// Engine を閉じた後、保存先を閉じる前に呼ぶ。
func (g *Gateway) Close() error {
	// 一括処理の確認とお試し比較を止める。一括処理は次の起動で続ける。
	g.stop(core.ErrClosed)
	if g.rpac != nil {
		g.rpac.Close()
	}
	g.samples.mu.Lock()
	for _, t := range g.samples.trials {
		t.compare.Clear()
	}
	for id, set := range g.samples.sets {
		set.timer.Stop()
		delete(g.samples.sets, id)
	}
	g.samples.mu.Unlock()
	if g.orca.stop != nil {
		g.orca.stop()
	}
	done := make(chan struct{})
	go func() {
		g.orca.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("終わらない仕事があるため、保存を待たずに閉じます")
	}
}

// orcaFind は保存された仕事と、このプロセスでの控えの写しを返す。
func (g *Gateway) orcaFind(w http.ResponseWriter, id string) (store.Job, liveJob, bool) {
	s := g.orca
	saved, ok := s.st.Get(id)
	if !ok {
		writeError(w, styleOpenAI, http.StatusNotFound, "仕事が見つかりません。結果の保持期限が切れた可能性があります")
		return saved, liveJob{}, false
	}
	var live liveJob
	s.mu.Lock()
	if j := s.live[id]; j != nil {
		live = *j
	}
	s.mu.Unlock()
	if live.errText != "" {
		saved.State, saved.Error = store.Failed, live.errText
	}
	return saved, live, true
}

func stateName(s store.State) sched.JobState {
	if s == store.Accepted {
		return sched.Waiting
	}
	return sched.JobState(s)
}

func (g *Gateway) writeAccepted(w http.ResponseWriter, id string) {
	saved, _, ok := g.orcaFind(w, id)
	if !ok {
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id": id, "bundleId": saved.BundleID, "state": stateName(saved.State), "persistent": g.orca.st.Persistent(),
	})
}

func (g *Gateway) writeJob(w http.ResponseWriter, id string) {
	saved, live, ok := g.orcaFind(w, id)
	if !ok {
		return
	}
	out := map[string]any{"id": id, "bundleId": saved.BundleID, "state": stateName(saved.State), "outputTokens": live.output, "restarts": live.restarts}
	if saved.Error != "" {
		out["error"] = strings.TrimSpace(saved.Error)
	}
	if !saved.State.Finished() && live.engineID != "" {
		view, _ := g.e.Job(live.engineID)
		out["outputTokens"], out["restarts"] = view.OutputTokens, view.Restarts
		if view.Reason != nil {
			out["reason"] = view.Reason
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) orcaStatus(w http.ResponseWriter, r *http.Request) {
	g.writeJob(w, r.PathValue("id"))
}

func (g *Gateway) orcaResult(w http.ResponseWriter, r *http.Request) {
	saved, _, ok := g.orcaFind(w, r.PathValue("id"))
	if !ok {
		return
	}
	switch saved.State {
	case store.Done:
		body, err := g.orca.st.Result(saved.ID)
		if err != nil {
			writeError(w, styleOpenAI, http.StatusBadGateway, "結果を読めません: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		var mark struct {
			Escalated bool `json:"orca_escalated"`
		}
		if json.Unmarshal(body, &mark) == nil && mark.Escalated {
			w.Header().Set("X-Orca-Escalated", "1")
		}
		w.Write(body)
	case store.Failed:
		writeError(w, styleOpenAI, http.StatusBadGateway, saved.Error)
	case store.Cancelled:
		writeError(w, styleOpenAI, http.StatusGone, "この仕事は取り消されました")
	default:
		writeError(w, styleOpenAI, http.StatusConflict, "まだ完了していません")
	}
}

func (g *Gateway) orcaDelete(w http.ResponseWriter, r *http.Request) {
	saved, live, ok := g.orcaFind(w, r.PathValue("id"))
	if !ok {
		return
	}
	if !saved.State.Finished() {
		// 先に保存する。直後に落ちても、取り消した仕事が再開しないように。
		if err := g.orca.st.Cancel(saved.ID); err != nil && !errors.Is(err, store.ErrState) {
			writeError(w, styleOpenAI, http.StatusServiceUnavailable, "取り消しを保存できません: "+err.Error())
			return
		}
		if live.h != nil {
			live.h.Cancel()
		}
	}
	g.writeJob(w, saved.ID)
}

func (g *Gateway) orcaRetry(w http.ResponseWriter, r *http.Request) {
	s := g.orca
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	saved, _, ok := g.orcaFind(w, r.PathValue("id"))
	if !ok {
		return
	}
	var p orcaParams
	json.Unmarshal(saved.Params, &p)
	if saved.State != store.Failed {
		writeError(w, styleOpenAI, http.StatusConflict, "再実行できるのは失敗した仕事だけです")
		return
	}
	if err := s.st.Retry(saved.ID); err != nil {
		writeError(w, styleOpenAI, http.StatusConflict, "再実行できません: "+err.Error())
		return
	}
	body, err := s.st.Request(saved.ID)
	if err == nil {
		err = g.launch(saved.ID, saved.App, p, body)
	}
	if err != nil {
		s.st.Fail(saved.ID, "再実行できません: "+err.Error())
		status, msg := g.submitError(err, p.Model)
		writeError(w, styleOpenAI, status, msg)
		return
	}
	g.saveBundle(saved.BundleID, saved.App, p)
	g.writeAccepted(w, saved.ID)
}

// orcaBundle は束の状況を返す。id は受付時の bundleId。
// アプリが付けた束のIDでも引けるが、同じIDを複数のアプリが使うと新しい方になる。
func (g *Gateway) orcaBundle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap := g.e.Snapshot()
	find := func(id string) int {
		return slices.IndexFunc(snap.Bundles, func(b sched.BundleView) bool { return b.ID == id })
	}
	i := -1
	var newest time.Time
	s := g.orca
	s.mu.Lock()
	for _, j := range s.live {
		if k := find(j.bundle); (j.sid == id || j.key == id) && k >= 0 && !snap.Bundles[k].LastSeen.Before(newest) {
			i, newest = k, snap.Bundles[k].LastSeen
		}
	}
	s.mu.Unlock()
	if i < 0 {
		i = find(id) // 互換APIで作られた束は Engine のIDで引く
	}
	if i < 0 {
		writeError(w, styleOpenAI, http.StatusNotFound, "束が見つかりません。しばらく仕事が届かない束は消えます")
		return
	}
	b := snap.Bundles[i]
	// 全件数が分かるときは未着の分も残りに数える。
	remaining := b.Waiting + b.Running
	if b.Total > 0 {
		remaining = max(remaining, b.Total-b.Done-b.Failed)
	}
	writeJSON(w, http.StatusOK, struct {
		sched.BundleView
		Remaining int `json:"remaining"`
	}{b, remaining})
}
