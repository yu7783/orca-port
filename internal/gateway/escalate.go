package gateway

import (
	"bytes"
	"context"
	"encoding/json"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// escalation はローカルの結果が失敗だったときにやり直すクラウドのモデルを返す。
// 外部送信の許可に加え、アプリがモデルの自動選択を任せている場合だけやり直す。
// モデル名を指定した依頼は、勝手に別のモデルへ変えない。
func (g *Gateway) escalation(req sched.Request, auto bool, local core.ModelInfo, body []byte) (core.ModelInfo, bool) {
	var none core.ModelInfo
	pol := g.policy(req.App, req.BundleKey)
	if local.Spec.Remote || !pol.AllowExternal || !auto && !pol.AutoRoute {
		return none, false
	}
	a := newAsk(body)
	if len(a.raw) == 0 {
		return none, false
	}
	output := outputGuess(req.MaxTokens)
	g.routes.mu.Lock()
	cands := g.candidates(req.App, a, req.PromptTokens, output)
	g.routes.mu.Unlock()
	d := cloud.Route(cloud.RouteRequest{Model: "auto", AllowExternal: true, PromptTokens: req.PromptTokens, OutputTokens: output,
		NeedImages: a.images, NeedTools: a.tools != nil, Policy: pol.Prefer, BudgetLeft: pol.BudgetLeft},
		onlyCloud(cands))
	if !d.OK {
		return none, false
	}
	return find(g.models(), d.Model)
}

func onlyCloud(list []cloud.Candidate) (out []cloud.Candidate) {
	for _, c := range list {
		if c.Cloud {
			out = append(out, c)
		}
	}
	return out
}

// badResponse は chat.completion の形の応答が失敗とみなせるか。読めない応答は判定しない。
func badResponse(body []byte, wantJSON bool) bool {
	var v struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content json.RawMessage   `json:"content"`
				Calls   []json.RawMessage `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &v) != nil || len(v.Choices) == 0 {
		return false
	}
	c := v.Choices[0]
	_, bad := cloud.CheckOutput(cloud.Output{Content: contentText(c.Message.Content), FinishReason: c.FinishReason,
		ToolCalls: len(c.Message.Calls), WantJSON: wantJSON})
	return bad
}

// markEscalated は保存する結果に、上位でやり直した印を付ける。
func markEscalated(body []byte) []byte {
	t := bytes.TrimSpace(body)
	if len(t) < 2 || t[0] != '{' || !json.Valid(t) {
		return body
	}
	sep := ","
	if len(bytes.TrimSpace(t[1:len(t)-1])) == 0 {
		sep = ""
	}
	return append(append(bytes.Clone(t[:len(t)-1]), sep+`"orca_escalated":true`...), '}')
}

// valueContext は実行の ctx の取り消しを保ったまま、呼び出し元の ctx の値も引けるようにする。
type valueContext struct {
	context.Context
	values context.Context
}

func (c valueContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.values.Value(key)
}
