package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type msg = map[string]any

type oaPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail"`
	} `json:"image_url"`
	CacheControl json.RawMessage `json:"cache_control"`
}

type oaMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	ToolCalls    []oaToolCall    `json:"tool_calls"`
	ToolCallID   string          `json:"tool_call_id"`
	FunctionCall json.RawMessage `json:"function_call"`
	CacheControl json.RawMessage `json:"cache_control"`
	Name         string          `json:"name"`
	Reasoning    string          `json:"reasoning_content"`
	Refusal      string          `json:"refusal"`
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
}

type converter struct {
	warns  []string
	cached bool // アプリがキャッシュを指定している
}

func (c *converter) warn(w string) {
	if !slices.Contains(c.warns, w) {
		c.warns = append(c.warns, w)
	}
}

func (c *converter) cache(block msg, cc json.RawMessage) {
	if len(cc) > 0 && string(cc) != "null" {
		block["cache_control"] = cc
		c.cached = true
	}
}

// blocks は content を Anthropic の内容ブロックにする。
func (c *converter) blocks(role string, raw json.RawMessage) ([]msg, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil, nil
		}
		return []msg{{"type": "text", "text": s}}, nil
	}
	var parts []oaPart
	if json.Unmarshal(raw, &parts) != nil {
		return nil, errors.New("content は文字列か配列にしてください")
	}
	var out []msg
	for _, p := range parts {
		switch {
		case p.Type == "text":
			if p.Text == "" {
				if len(p.CacheControl) > 0 {
					return nil, errors.New("空のテキストに cache_control は付けられません")
				}
				continue
			}
			b := msg{"type": "text", "text": p.Text}
			c.cache(b, p.CacheControl)
			out = append(out, b)
		case p.Type == "image_url" && p.ImageURL != nil && (role == "user" || role == "tool"):
			src, err := imageSource(p.ImageURL.URL)
			if err != nil {
				return nil, err
			}
			if p.ImageURL.Detail != "" {
				c.warn("ignored=image_url.detail")
			}
			b := msg{"type": "image", "source": src}
			c.cache(b, p.CacheControl)
			out = append(out, b)
		default:
			return nil, fmt.Errorf("%s の content の種類 %q は Anthropic へ変換できません", role, p.Type)
		}
	}
	return out, nil
}

func imageSource(u string) (msg, error) {
	if rest, ok := strings.CutPrefix(u, "data:"); ok {
		mt, data, ok := strings.Cut(rest, ";base64,")
		if !ok || !slices.Contains([]string{"image/jpeg", "image/png", "image/gif", "image/webp"}, mt) {
			return nil, errors.New("画像は JPEG・PNG・GIF・WebP の base64 にしてください")
		}
		return msg{"type": "base64", "media_type": mt, "data": data}, nil
	}
	if strings.HasPrefix(u, "https://") {
		return msg{"type": "url", "url": u}, nil
	}
	return nil, errors.New("画像は data URL か https の URL にしてください")
}

// messages は system と会話に分け、同じ役割の連続をまとめる。
// 内容は常にブロックの配列にする(回ごとに形が変わるとキャッシュが外れる)。
func (c *converter) messages(in []oaMessage, m Model) (system []msg, out []msg, err error) {
	add := func(role string, blocks []msg) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1]["role"] == role {
			out[n-1]["content"] = append(out[n-1]["content"].([]msg), blocks...)
			return
		}
		out = append(out, msg{"role": role, "content": blocks})
	}
	for _, x := range in {
		if len(x.FunctionCall) > 0 && string(x.FunctionCall) != "null" {
			return nil, nil, errors.New("function_call は使えません。tool_calls にしてください")
		}
		if x.Name != "" && x.Role != "tool" {
			c.warn("ignored=messages.name")
		}
		if x.Reasoning != "" {
			c.warn("ignored=messages.reasoning_content")
		}
		if x.Refusal != "" {
			c.warn("ignored=messages.refusal")
		}
		role := x.Role
		if role == "developer" {
			role = "system"
		}
		if role != "system" && role != "user" && role != "assistant" && role != "tool" {
			return nil, nil, fmt.Errorf("役割 %q は Anthropic へ変換できません", x.Role)
		}
		blocks, err := c.blocks(role, x.Content)
		if err != nil {
			return nil, nil, err
		}
		if (role == "system" || role == "user") && len(blocks) > 0 {
			c.cache(blocks[len(blocks)-1], x.CacheControl)
		}
		switch role {
		case "system":
			if len(out) == 0 {
				system = append(system, blocks...)
			} else if m.MidSystem {
				add("system", blocks)
			} else {
				// 先頭へ移すとキャッシュが全部外れ、意味も変わる。
				return nil, nil, errors.New("このモデルは会話の途中の system に対応していません")
			}
		case "user":
			add("user", blocks)
		case "assistant":
			for _, t := range x.ToolCalls {
				if t.Type != "" && t.Type != "function" {
					return nil, nil, errors.New("function 以外の tool_calls は変換できません")
				}
				args := strings.TrimSpace(t.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				if !json.Valid([]byte(args)) || args[0] != '{' {
					return nil, nil, errors.New("tool_calls の arguments が JSON のオブジェクトではありません")
				}
				b := msg{"type": "tool_use", "id": t.ID, "name": t.Function.Name, "input": json.RawMessage(args)}
				c.cache(b, t.CacheControl)
				blocks = append(blocks, b)
			}
			if len(blocks) > 0 {
				c.cache(blocks[len(blocks)-1], x.CacheControl)
			}
			add("assistant", blocks)
		case "tool":
			if x.ToolCallID == "" {
				return nil, nil, errors.New("tool の結果に tool_call_id がありません")
			}
			b := msg{"type": "tool_result", "tool_use_id": x.ToolCallID}
			if len(blocks) > 0 {
				b["content"] = blocks
			}
			c.cache(b, x.CacheControl)
			add("user", []msg{b})
		}
	}
	if len(out) == 0 {
		return nil, nil, errors.New("user か assistant のメッセージが必要です")
	}
	return system, out, nil
}

func (c *converter) tools(raw json.RawMessage) ([]msg, error) {
	var in []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			Strict      bool            `json:"strict"`
		} `json:"function"`
		CacheControl json.RawMessage `json:"cache_control"`
	}
	if json.Unmarshal(raw, &in) != nil {
		return nil, errors.New("tools が不正です")
	}
	var out []msg
	for _, t := range in {
		if t.Type != "function" || t.Function.Name == "" {
			return nil, errors.New("tools は名前のある function だけ変換できます")
		}
		schema := t.Function.Parameters
		if len(schema) == 0 || string(schema) == "null" {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		b := msg{"name": t.Function.Name, "input_schema": schema}
		if t.Function.Description != "" {
			b["description"] = t.Function.Description
		}
		if t.Function.Strict {
			b["strict"] = true
		}
		c.cache(b, t.CacheControl)
		out = append(out, b)
	}
	return out, nil
}

func toolChoice(raw json.RawMessage, m Model) (msg, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch s {
		case "auto", "none":
			return msg{"type": s}, nil
		case "required":
			if m.NoForcedTool {
				return nil, errors.New("このモデルはツールの強制(required)に対応していません")
			}
			return msg{"type": "any"}, nil
		}
		return nil, errors.New("tool_choice が不正です")
	}
	var v struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Type != "function" || v.Function.Name == "" {
		return nil, errors.New("tool_choice が変換できません")
	}
	if m.NoForcedTool {
		return nil, errors.New("このモデルはツールの指名に対応していません")
	}
	return msg{"type": "tool", "name": v.Function.Name}, nil
}

// toAnthropic は OpenAI の本文を Messages API の本文にする。
func toAnthropic(f *object, m Model) ([]byte, int, []string, error) {
	fail := func(err error) ([]byte, int, []string, error) { return nil, 0, nil, err }
	c := &converter{}
	var in []oaMessage
	if err := json.Unmarshal(f.get("messages"), &in); err != nil {
		return fail(errors.New("messages が不正です"))
	}

	// 順序を固定する: model, tools, system, messages の順は回ごとに変わらない。
	out := &object{vals: map[string]json.RawMessage{}}
	out.set("model", marshal(m.Upstream))
	limit := f.int("max_completion_tokens")
	if limit == 0 {
		limit = f.int("max_tokens")
	}
	if limit == 0 {
		limit = m.MaxOutput
	}
	if limit > 1<<24 {
		return fail(errors.New("出力の上限が大きすぎます"))
	}
	out.set("max_tokens", marshal(limit))

	var tools []msg
	var err error
	if f.has("tools") {
		if tools, err = c.tools(f.get("tools")); err != nil {
			return fail(err)
		}
	}
	system, messages, err := c.messages(in, m)
	if err != nil {
		return fail(err)
	}

	var choice msg
	outputConfig := msg{}
	for _, k := range f.keys {
		if !f.has(k) {
			continue
		}
		v := f.get(k)
		s := string(v)
		switch k {
		case "model", "messages", "tools", "max_tokens", "max_completion_tokens", "stream_options", "parallel_tool_calls":
		case "stream":
			out.set(k, v)
		case "thinking", "cache_control":
			out.set(k, v)
			c.cached = c.cached || k == "cache_control"
		case "tool_choice":
			if choice, err = toolChoice(v, m); err != nil {
				return fail(err)
			}
		case "stop":
			var one string
			var list []string
			if json.Unmarshal(v, &one) == nil {
				list = []string{one}
			} else if json.Unmarshal(v, &list) != nil {
				return fail(errors.New("stop が不正です"))
			}
			n := len(list)
			list = slices.DeleteFunc(list, func(x string) bool { return strings.TrimSpace(x) == "" })
			if n != len(list) {
				c.warn("ignored=stop(空白だけ)")
			}
			if len(list) > 0 {
				out.set("stop_sequences", marshal(list))
			}
		case "n":
			if s != "1" {
				return fail(errors.New("n は 1 だけです"))
			}
		case "logprobs", "top_logprobs":
			if s != "false" && s != "0" {
				return fail(errors.New("logprobs は Anthropic では返せません"))
			}
		case "functions", "function_call", "audio", "web_search_options", "prediction":
			return fail(fmt.Errorf("%s は Anthropic へ変換できません", k))
		case "modalities":
			if s != `["text"]` {
				return fail(errors.New("テキスト以外の出力は使えません"))
			}
		case "response_format":
			var rf struct {
				Type       string `json:"type"`
				JSONSchema struct {
					Schema json.RawMessage `json:"schema"`
				} `json:"json_schema"`
			}
			json.Unmarshal(v, &rf)
			switch {
			case rf.Type == "text":
			case rf.Type == "json_schema" && len(rf.JSONSchema.Schema) > 0:
				outputConfig["format"] = msg{"type": "json_schema", "schema": rf.JSONSchema.Schema}
			default:
				return fail(errors.New("response_format は json_schema(schema 付き)だけ変換できます"))
			}
		case "reasoning_effort":
			var e string
			json.Unmarshal(v, &e)
			switch e {
			case "low", "medium", "high", "xhigh", "max":
				outputConfig["effort"] = e
			case "minimal":
				outputConfig["effort"] = "low"
				c.warn("changed=reasoning_effort:low")
			default:
				c.warn("ignored=reasoning_effort")
			}
		case "presence_penalty", "frequency_penalty":
			if s != "0" && s != "0.0" {
				c.warn("ignored=" + k)
			}
		default:
			// temperature / top_p / top_k はこの API 版で廃止。ほかも対応がない。
			if safeToken.MatchString(k) {
				c.warn("ignored=" + k)
			} else {
				c.warn("ignored=unknown")
			}
		}
	}

	if string(f.get("parallel_tool_calls")) == "false" && len(tools) > 0 {
		if choice == nil {
			choice = msg{"type": "auto"}
		}
		if choice["type"] != "none" {
			choice["disable_parallel_tool_use"] = true
		}
	}
	if len(tools) > 0 && !c.cached && m.CacheControl == CachePrefix && len(system) == 0 {
		tools[len(tools)-1]["cache_control"] = msg{"type": "ephemeral"}
	}
	if !c.cached {
		switch m.CacheControl {
		case CachePrefix:
			if len(system) > 0 {
				system[len(system)-1]["cache_control"] = msg{"type": "ephemeral"}
			}
		case CacheAuto:
			out.set("cache_control", json.RawMessage(`{"type":"ephemeral"}`))
		}
	}
	if len(tools) > 0 {
		out.set("tools", marshal(tools))
	}
	if choice != nil {
		out.set("tool_choice", marshal(choice))
	}
	if len(system) > 0 {
		out.set("system", marshal(system))
	}
	out.set("messages", marshal(messages))
	if len(outputConfig) > 0 {
		out.set("output_config", marshal(outputConfig))
	}
	return out.bytes(), limit, c.warns, nil
}

type anUsage struct {
	Input      *int `json:"input_tokens"`
	Output     *int `json:"output_tokens"`
	CacheRead  *int `json:"cache_read_input_tokens"`
	CacheWrite *int `json:"cache_creation_input_tokens"`
	Creation   *struct {
		H1 int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// merge は後から来た値で上書きする(流れの usage は累計)。
func (u *anUsage) merge(n anUsage) {
	for _, p := range []struct{ dst, src **int }{{&u.Input, &n.Input}, {&u.Output, &n.Output}, {&u.CacheRead, &n.CacheRead}, {&u.CacheWrite, &n.CacheWrite}} {
		if *p.src != nil {
			*p.dst = *p.src
		}
	}
	if n.Creation != nil {
		u.Creation = n.Creation
	}
}

func (u anUsage) usage() *Usage {
	v := func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	r := &Usage{Output: v(u.Output), CacheRead: v(u.CacheRead), CacheWrite: v(u.CacheWrite)}
	r.Input = v(u.Input) + r.CacheRead + r.CacheWrite
	if u.Creation != nil {
		r.CacheWrite1h = min(u.Creation.H1, r.CacheWrite)
	}
	return r
}

func openAIUsage(u *Usage) msg {
	return msg{"prompt_tokens": u.Input, "completion_tokens": u.Output, "total_tokens": u.Input + u.Output,
		"prompt_tokens_details": msg{"cached_tokens": u.CacheRead, "cache_write_tokens": u.CacheWrite}}
}

func finishReason(stop string) string {
	switch stop {
	case "max_tokens", "model_context_window_exceeded", "schema_enforcement_failed", "server_timeout", "pause_turn":
		return "length" // 途中で切れた扱い
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	}
	return "stop"
}

// fromAnthropic は非逐次の応答を OpenAI 形式にする。
func fromAnthropic(raw []byte, model string, now time.Time) ([]byte, *Usage, error) {
	var in struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string  `json:"stop_reason"`
		Usage      anUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || in.Type != "message" {
		return nil, nil, errors.New("unexpected response")
	}
	var text, thinking strings.Builder
	var calls []oaToolCall
	var unknown []string
	for _, b := range in.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "thinking":
			thinking.WriteString(b.Thinking)
		case "redacted_thinking":
		case "tool_use":
			t := oaToolCall{ID: b.ID, Type: "function"}
			t.Function.Name, t.Function.Arguments = b.Name, string(b.Input)
			calls = append(calls, t)
		default:
			unknown = append(unknown, b.Type)
		}
	}
	m := msg{"role": "assistant", "content": text.String()}
	if len(calls) > 0 {
		m["tool_calls"] = calls
		if text.Len() == 0 {
			m["content"] = nil
		}
	}
	if thinking.Len() > 0 {
		m["reasoning_content"] = thinking.String()
	}
	u := in.Usage.usage()
	out := msg{"id": in.ID, "object": "chat.completion", "created": now.Unix(), "model": model,
		"choices": []msg{{"index": 0, "message": m, "finish_reason": finishReason(in.StopReason)}},
		"usage":   openAIUsage(u), "anthropic_stop_reason": in.StopReason}
	if unknown != nil {
		out["orca_warnings"] = []string{"変換できない内容を省きました: " + strings.Join(unknown, ",")}
	}
	return marshal(out), u, nil
}

// streamConverter は Messages API の流れを OpenAI の chunk にする。
type streamConverter struct {
	model   string
	created int64
	id      string
	tools   map[int]*toolState // ブロック番号 → tool_calls の状態
	usage   anUsage
	stop    string
}

type toolState struct {
	index int
	args  bool
}

type converted struct {
	out                      []byte
	output, finished, failed bool
	usage                    *Usage
}

func newStreamConverter(model string, now time.Time) *streamConverter {
	return &streamConverter{model: model, created: now.Unix(), tools: map[int]*toolState{}}
}

func (s *streamConverter) chunk(c *converted, v msg) {
	v["id"], v["object"], v["created"], v["model"] = s.id, "chat.completion.chunk", s.created, s.model
	c.out = append(append(append(c.out, "data: "...), marshal(v)...), '\n', '\n')
}

func (s *streamConverter) delta(c *converted, d msg, finish any) {
	s.chunk(c, msg{"choices": []msg{{"index": 0, "delta": d, "finish_reason": finish}}})
}

func (s *streamConverter) event(data []byte, key string) (c converted) {
	var e struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string  `json:"id"`
			Usage anUsage `json:"usage"`
		} `json:"message"`
		Block struct {
			Type string `json:"type"`
			Text string `json:"text"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
			JSON     string `json:"partial_json"`
			Stop     string `json:"stop_reason"`
		} `json:"delta"`
		Usage anUsage `json:"usage"`
	}
	if json.Unmarshal(data, &e) != nil {
		return
	}
	text := func(k, v string) {
		if v != "" {
			s.delta(&c, msg{k: v}, nil)
			c.output = true
		}
	}
	args := func(t *toolState, v string) {
		s.delta(&c, msg{"tool_calls": []msg{{"index": t.index, "function": msg{"arguments": v}}}}, nil)
	}
	switch e.Type {
	case "message_start":
		s.id = e.Message.ID
		s.usage.merge(e.Message.Usage)
		s.delta(&c, msg{"role": "assistant", "content": ""}, nil)
	case "content_block_start":
		switch e.Block.Type {
		case "text":
			text("content", e.Block.Text)
		case "tool_use":
			t := &toolState{index: len(s.tools)}
			s.tools[e.Index] = t
			s.delta(&c, msg{"tool_calls": []msg{{"index": t.index, "id": e.Block.ID, "type": "function",
				"function": msg{"name": e.Block.Name, "arguments": ""}}}}, nil)
			c.output = true
		}
	case "content_block_delta":
		switch e.Delta.Type {
		case "text_delta":
			text("content", e.Delta.Text)
		case "thinking_delta":
			text("reasoning_content", e.Delta.Thinking)
		case "input_json_delta":
			if t := s.tools[e.Index]; t != nil && e.Delta.JSON != "" {
				t.args, c.output = true, true
				args(t, e.Delta.JSON)
			}
		}
	case "content_block_stop":
		if t := s.tools[e.Index]; t != nil && !t.args {
			t.args = true
			args(t, "{}")
		}
	case "message_delta":
		s.usage.merge(e.Usage)
		if e.Delta.Stop != "" {
			s.stop = e.Delta.Stop
		}
	case "message_stop":
		s.delta(&c, msg{}, finishReason(s.stop))
		c.usage, c.finished = s.usage.usage(), true
		s.chunk(&c, msg{"choices": []msg{}, "usage": openAIUsage(c.usage)})
		c.out = append(c.out, "data: [DONE]\n\n"...)
	case "error":
		typ, _ := describeError(data, key)
		status := 502
		switch typ {
		case "overloaded_error":
			status = 529
		case "rate_limit_error":
			status = 429
		}
		c.failed = true
		c.out = fmt.Appendf(nil, "data: %s\n\n", errorJSON(status, "upstream_error",
			strings.TrimSpace("クラウドの処理が途中で失敗しました "+typ), ""))
	}
	return
}
