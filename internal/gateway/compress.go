package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/rpac"
	"orcaport/internal/sched"
)

// RPAC は圧縮の本体を返す(要約の削除や期限切れの掃除に使う)。無効なら nil。
func (g *Gateway) RPAC() *rpac.Engine { return g.rpac }

// holdSummaries は、この chat を順番待ちに積むまで同じアプリの要約を積ませない。
// 要約が先に枠を取って、きっかけになった対話を待たせないようにする。
// 返した関数は積んだ後と戻る前に呼ぶ。何度呼んでもよい。
func (g *Gateway) holdSummaries(app string) func() {
	g.pendMu.Lock()
	defer g.pendMu.Unlock()
	g.pending[app]++
	return sync.OnceFunc(func() {
		g.pendMu.Lock()
		defer g.pendMu.Unlock()
		if g.pending[app]--; g.pending[app] <= 0 {
			delete(g.pending, app)
		}
		close(g.pended)
		g.pended = make(chan struct{})
	})
}

func (g *Gateway) waitChats(ctx context.Context, app string) error {
	for {
		g.pendMu.Lock()
		n, changed := g.pending[app], g.pended
		g.pendMu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// compress は有効なアプリの会話を圧縮し、送る messages を返す。changed が false なら元のまま送る。
// 収まらない場合は応答まで済ませて ok=false。要約の完成は待たない。
func (g *Gateway) compress(w http.ResponseWriter, s style, req *sched.Request, m core.ModelInfo, a *ask) (msgs []json.RawMessage, changed, ok bool) {
	pol := g.policy(req.App, req.BundleKey)
	if g.rpac == nil || !pol.RPAC || a.managed || m.CtxSize <= 0 || len(a.raw) == 0 {
		return nil, false, true
	}
	g.rpac.SetEnabled(req.App, true)
	r := rpac.Request{App: req.App, Messages: a.raw, Tools: a.tools, ContextTokens: m.CtxSize,
		ReserveTokens: min(req.MaxTokens, m.CtxSize/2), Confidential: !pol.AllowExternal}
	if m.Spec.Remote {
		c := rpac.CloudPolicy{Rates: rpac.Rates{CacheRead: 0.1, CacheWrite: 1.25, Output: 5}, CacheTTL: 5 * time.Minute}
		if g.opts.CloudCache != nil {
			c = g.opts.CloudCache(m.Spec.Name)
		}
		c.Idle = g.idle(a, req.App)
		if sm, ok := g.summaryModel(req.App, !pol.AllowExternal); ok {
			c.CloudSummary = sm.Spec.Remote
		}
		r.Cloud = &c
	}
	res, err := g.rpac.Prepare(context.Background(), r)
	if err != nil {
		return nil, false, true // 圧縮できなければ原文のまま送る
	}
	if res.Overflow {
		state := "長い文脈のモデルを指定するか、会話を短くしてください"
		if res.Compressing {
			state = "要約を作成中なので、少し待って送り直すか、長い文脈のモデルを指定してください"
		}
		writeError(w, s, http.StatusBadRequest, fmt.Sprintf("会話が長く、モデル %q の文脈に収まりません(約%dトークン、上限%d)。%s",
			m.Spec.Name, res.SentTokens, res.Limit, state))
		return nil, false, false
	}
	req.PromptTokens = res.SentTokens
	if !res.Compressed {
		return nil, false, true
	}
	w.Header().Set("X-Orca-Context", fmt.Sprintf("original=%d, sent=%d", res.OriginalTokens, res.SentTokens))
	return res.Messages, true, true
}

// idle は同じ会話の前回の依頼からの時間。不明なら0。
func (g *Gateway) idle(a *ask, app string) time.Duration {
	id, _ := a.conversation(app)
	g.seenMu.Lock()
	defer g.seenMu.Unlock()
	now := g.opts.Now()
	last, ok := g.seen[id]
	if len(g.seen) >= pinMax {
		clear(g.seen)
	}
	g.seen[id] = now
	if !ok {
		return 0
	}
	return now.Sub(last)
}

// summaryModel は要約に使うモデル。指定があればそれを、なければローカルを使う。
// localOnly ならクラウドは使わない。
func (g *Gateway) summaryModel(app string, localOnly bool) (core.ModelInfo, bool) {
	localOnly = localOnly || !g.policy(app, "").AllowExternal
	models := g.models()
	_, def := g.aliasConfig()
	for _, name := range []string{g.opts.SummaryModel, def} {
		if name == "" {
			continue
		}
		if m, _, ok := g.resolve(name); ok && (!m.Spec.Remote || name == g.opts.SummaryModel && !localOnly) {
			return m, true
		}
	}
	i := slices.IndexFunc(models, func(m core.ModelInfo) bool {
		return !m.Spec.Remote && !slices.Contains(g.capabilities(m.Spec.Name), "embedding")
	})
	if i < 0 {
		return core.ModelInfo{}, false
	}
	return models[i], true
}

// summarizer は要約を裏方の仕事として同じキューに流す。ここからは圧縮を呼ばない。
type summarizer struct{ g *Gateway }

// 上流の説明文は会話の本文を含みうるので、エラーは決まった文にする。
var errSummary = errors.New("要約に失敗しました")

func (s summarizer) Summarize(ctx context.Context, r rpac.SummaryRequest) (string, error) {
	g := s.g
	m, ok := g.summaryModel(r.App, r.LocalOnly)
	if !ok {
		return "", errors.New("要約に使えるローカルのモデルがありません")
	}
	up := map[string]any{"model": m.Spec.Name, "messages": r.Messages, "max_tokens": r.MaxTokens, "stream": false}
	if !m.Spec.Remote { // 思考だけで上限に達すると、要約が空になる
		up["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}
	body := encode(up)
	class := sched.Background
	// アプリの動きの推定に混ざらないよう、順番待ちでは別の名前にする。費用と許可は元のアプリで扱う。
	req := sched.Request{App: r.App + " (要約)", Model: m.Spec.Name, Class: &class, BundleKey: "rpac:" + r.Conversation,
		BundleLabel: "会話の要約", PromptTokens: estimateTokens(string(body)), MaxTokens: r.MaxTokens}
	if g.waitChats(ctx, r.App) != nil {
		return "", errSummary
	}
	var out []byte
	h, err := g.e.Submit(req, g.guard(r.App, "", m.Spec.Name, func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
		c, result, err := fetch(ctx, be, m.Spec.Name, chatPath, body)
		if err != nil {
			return failed(ctx, result, errSummary)
		}
		if !ctl.Sent() {
			return failed(ctx, result, core.ErrPreempted)
		}
		out = c.body
		return result, nil
	}))
	if err != nil {
		return "", errSummary
	}
	if _, err := h.Wait(ctx); err != nil {
		h.Cancel()
		return "", errSummary
	}
	var v struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(out, &v) != nil || len(v.Choices) == 0 {
		return "", errSummary
	}
	return v.Choices[0].Message.Content, nil
}

// replaceMember は本文の1項目だけを置き換える。他の項目は元の表記のまま。
func replaceMember(body []byte, key string, value []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return body
	}
	var members [][]byte
	for dec.More() {
		start := dec.InputOffset()
		k, err := dec.Token()
		if err != nil {
			return body
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return body
		}
		if k == key {
			members = append(members, append(append(encode(key), ':'), value...))
			continue
		}
		members = append(members, bytes.TrimLeft(body[start:dec.InputOffset()], ", \t\r\n"))
	}
	return append(append([]byte{'{'}, bytes.Join(members, []byte(","))...), '}')
}
