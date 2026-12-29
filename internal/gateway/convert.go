package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"orcaport/internal/core"
)

type object = map[string]json.RawMessage

// present は項目が意味のある値を持つかを返す。
func present(v json.RawMessage) bool {
	switch string(v) {
	case "", "null", `""`, "[]", "{}", "false":
		return false
	}
	return true
}

// field は項目を型に読み込む。型が違えばエラー。
func field[T any](o object, name string) (T, error) {
	var v T
	if raw, ok := o[name]; ok {
		if err := json.Unmarshal(raw, &v); err != nil {
			return v, fmt.Errorf("%s の形式が不正です", name)
		}
	}
	return v, nil
}

func (g *Gateway) ollamaChat(w http.ResponseWriter, r *http.Request) {
	var f object
	if _, ok := g.readBody(w, r, &f); !ok {
		return
	}
	var warn warnings
	c, err := chatCall(f, &warn)
	if err != nil {
		writeError(w, styleOllama, http.StatusBadRequest, err.Error())
		return
	}
	g.runOllama(w, r, c, warn, f["keep_alive"])
}

func (g *Gateway) ollamaGenerate(w http.ResponseWriter, r *http.Request) {
	var f object
	if _, ok := g.readBody(w, r, &f); !ok {
		return
	}
	var warn warnings
	c, err := generateCall(f, &warn)
	if err != nil {
		writeError(w, styleOllama, http.StatusBadRequest, err.Error())
		return
	}
	g.runOllama(w, r, c, warn, f["keep_alive"])
}

func unknownFields(f object, warn *warnings, known ...string) {
	for k, v := range f {
		if !slices.Contains(known, k) && present(v) {
			warn.add("ignored", k)
		}
	}
}

func baseCall(f object, warn *warnings) (ollamaCall, error) {
	c := ollamaCall{path: chatPath, upstream: map[string]any{}, stream: true}
	var err error
	if c.model, err = field[string](f, "model"); err != nil {
		return c, err
	}
	s, err := field[*bool](f, "stream")
	if err != nil {
		return c, err
	}
	if s != nil {
		c.stream = *s
	}
	return c, nil
}

func chatCall(f object, warn *warnings) (ollamaCall, error) {
	c, err := baseCall(f, warn)
	if err != nil {
		return c, err
	}
	unknownFields(f, warn, "model", "messages", "tools", "think", "format", "options", "stream", "keep_alive")
	msgs, err := field[[]object](f, "messages")
	if err != nil {
		return c, err
	}
	if len(msgs) == 0 {
		c.load = true
		return c, nil
	}
	out := make([]map[string]any, 0, len(msgs))
	type pending struct{ id, name string }
	var calls []pending // 結果を待っている呼び出し
	n := 0
	for _, m := range msgs {
		unknownFields(m, warn, "role", "content", "thinking", "images", "tool_calls", "tool_name")
		role, err := field[string](m, "role")
		if err != nil {
			return c, err
		}
		content, err := field[string](m, "content")
		if err != nil {
			return c, err
		}
		c.texts = append(c.texts, content)
		images, err := field[[]string](m, "images")
		if err != nil {
			return c, err
		}
		v := map[string]any{"role": role}
		if v["content"], err = contentWithImages(content, images); err != nil {
			return c, err
		}
		if t, err := field[string](m, "thinking"); err != nil {
			return c, err
		} else if t != "" {
			v["reasoning_content"] = t
			c.texts = append(c.texts, t)
		}
		tcs, err := field[[]struct {
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		}](m, "tool_calls")
		if err != nil {
			return c, err
		}
		if len(tcs) > 0 {
			var list []any
			for _, tc := range tcs {
				n++
				id := "call_" + strconv.Itoa(n)
				args := string(tc.Function.Arguments)
				if args == "" || args == "null" {
					args = "{}"
				}
				list = append(list, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": tc.Function.Name, "arguments": args}})
				calls = append(calls, pending{id, tc.Function.Name})
			}
			v["tool_calls"] = list
		}
		if role == "tool" {
			name, err := field[string](m, "tool_name")
			if err != nil {
				return c, err
			}
			// Ollama は呼び出しIDを持たないので、名前(なければ順番)で対応を取る。
			i := slices.IndexFunc(calls, func(p pending) bool { return name == "" || p.name == name })
			if i >= 0 {
				v["tool_call_id"], name = calls[i].id, calls[i].name
				calls = slices.Delete(calls, i, i+1)
			}
			if name != "" {
				v["name"] = name
			}
		}
		out = append(out, v)
	}
	c.upstream["messages"] = out
	if present(f["tools"]) {
		c.upstream["tools"] = f["tools"]
		c.texts = append(c.texts, string(f["tools"]))
	}
	if err := think(f["think"], c.upstream, warn); err != nil {
		return c, err
	}
	format, err := responseFormat(f["format"])
	if err != nil {
		return c, err
	}
	if format != nil {
		c.upstream["response_format"] = format
	}
	return c, options(f, c.upstream, "max_tokens", warn)
}

func generateCall(f object, warn *warnings) (ollamaCall, error) {
	c, err := baseCall(f, warn)
	if err != nil {
		return c, err
	}
	c.generate = true
	unknownFields(f, warn, "model", "prompt", "suffix", "system", "template", "raw", "context", "images", "format", "think", "options", "stream", "keep_alive")
	var prompt, suffix, system string
	var raw bool
	var images []string
	if prompt, err = field[string](f, "prompt"); err != nil {
		return c, err
	}
	if suffix, err = field[string](f, "suffix"); err != nil {
		return c, err
	}
	if system, err = field[string](f, "system"); err != nil {
		return c, err
	}
	if raw, err = field[bool](f, "raw"); err != nil {
		return c, err
	}
	if images, err = field[[]string](f, "images"); err != nil {
		return c, err
	}
	if present(f["template"]) {
		return c, errors.New("template の差し替えには対応していません")
	}
	if present(f["context"]) {
		warn.add("ignored", "context")
	}
	if prompt == "" && suffix == "" && len(images) == 0 {
		c.load = true
		return c, nil
	}
	c.texts = []string{system, prompt, suffix}
	format, err := responseFormat(f["format"])
	if err != nil {
		return c, err
	}

	if raw || suffix != "" {
		// テンプレートを通さない口。画像や思考の指定は使えない。
		if len(images) > 0 {
			return c, errors.New("raw や suffix と images は同時に使えません")
		}
		if present(f["think"]) {
			warn.add("ignored", "think")
		}
		if system != "" {
			warn.add("ignored", "system")
		}
		if suffix != "" {
			c.path = "/infill"
			c.upstream["input_prefix"], c.upstream["input_suffix"] = prompt, suffix
		} else {
			c.path = "/completion"
			c.upstream["prompt"] = prompt
		}
		if format != nil {
			schema := any(map[string]any{})
			if s, ok := format["json_schema"].(map[string]any); ok {
				schema = s["schema"]
			}
			c.upstream["json_schema"] = schema
		}
		return c, options(f, c.upstream, "n_predict", warn)
	}

	var msgs []map[string]any
	if system != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": system})
	}
	content, err := contentWithImages(prompt, images)
	if err != nil {
		return c, err
	}
	c.upstream["messages"] = append(msgs, map[string]any{"role": "user", "content": content})
	if format != nil {
		c.upstream["response_format"] = format
	}
	if err := think(f["think"], c.upstream, warn); err != nil {
		return c, err
	}
	return c, options(f, c.upstream, "max_tokens", warn)
}

func contentWithImages(text string, images []string) (any, error) {
	if len(images) == 0 {
		return text, nil
	}
	var parts []any
	if text != "" {
		parts = append(parts, map[string]any{"type": "text", "text": text})
	}
	for _, img := range images {
		data, err := base64.StdEncoding.DecodeString(img)
		if err != nil {
			return nil, errors.New("images は base64 で指定してください")
		}
		url := "data:" + http.DetectContentType(data) + ";base64," + img
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
	}
	return parts, nil
}

func think(v json.RawMessage, up map[string]any, warn *warnings) error {
	if len(v) == 0 || string(v) == "null" {
		return nil
	}
	var on bool
	if json.Unmarshal(v, &on) == nil {
		up["chat_template_kwargs"] = map[string]any{"enable_thinking": on}
		return nil
	}
	var level string
	if json.Unmarshal(v, &level) != nil || !slices.Contains([]string{"low", "medium", "high", "max"}, level) {
		return errors.New("think は true / false / low / medium / high / max で指定してください")
	}
	up["chat_template_kwargs"] = map[string]any{"enable_thinking": true, "reasoning_effort": level}
	warn.add("depends on model template", "think="+level)
	return nil
}

func responseFormat(v json.RawMessage) (map[string]any, error) {
	if !present(v) && string(v) != "{}" {
		return nil, nil
	}
	if string(v) == `"json"` {
		return map[string]any{"type": "json_object"}, nil
	}
	var schema object
	if json.Unmarshal(v, &schema) != nil {
		return nil, errors.New(`format は "json" かJSONスキーマで指定してください`)
	}
	return map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "format", "strict": true, "schema": v}}, nil
}

// options は Ollama の options を llama-server の項目にする。
func options(f object, up map[string]any, maxKey string, warn *warnings) error {
	opts, err := field[object](f, "options")
	if err != nil {
		return err
	}
	for k, v := range opts {
		switch k {
		case "num_predict":
			var n int
			if json.Unmarshal(v, &n) != nil {
				return errors.New("options.num_predict は整数で指定してください")
			}
			if n >= 0 { // 負は「上限なし」
				up[maxKey] = n
			}
		case "temperature", "top_p", "top_k", "min_p", "typical_p", "seed", "stop", "repeat_penalty",
			"repeat_last_n", "presence_penalty", "frequency_penalty", "mirostat", "mirostat_tau", "mirostat_eta":
			up[k] = v
		case "num_keep":
			up["n_keep"] = v
		default: // num_ctx や num_gpu はモデルの設定で決まる
			warn.add("ignored", "options."+k)
		}
	}
	return nil
}

type toolCall struct {
	name string
	args strings.Builder
}

// assembled は上流の流れから組み立てた結果。
type assembled struct {
	text, thinking strings.Builder
	calls          []*toolCall
	stats          stats
	doneReason     string
}

// consume は上流の流れを読み、本文と思考を届いた順に emit へ渡す。
// ツール呼び出しは引数が分割して届くので、最後にまとめる。
func (c ollamaCall) consume(res *http.Response, ctl core.Control, emit func(string, string, []any) error) (*assembled, error) {
	a := &assembled{doneReason: "stop"}
	tokens, finished := 0, false
	err := events(res.Body, func(_, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			finished = true
			return nil
		}
		if err := streamError(data); err != nil {
			return err
		}
		var v struct {
			stats
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					ToolCalls []struct {
						Index    int `json:"index"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			// /completion と /infill の形
			Content   string `json:"content"`
			Stop      bool   `json:"stop"`
			StopType  string `json:"stop_type"`
			StopLimit bool   `json:"stopped_limit"`
		}
		if err := json.Unmarshal(data, &v); err != nil {
			return errors.New("モデルの応答を読めません")
		}
		a.stats.merge(v.stats)
		var text, thinking string
		if c.path == chatPath {
			if len(v.Choices) > 0 {
				ch := v.Choices[0]
				text, thinking = ch.Delta.Content, ch.Delta.Reasoning
				for _, tc := range ch.Delta.ToolCalls {
					if tc.Index < 0 || tc.Index > len(a.calls) {
						return errors.New("モデルの応答のツール呼び出しが不正です")
					}
					if tc.Index == len(a.calls) {
						a.calls = append(a.calls, &toolCall{})
					}
					a.calls[tc.Index].name += tc.Function.Name
					a.calls[tc.Index].args.WriteString(tc.Function.Arguments)
					tokens++
				}
				if ch.FinishReason != "" {
					finished = true
					if ch.FinishReason == "length" {
						a.doneReason = "length"
					}
				}
			}
		} else {
			text = v.Content
			if v.Stop {
				finished = true
				if v.StopType == "limit" || v.StopLimit {
					a.doneReason = "length"
				}
			}
		}
		if text != "" || thinking != "" {
			tokens++
			a.text.WriteString(text)
			a.thinking.WriteString(thinking)
			if err := emit(text, thinking, nil); err != nil {
				return err
			}
		}
		ctl.Progress(max(tokens, a.stats.outputTokens()))
		return nil
	})
	if err == nil && !finished {
		err = errTruncated
	}
	return a, err
}

func (a *assembled) toolCalls() ([]any, error) {
	var out []any
	for _, c := range a.calls {
		s := strings.TrimSpace(c.args.String())
		if s == "" {
			s = "{}"
		}
		var args object
		if json.Unmarshal([]byte(s), &args) != nil {
			// Ollama の引数はオブジェクト。壊れた引数を補って返すことはしない。
			return nil, errors.New("モデルが出したツール呼び出しの引数が壊れています")
		}
		out = append(out, map[string]any{"function": map[string]any{"name": c.name, "arguments": json.RawMessage(s)}})
	}
	return out, nil
}

// metrics は最後の行の計測値を入れる。分からない値は入れない。
func (a *assembled) metrics(v map[string]any, total time.Duration) {
	v["total_duration"] = total.Nanoseconds()
	s := a.stats
	if s.Usage != nil || s.Timings != nil {
		v["prompt_eval_count"] = s.promptTokens()
		v["eval_count"] = s.outputTokens()
	}
	if t := s.Timings; t != nil {
		v["prompt_eval_cached_count"] = t.CacheN
		v["prompt_eval_duration"] = ms(t.PromptMS).Nanoseconds()
		v["eval_duration"] = ms(t.PredictedMS).Nanoseconds()
	}
}
