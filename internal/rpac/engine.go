package rpac

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
)

// Request は1回の依頼。
type Request struct {
	App           string
	Messages      []json.RawMessage
	Tools         json.RawMessage // ツール定義。量の計算にだけ使う
	ContextTokens int             // 送り先モデルの文脈長
	ReserveTokens int             // 返答用に空ける量(0なら文脈長の15%)
	Confidential  bool
	Cloud         *CloudPolicy // nil ならローカル
	Wait          bool         // 上限を超えるとき、圧縮の完了を待つ
}

// Result は送るべき内容と画面に出す数字。
type Result struct {
	Messages       []json.RawMessage
	Compressed     bool
	Overflow       bool // Messages が上限を超える。長い文脈のモデルに回すこと
	Compressing    bool // 裏で要約を作成中
	OriginalTokens int  // 原文の見積もり(ツール定義を含む)
	SentTokens     int
	Limit          int
	Covered        int // 要約に置き換えた件数(systemを除く)
	SearchHits     int
	CloudReason    string // クラウドで今回切り替えた理由
	Conversation   string // Delete に渡す会話の識別子
	LastError      string // この会話の直前の要約の失敗
}

// Options は Engine の設定。
type Options struct {
	Config         Config
	Store          Store         // nil ならメモリ
	Summarizer     Summarizer    // 必須
	Retention      time.Duration // 保持期限(0なら30日)
	SummaryTimeout time.Duration // 圧縮1回の期限(0なら30分)
	Now            func() time.Time
}

// Engine は圧縮の本体。初期状態はどのアプリも無効。
type Engine struct {
	o      Options
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	enabled map[string]bool
	jobs    map[[2]string]*job
	errs    map[[2]string]string
}

type job struct {
	done   chan struct{}
	cancel context.CancelFunc
	dead   bool // 会話が削除されたので保存しない
}

// New は Engine を作る。使い終わったら Close を呼ぶ。
func New(o Options) (*Engine, error) {
	if o.Summarizer == nil {
		return nil, errors.New("rpac: Summarizer がありません")
	}
	if o.Store == nil {
		o.Store = NewMemStore()
	}
	if o.Retention <= 0 {
		o.Retention = 30 * 24 * time.Hour
	}
	if o.SummaryTimeout <= 0 {
		o.SummaryTimeout = 30 * time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Engine{o: o, ctx: ctx, cancel: cancel,
		enabled: map[string]bool{}, jobs: map[[2]string]*job{}, errs: map[[2]string]string{}}, nil
}

// Close は実行中の要約を止めて待つ。
func (e *Engine) Close() {
	e.mu.Lock()
	e.cancel()
	e.mu.Unlock()
	e.wg.Wait()
}

// Wait は実行中の要約がすべて終わるまで待つ。
func (e *Engine) Wait() { e.wg.Wait() }

// SetEnabled はアプリごとに有効・無効を切り替える。
func (e *Engine) SetEnabled(app string, on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.enabled[app] = on
}

// Delete は会話の要約を完全に消し、作成中のものも捨てる。
func (e *Engine) Delete(app, conversation string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	k := [2]string{app, conversation}
	if j := e.jobs[k]; j != nil {
		j.dead = true
		j.cancel()
	}
	delete(e.errs, k)
	return e.o.Store.Delete(app, conversation)
}

// DeleteApp はアプリの要約をすべて消す。
func (e *Engine) DeleteApp(app string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, j := range e.jobs {
		if k[0] == app {
			j.dead = true
			j.cancel()
		}
	}
	for k := range e.errs {
		if k[0] == app {
			delete(e.errs, k)
		}
	}
	return e.o.Store.DeleteApp(app)
}

// Purge は保持期限を過ぎた要約を消す。定期的に呼ぶ。
func (e *Engine) Purge() (int, error) { return e.o.Store.Purge(e.o.Now().Add(-e.o.Retention)) }

// chain は systemを除くメッセージ列の先頭からのハッシュ。
// system はアプリが時刻などを入れるので含めない(要約の材料にもしない)。
func chain(app string, msgs []Message) (hashes []string, index []int) {
	prev := sha256.Sum256([]byte("rpac1\x00" + app))
	for i, m := range msgs {
		if m.pinned() {
			continue
		}
		h := sha256.New()
		h.Write(prev[:])
		for _, f := range []string{m.Role, m.Text, m.calls, m.ToolCallID, m.name, m.other, strconv.Itoa(m.Images)} {
			fmt.Fprintf(h, "%d:%s", len(f), f)
		}
		h.Sum(prev[:0])
		hashes = append(hashes, hex.EncodeToString(prev[:]))
		index = append(index, i)
	}
	return hashes, index
}

// found は一致した要約と、その NC が始まる添字。
type found struct {
	Snapshot
	cut int
	ok  bool
}

// lookup は一番長く一致する要約(latest)と、送信に使ったことがある要約(applied)を返す。
func (e *Engine) lookup(app string, msgs []Message, hashes []string, index []int) (latest, applied found, err error) {
	expired := e.o.Now().Add(-e.o.Retention)
	// 最後のまとまりは必ず原文で送るので、末尾そのものは対象にしない。
	for i := len(hashes) - 2; i >= 0; i-- {
		s, ok, err := e.o.Store.Get(app, hashes[i])
		if err != nil {
			return latest, applied, err
		}
		if !ok || s.Updated.Before(expired) || s.Covered != i+1 || splits(msgs, index[i]+1) {
			continue
		}
		f := found{s, index[i] + 1, true}
		if !latest.ok {
			latest = f
		}
		if s.Applied {
			return latest, f, nil
		}
	}
	return latest, applied, nil
}

// assemble は PAC → 記録 → NC の順に並べる。要約が無ければ原文のまま。
func assemble(msgs []Message, f found) (out []json.RawMessage, tokens int) {
	if !f.ok {
		for _, m := range msgs {
			out = append(out, m.Raw)
		}
		return out, total(msgs)
	}
	for i, m := range msgs {
		if m.pinned() && i < f.cut {
			out = append(out, m.Raw)
			tokens += m.Tokens()
		}
	}
	rec := record(f.Snapshot)
	rest := msgs[f.cut:]
	tokens += total(rest) + EstimateTokens(rec) + 4
	if len(rest) > 0 && rest[0].Role == "user" {
		out = append(out, prefixed(rest[0], rec))
		rest = rest[1:]
	} else {
		out = append(out, userMessage(rec))
	}
	for _, m := range rest {
		out = append(out, m.Raw)
	}
	return out, tokens
}

// addSearch は抜粋を末尾側に添える。先頭側は変えないのでキャッシュが残る。
func addSearch(out []json.RawMessage, msgs []Message, f found, cfg Config, room int) ([]json.RawMessage, int, int) {
	query := ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			query = msgs[i].Text
			break
		}
	}
	hits := Search(msgs, f.cut, query, cfg.SearchHits, min(cfg.SearchTokens, room)-80)
	if len(hits) == 0 {
		return out, 0, 0
	}
	block := searchBlock(hits)
	cost := EstimateTokens(block) + 4
	if cost > room {
		return out, 0, 0
	}
	if msgs[len(msgs)-1].Role == "user" {
		last, err := ParseMessages(out[len(out)-1:])
		if err != nil {
			return out, 0, 0
		}
		out[len(out)-1] = prefixed(last[0], block)
	} else {
		out = append(out, userMessage(block))
	}
	return out, cost, len(hits)
}

// Prepare は送る内容を決め、必要なら裏で要約を始める。
// エラー時や要約が未完成の時は原文のまま送れる。
func (e *Engine) Prepare(ctx context.Context, r Request) (Result, error) {
	msgs, err := ParseMessages(r.Messages)
	if err != nil {
		return Result{}, err
	}
	if r.ContextTokens <= 0 {
		return Result{}, errors.New("rpac: ContextTokens がありません")
	}
	reserve := r.ReserveTokens
	if reserve <= 0 {
		reserve = r.ContextTokens * 15 / 100
	}
	cfg := e.o.Config.defaults(r.ContextTokens)
	tools := EstimateTokens(string(r.Tools))
	orig := total(msgs) + tools
	res := Result{Messages: r.Messages, OriginalTokens: orig, SentTokens: orig, Limit: r.ContextTokens - reserve}
	res.Overflow = orig > res.Limit

	e.mu.Lock()
	on := e.enabled[r.App]
	e.mu.Unlock()
	hashes, index := chain(r.App, msgs)
	if !on || len(hashes) == 0 {
		return res, nil
	}
	res.Conversation = hashes[0]
	key := [2]string{r.App, res.Conversation}
	pac := tools
	for _, m := range msgs {
		if m.pinned() {
			pac += m.Tokens()
		}
	}
	b := cfg.budgets(r.ContextTokens, reserve, pac)

	for round := 0; ; round++ {
		latest, applied, err := e.lookup(r.App, msgs, hashes, index)
		if err != nil {
			return res, err
		}
		use := latest
		res.CloudReason = ""
		if r.Cloud != nil && latest.ok && !latest.Applied {
			_, before := assemble(msgs, applied)
			_, after := assemble(msgs, latest)
			sum := EstimateTokens(record(latest.Snapshot))
			if reason := ShouldSwitch(*r.Cloud, before+tools, after+tools, sum, b.limit); reason != "" {
				res.CloudReason = reason
			} else {
				use = applied
			}
		}
		out, n := assemble(msgs, use)
		n += tools

		// 次の圧縮が要るかは、最新の要約を使ったと仮定して判断する。
		_, projected := assemble(msgs, latest)
		projected += tools
		e.mu.Lock()
		res.LastError = e.errs[key]
		e.mu.Unlock()
		var running *job
		cut := cutPoint(msgs, b)
		from := 0
		if latest.ok {
			from = latest.cut
		}
		if cut > from {
			move := total(msgs[from:cut])
			for _, m := range msgs[from:cut] {
				if m.pinned() {
					move -= m.Tokens()
				}
			}
			over := projected > b.limit
			if move > 0 && (over || float64(projected) >= cfg.Trigger*float64(b.limit) && float64(move) >= cfg.MinMove*float64(b.limit)) {
				running = e.start(r, key, msgs, hashes, index, latest, cut, b)
			}
		}
		e.mu.Lock()
		if running == nil {
			running = e.jobs[key]
		}
		e.mu.Unlock()

		if n > b.limit && r.Wait && running != nil && round < 3 {
			select {
			case <-running.done:
				e.mu.Lock()
				failed := e.errs[key] != ""
				e.mu.Unlock()
				if !failed {
					continue
				}
				round = 2 // 失敗したら作り直さず、今ある状態を返す
				continue
			case <-ctx.Done():
				return res, ctx.Err()
			}
		}

		res.Compressing = running != nil
		res.Compressed = use.ok
		res.Covered = 0
		if use.ok {
			res.Covered = use.Covered
			if !cfg.NoSearch {
				var cost int
				out, cost, res.SearchHits = addSearch(out, msgs, use, cfg, b.limit-n)
				n += cost
			}
			// 使った印と保持期限の更新。削除と競合しないよう、残っているときだけ書く。
			e.mu.Lock()
			if _, ok, err := e.o.Store.Get(r.App, use.Hash); err == nil && ok {
				s := use.Snapshot
				s.Applied, s.Updated = true, e.o.Now()
				err = e.o.Store.Put(s)
				if err != nil {
					res.LastError = err.Error()
				}
			}
			e.mu.Unlock()
			res.Messages = out
		}
		res.SentTokens = n
		res.Overflow = n > b.limit
		return res, nil
	}
}

// start は会話ごとに同時に1つだけ要約を始める。
func (e *Engine) start(r Request, key [2]string, msgs []Message, hashes []string, index []int, base found, cut int, b budgets) *job {
	covered := 0
	for covered < len(index) && index[covered] < cut {
		covered++
	}
	if covered == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if j := e.jobs[key]; j != nil {
		return j
	}
	if e.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(e.ctx, e.o.SummaryTimeout)
	j := &job{done: make(chan struct{}), cancel: cancel}
	e.jobs[key] = j
	delete(e.errs, key)

	layers := make([][]string, max(e.o.Config.defaults(r.ContextTokens).Layers, len(base.Layers)))
	copy(layers, base.clone().Layers)
	from := 0
	if base.ok {
		from = base.cut
	}
	part := msgs[from:cut]
	c := &compressor{s: e.o.Summarizer, b: b, layers: layers,
		req: SummaryRequest{App: r.App, Conversation: key[1], LocalOnly: r.Confidential}}
	snap := Snapshot{App: r.App, Conversation: key[1], Hash: hashes[covered-1], Covered: covered, Facts: base.clone().Facts}
	input := max(b.limit/2, 200)

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer cancel()
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("rpac: 要約中に異常終了: %v", p)
				}
			}()
			for _, ch := range chunks(part, input) {
				sum, cand, err := c.call(ctx, ch.text, 1, true)
				if err != nil {
					return err
				}
				snap.Facts = mergeFacts(snap.Facts, extractFacts(ch.sources, cand), b.facts)
				if err := c.push(ctx, 0, sum); err != nil {
					return err
				}
			}
			return ctx.Err()
		}()

		e.mu.Lock()
		defer e.mu.Unlock()
		if err == nil && !j.dead {
			snap.Layers, snap.Updated = c.layers, e.o.Now()
			err = e.o.Store.Put(snap)
		}
		if err != nil && !j.dead {
			e.errs[key] = err.Error()
		}
		delete(e.jobs, key)
		close(j.done)
	}()
	return j
}
