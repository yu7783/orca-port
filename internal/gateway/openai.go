package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// chatFields は本文のうち読む項目。本文そのものは書き換えずに上流へ渡す。
type chatFields struct {
	Model    string `json:"model"`
	Stream   *bool  `json:"stream"`
	Messages []struct {
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	MaxTokens           int `json:"max_tokens"`
	MaxCompletionTokens int `json:"max_completion_tokens"`
}

func (f chatFields) apply(req *sched.Request) {
	texts := make([]string, len(f.Messages))
	for i, m := range f.Messages {
		texts[i] = contentText(m.Content)
	}
	req.PromptTokens = estimateTokens(texts...)
	req.MaxTokens = max(f.MaxTokens, f.MaxCompletionTokens, 0)
	req.Stream = f.Stream != nil && *f.Stream
}

const chatPath = "/v1/chat/completions"

func (g *Gateway) chatCompletions(w http.ResponseWriter, r *http.Request) {
	var f chatFields
	body, ok := g.readBody(w, r, &f)
	if !ok {
		return
	}
	req, ok := g.meta(w, r, styleOpenAI, "")
	if !ok {
		return
	}
	f.apply(&req)
	a := newAsk(body)
	var err error
	if a.managed, err = contextManaged(r); err != nil {
		writeError(w, styleOpenAI, http.StatusBadRequest, err.Error())
		return
	}
	c, ok := g.choose(w, styleOpenAI, f.Model, &req, a)
	if !ok {
		return
	}
	req.Model = c.m.Spec.Name
	body = upstreamBody(w, body, c.m, c.aliased)
	queued := g.holdSummaries(req.App)
	defer queued()
	msgs, changed, ok := g.compress(w, styleOpenAI, &req, c.m, a)
	if !ok {
		return
	}
	if changed {
		body = replaceMember(body, "messages", encode(msgs))
	}
	extra := jobExtra{reason: c.reason, queued: queued}
	if !a.managed {
		extra.sample = body
	}
	out := &stream{w: w, ctype: "text/event-stream; charset=utf-8"}
	cm, eligible := g.escalation(req, c.auto, c.m, body)

	// retry はクラウドでやり直す依頼と本文。
	retry := func() (sched.Request, []byte) {
		next := req
		next.Model = cm.Spec.Name
		b, _ := rewriteBody(body, cm.Spec.Name)
		return next, b
	}

	if !req.Stream {
		// 上流も逐次表示なしにする。逐次で受けて組み立て直すと tool_calls や logprobs などを
		// 正確に戻せないため、途中の進み具合はあきらめる。
		exec := func(model string, body []byte, res *captured) core.Exec {
			return func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
				c, result, err := fetch(ctx, be, model, chatPath, body)
				if err != nil {
					return failed(ctx, result, err)
				}
				if !ctl.Sent() {
					return failed(ctx, result, core.ErrPreempted)
				}
				*res = c
				return result, nil
			}
		}
		var res captured
		if !g.serve(w, r, styleOpenAI, req, nil, out, exec(req.Model, body, &res), extra) {
			return
		}
		bad := badResponse(res.body, a.wantJSON)
		g.outcome(req.App, req.Model, bad)
		if bad && eligible {
			next, b := retry()
			var up captured
			switch f := g.await(r, next, nil, out, exec(next.Model, b, &up)); {
			case f == nil:
				w.Header().Set("X-Orca-Escalated", url.PathEscape(next.Model))
				res = up
			case f.gone:
				return
			default:
				w.Header().Set("X-Orca-Escalation-Failed", "1")
			}
		}
		res.write(w)
		return
	}

	beat := []byte(": keep-alive\n\n")
	first := &streamed{hold: eligible, wantJSON: a.wantJSON}
	if !g.serve(w, r, styleOpenAI, req, beat, out, g.streamExec(w, out, req.Model, body, first), extra) {
		return
	}
	g.outcome(req.App, req.Model, first.bad)
	if first.held != nil {
		// 1文字も返していないので、クラウドでやり直せる。
		next, b := retry()
		out.escalated("X-Orca-Escalated", url.PathEscape(next.Model), []byte(": x-orca-escalated\n\n"))
		second := &streamed{}
		if f := g.await(r, next, beat, out, g.streamExec(w, out, next.Model, b, second)); f != nil {
			if f.gone {
				return
			}
			if second.sent {
				g.report(w, styleOpenAI, out, f)
				return
			}
			out.mu.Lock()
			if !out.committed {
				w.Header().Del("X-Orca-Escalated")
				w.Header().Set("X-Orca-Escalation-Failed", "1")
			}
			out.mu.Unlock()
			out.write(first.held)
		}
	}
	out.close()
}

// streamed は逐次表示の1回分の結果。
type streamed struct {
	hold     bool // 中身が届くまで送らずに持つ(上位でやり直せるようにする)
	wantJSON bool
	held     []byte // 失敗と判定して送らなかった応答
	bad      bool
	sent     bool
}

func (g *Gateway) streamExec(w http.ResponseWriter, out *stream, model string, body []byte, got *streamed) core.Exec {
	return func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
		res, err := do(ctx, be, model, chatPath, body)
		if err != nil {
			return failed(ctx, sched.Result{}, err)
		}
		defer res.Body.Close()
		out.mu.Lock()
		if !out.committed && !out.closed {
			copyHeader(w.Header(), res.Header)
			if v := res.Header.Get("Content-Type"); v != "" {
				out.ctype = v
			}
		}
		out.mu.Unlock()

		snd := &sender{out: out, ctl: ctl}
		var st stats
		tokens, finished := 0, false
		var held []byte
		var text strings.Builder
		reason, calls, visible := "", 0, !got.hold
		got.held = nil
		send := func(raw []byte) error {
			if !visible {
				held = append(held, raw...)
				return nil
			}
			if held != nil {
				raw, held = append(held, raw...), nil
			}
			err := snd.send(raw)
			got.sent = snd.sent
			return err
		}
		err = events(res.Body, func(raw, data []byte) error {
			if len(data) == 0 {
				// 上流のコメントだけの塊で割り込みの機会を失わないようにする。
				if !snd.sent {
					return nil
				}
				return send(raw)
			}
			if bytes.Equal(data, []byte("[DONE]")) {
				finished = true
				return send(raw)
			}
			if err := streamError(data); err != nil {
				return err
			}
			var c struct {
				stats
				Choices []struct {
					FinishReason string                     `json:"finish_reason"`
					Delta        map[string]json.RawMessage `json:"delta"`
				} `json:"choices"`
			}
			if json.Unmarshal(data, &c) == nil {
				st.merge(c.stats)
				if len(c.Choices) > 0 {
					tokens++
					ch := c.Choices[0]
					if ch.FinishReason != "" {
						finished, reason = true, ch.FinishReason
					}
					for k, v := range ch.Delta {
						if k == "role" || !present(v) {
							continue
						}
						visible = true
						switch k {
						case "content":
							var s string
							json.Unmarshal(v, &s)
							text.WriteString(s)
						case "tool_calls":
							calls++
						}
					}
				}
			}
			if err := send(raw); err != nil {
				return err
			}
			ctl.Progress(max(tokens, st.outputTokens()))
			return nil
		})
		if err == nil && !finished {
			err = errTruncated
		}
		if err != nil {
			return failed(ctx, st.result(), err)
		}
		_, got.bad = cloud.CheckOutput(cloud.Output{Content: text.String(), FinishReason: reason, ToolCalls: calls, WantJSON: got.wantJSON})
		if held != nil {
			if got.bad {
				got.held = held
			} else {
				visible = true
				if err := send(nil); err != nil {
					return failed(ctx, st.result(), err)
				}
			}
		}
		return st.result(), nil
	}
}

func (g *Gateway) openaiModels(w http.ResponseWriter, _ *http.Request) {
	data := []map[string]any{}
	entry := func(id string) map[string]any {
		return map[string]any{"id": id, "object": "model", "created": 0, "owned_by": "orcaport"}
	}
	for _, m := range g.models() {
		data = append(data, entry(m.Spec.Name))
	}
	names, targets := g.aliases()
	for _, a := range names {
		e := entry(a)
		e["alias_of"] = targets[a].Spec.Name
		data = append(data, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}
