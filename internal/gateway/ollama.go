package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

func ollamaName(name string) string {
	if strings.Contains(name, ":") {
		return name
	}
	return name + ":latest"
}

func details() map[string]any {
	// 系列や量子化は分からないので空にする。
	return map[string]any{"parent_model": "", "format": "gguf", "family": "", "families": []string{}, "parameter_size": "", "quantization_level": ""}
}

func modelEntry(m core.ModelInfo) map[string]any {
	var modified time.Time
	if st, err := os.Stat(m.Path); err == nil {
		modified = st.ModTime()
	}
	// 中身のハッシュは大きなファイルでは重いので、識別用の値を返す。
	sum := sha256.Sum256([]byte(m.Spec.Name + "\x00" + m.Path))
	return map[string]any{
		"name": ollamaName(m.Spec.Name), "model": ollamaName(m.Spec.Name),
		"modified_at": modified.UTC().Format(time.RFC3339Nano), "size": m.SizeBytes,
		"digest": hex.EncodeToString(sum[:]), "details": details(),
	}
}

func (g *Gateway) tags(w http.ResponseWriter, _ *http.Request) {
	list := []map[string]any{}
	for _, m := range g.models() {
		list = append(list, modelEntry(m))
	}
	names, targets := g.aliases()
	for _, a := range names {
		e := modelEntry(targets[a])
		e["name"], e["model"], e["alias_of"] = ollamaName(a), ollamaName(a), ollamaName(targets[a].Spec.Name)
		d := details()
		d["parent_model"] = ollamaName(targets[a].Spec.Name)
		e["details"] = d
		list = append(list, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": list})
}

func (g *Gateway) ps(w http.ResponseWriter, _ *http.Request) {
	list := []map[string]any{}
	for _, m := range g.models() {
		if m.State != core.ModelReady {
			continue
		}
		e := modelEntry(m)
		delete(e, "modified_at")
		e["size_vram"] = int64(m.Spec.VRAMMB) << 20
		// 時間で降ろすことはないので、十分に先の時刻にする。
		e["expires_at"] = g.opts.Now().AddDate(100, 0, 0).UTC().Format(time.RFC3339Nano)
		list = append(list, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": list})
}

func (g *Gateway) show(w http.ResponseWriter, r *http.Request) {
	var f struct {
		Model string `json:"model"`
		Name  string `json:"name"`
	}
	if _, ok := g.readBody(w, r, &f); !ok {
		return
	}
	if f.Model == "" {
		f.Model = f.Name
	}
	m, _, ok := g.model(w, styleOllama, f.Model)
	if !ok {
		return
	}
	caps := []string{"completion"}
	if g.opts.Capabilities != nil {
		for _, c := range g.opts.Capabilities(m.Spec.Name) {
			if !slices.Contains(caps, c) {
				caps = append(caps, c)
			}
		}
	}
	info := map[string]any{"general.architecture": "orca"}
	if m.CtxSize > 0 {
		info["orca.context_length"] = m.CtxSize
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"modelfile": "", "parameters": "", "template": "",
		"details": details(), "model_info": info, "capabilities": caps,
	})
}

// warnings は変換できずに使わなかった項目を応答ヘッダーで知らせる。
type warnings []string

func (w *warnings) add(format string, names ...string) {
	for _, n := range names {
		// ヘッダーに使えない文字を避ける。
		*w = append(*w, format+": "+strings.ReplaceAll(url.QueryEscape(n), "+", "%20"))
	}
}

func (w warnings) set(h http.Header) {
	if len(w) > 0 {
		slices.Sort(w)
		h.Set("X-Orca-Warning", strings.Join(slices.Compact(w), "; "))
	}
}

// ollamaCall は /api/chat と /api/generate の共通部分。
type ollamaCall struct {
	model    string // アプリが送った名前
	generate bool
	stream   bool
	load     bool // 本文が空。モデルの読み込みだけを頼まれた
	path     string
	upstream map[string]any
	texts    []string // 入力の概算用
}

func (g *Gateway) runOllama(w http.ResponseWriter, r *http.Request, c ollamaCall, warn warnings, keepAlive json.RawMessage) {
	req, ok := g.meta(w, r, styleOllama, "")
	if !ok {
		return
	}
	req.Stream = c.stream && !c.load
	req.PromptTokens = estimateTokens(c.texts...)
	if n, ok := c.upstream["max_tokens"].(int); ok {
		req.MaxTokens = n
	}
	if n, ok := c.upstream["n_predict"].(int); ok {
		req.MaxTokens = n
	}
	var a *ask
	if !c.load && c.path == chatPath {
		a = newAsk(encode(c.upstream))
		var err error
		if a.managed, err = contextManaged(r); err != nil {
			writeError(w, styleOllama, http.StatusBadRequest, err.Error())
			return
		}
	}
	chosen, ok := g.choose(w, styleOllama, c.model, &req, a)
	if !ok {
		return
	}
	m := chosen.m
	if c.model == "" {
		c.model = m.Spec.Name
	}
	req.Model = m.Spec.Name
	if keepAlive != nil {
		warn.add("ignored", "keep_alive")
	}
	warn.set(w.Header())

	if c.load {
		reason := "load"
		if s := strings.Trim(string(keepAlive), `"`); s == "0" || s == "0s" || s == "0m" {
			// 解放の依頼。降ろすのは本体が決めるので、読み込みもしない。
			c.respond(w, "")
			return
		}
		out := &stream{w: w}
		// 仕事を積めば、本体が実行の前にモデルを読み込む。
		if g.serve(w, r, styleOllama, req, nil, out, func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
			if _, err := be.Load(ctx, req.Model); err != nil {
				return failed(ctx, sched.Result{}, err)
			}
			return sched.Result{State: sched.Done}, nil
		}) {
			c.respond(w, reason)
		}
		return
	}

	queued := g.holdSummaries(req.App)
	defer queued()
	if a != nil && !c.generate {
		msgs, changed, ok := g.compress(w, styleOllama, &req, m, a)
		if !ok {
			return
		}
		if changed {
			c.upstream["messages"] = msgs
		}
	}
	c.upstream["model"] = m.Spec.Name
	// 逐次表示なしでも上流は逐次で受ける。進み具合が分かり、使う項目は正確に組み立てられる。
	c.upstream["stream"] = true
	if c.path == chatPath {
		c.upstream["stream_options"] = map[string]any{"include_usage": true}
	}
	body := encode(c.upstream)
	out := &stream{w: w, ctype: "application/x-ndjson"}
	var beat []byte
	if c.stream {
		// 空行は行ごとにJSONを読むアプリを壊すので、中身が空の正しい行を送る。
		beat = append(encode(c.chunk("", "", nil)), '\n')
	}
	extra := jobExtra{reason: chosen.reason, queued: queued}
	var cm core.ModelInfo
	eligible, wantJSON := false, false
	if a != nil {
		wantJSON = a.wantJSON
		if !a.managed {
			extra.sample = body
		}
		cm, eligible = g.escalation(req, chosen.auto, m, body)
	}

	start := g.opts.Now()
	first := &ollamaResult{hold: eligible, wantJSON: wantJSON}
	if !g.serve(w, r, styleOllama, req, beat, out, g.ollamaExec(c, out, req.Model, body, start, first), extra) {
		return
	}
	if a != nil {
		g.outcome(req.App, req.Model, first.bad)
	}
	final := first.final
	if first.held {
		// 1文字も返していないので、クラウドでやり直せる。
		next := req
		next.Model = cm.Spec.Name
		b, _ := rewriteBody(body, cm.Spec.Name)
		out.escalated("X-Orca-Escalated", url.PathEscape(next.Model), nil)
		second := &ollamaResult{escalated: true}
		switch f := g.await(r, next, beat, out, g.ollamaExec(c, out, next.Model, b, start, second)); {
		case f == nil:
			final = second.final
		case f.gone:
			return
		case second.sent:
			g.report(w, styleOllama, out, f)
			return
		default:
			out.mu.Lock()
			if !out.committed {
				w.Header().Del("X-Orca-Escalated")
				w.Header().Set("X-Orca-Escalation-Failed", "1")
			}
			out.mu.Unlock()
			if c.stream {
				if len(first.calls) > 0 {
					out.write(append(encode(c.chunk("", "", first.calls)), '\n'))
				}
				out.write(append(encode(final), '\n'))
			}
		}
	}
	out.close()
	if !c.stream {
		writeJSON(w, http.StatusOK, final)
	}
}

// ollamaResult は1回分の結果。
type ollamaResult struct {
	hold      bool // 失敗と判定したら最後の行を送らずに持つ
	wantJSON  bool
	escalated bool
	bad       bool
	held      bool
	sent      bool
	final     map[string]any // 最後の行
	calls     []any          // 持っているツール呼び出し
}

func (g *Gateway) ollamaExec(c ollamaCall, out *stream, model string, body []byte, start time.Time, got *ollamaResult) core.Exec {
	return func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
		res, err := do(ctx, be, model, c.path, body)
		if err != nil {
			return failed(ctx, sched.Result{}, err)
		}
		defer res.Body.Close()

		snd := &sender{out: out, ctl: ctl}
		emit := func(text, thinking string, calls []any) error {
			if !c.stream {
				return nil
			}
			err := snd.send(append(encode(c.chunk(text, thinking, calls)), '\n'))
			got.sent = snd.sent
			return err
		}
		a, err := c.consume(res, ctl, emit)
		if err != nil {
			return failed(ctx, a.stats.result(), err)
		}
		calls, err := a.toolCalls()
		if err != nil {
			return failed(ctx, a.stats.result(), err)
		}
		if c.path == chatPath {
			_, got.bad = cloud.CheckOutput(cloud.Output{Content: a.text.String(), FinishReason: a.doneReason,
				ToolCalls: len(calls), WantJSON: got.wantJSON})
		}
		got.held = got.hold && got.bad && !snd.sent
		got.calls = calls
		if len(calls) > 0 && !got.held {
			if err := emit("", "", calls); err != nil {
				return failed(ctx, a.stats.result(), err)
			}
		}
		var last map[string]any
		if c.stream {
			last = c.chunk("", "", nil)
		} else {
			last = c.chunk(a.text.String(), a.thinking.String(), calls)
		}
		last["done"] = true
		last["done_reason"] = a.doneReason
		if got.escalated {
			last["orca_escalated"] = true
		}
		a.metrics(last, g.opts.Now().Sub(start))
		switch {
		case got.held:
		case c.stream:
			err = snd.send(append(encode(last), '\n'))
		case !ctl.Sent():
			err = core.ErrPreempted
		}
		if err != nil {
			return failed(ctx, a.stats.result(), err)
		}
		got.final = last
		return a.stats.result(), nil
	}
}

// chunk は1行分の応答を作る。
func (c ollamaCall) chunk(text, thinking string, calls []any) map[string]any {
	v := map[string]any{"model": c.model, "created_at": time.Now().UTC().Format(time.RFC3339Nano), "done": false}
	if c.generate {
		v["response"] = text
		if thinking != "" {
			v["thinking"] = thinking
		}
		return v
	}
	msg := map[string]any{"role": "assistant", "content": text}
	if thinking != "" {
		msg["thinking"] = thinking
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	v["message"] = msg
	return v
}

// respond は生成を伴わない応答を返す。
func (c ollamaCall) respond(w http.ResponseWriter, reason string) {
	v := c.chunk("", "", nil)
	v["done"] = true
	if reason != "" {
		v["done_reason"] = reason
	}
	writeJSON(w, http.StatusOK, v)
}
