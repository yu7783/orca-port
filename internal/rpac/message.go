// Package rpac は長い会話を層状に要約し、短い文脈で続けられるようにする。
//
// 送る内容は PAC(systemとツール定義。変えない) → RAC(古い会話の要約と重要語句) →
// NC(直近の原文) の順。原文は呼び出し側が持つ入力そのもので、書き換えない。
package rpac

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Message は OpenAI 形式のメッセージ1件。Raw は受け取ったままの JSON。
type Message struct {
	Raw        json.RawMessage
	Role       string
	Text       string // 本文の文字部分(画像は含まない)
	Images     int
	ToolCallID string
	CallIDs    []string // assistant が出した tool_calls の id
	calls      string   // tool_calls / function_call の JSON(正規化済み)
	args       []string // ツール呼び出しの引数の原文
	name       string
	other      string // 文字でも画像でもない内容と画像本体(同一判定と見積もりに使う)
	extra      int    // 文字以外の内容の文字数見積もり
}

// ParseMessages は messages 配列の各要素を読む。
func ParseMessages(raw []json.RawMessage) ([]Message, error) {
	out := make([]Message, len(raw))
	for i, r := range raw {
		var w struct {
			Role         string          `json:"role"`
			Content      json.RawMessage `json:"content"`
			Name         string          `json:"name"`
			ToolCallID   string          `json:"tool_call_id"`
			ToolCalls    json.RawMessage `json:"tool_calls"`
			FunctionCall json.RawMessage `json:"function_call"`
		}
		if err := json.Unmarshal(r, &w); err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		if w.Role == "" {
			return nil, fmt.Errorf("messages[%d]: role がありません", i)
		}
		m := Message{Raw: r, Role: w.Role, name: w.Name, ToolCallID: w.ToolCallID}
		var s string
		var parts []json.RawMessage
		switch {
		case len(w.Content) == 0 || string(w.Content) == "null":
		case json.Unmarshal(w.Content, &s) == nil:
			m.Text = s
		case json.Unmarshal(w.Content, &parts) == nil:
			var texts []string
			for _, p := range parts {
				var part struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if err := json.Unmarshal(p, &part); err != nil {
					return nil, fmt.Errorf("messages[%d]: content の形式が不正です", i)
				}
				switch part.Type {
				case "text":
					texts = append(texts, part.Text)
				case "image_url", "image", "input_image":
					m.Images++
					m.other += canonical(p)
				default:
					c := canonical(p)
					m.other += c
					m.extra += len(c)
				}
			}
			m.Text = strings.Join(texts, "\n")
		default:
			return nil, fmt.Errorf("messages[%d]: content の形式が不正です", i)
		}
		if len(w.ToolCalls) > 0 && string(w.ToolCalls) != "null" {
			var calls []struct {
				ID       string `json:"id"`
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			}
			if err := json.Unmarshal(w.ToolCalls, &calls); err != nil {
				return nil, fmt.Errorf("messages[%d]: tool_calls の形式が不正です", i)
			}
			for _, c := range calls {
				m.CallIDs = append(m.CallIDs, c.ID)
				m.args = append(m.args, c.Function.Arguments)
			}
			m.calls = canonical(w.ToolCalls)
		}
		if len(w.FunctionCall) > 0 && string(w.FunctionCall) != "null" {
			m.calls += canonical(w.FunctionCall)
		}
		out[i] = m
	}
	return out, nil
}

// canonical はキー順と空白の違いを消した JSON を返す。
func canonical(raw json.RawMessage) string {
	var v any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

func (m Message) pinned() bool   { return m.Role == "system" || m.Role == "developer" }
func (m Message) isResult() bool { return m.Role == "tool" || m.Role == "function" }

// ImageTokens は画像1枚の見積もりトークン数。
const ImageTokens = 1200

// EstimateTokens は文字列のトークン数を多めに見積もる(実際の分割器は使わない)。
func EstimateTokens(s string) int {
	ascii := 0
	other := 0
	for _, r := range s {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
	}
	return other + (ascii+2)/3
}

// Tokens はメッセージ1件の見積もりトークン数。
func (m Message) Tokens() int {
	return 4 + EstimateTokens(m.Text) + EstimateTokens(m.calls) + EstimateTokens(m.name) + m.Images*ImageTokens + (m.extra+2)/3
}

func total(msgs []Message) (n int) {
	for _, m := range msgs {
		n += m.Tokens()
	}
	return n
}

// prefixed は本文の先頭に text を足したメッセージを返す。元は変えない。
func prefixed(m Message, text string) json.RawMessage {
	var o map[string]json.RawMessage
	if json.Unmarshal(m.Raw, &o) != nil {
		return m.Raw
	}
	var parts []json.RawMessage
	if json.Unmarshal(o["content"], &parts) == nil && parts != nil {
		p, _ := json.Marshal(map[string]string{"type": "text", "text": text})
		o["content"], _ = json.Marshal(append([]json.RawMessage{p}, parts...))
	} else {
		var s string
		_ = json.Unmarshal(o["content"], &s)
		o["content"], _ = json.Marshal(text + "\n\n" + s)
	}
	b, err := json.Marshal(o)
	if err != nil {
		return m.Raw
	}
	return b
}

func userMessage(text string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"role": "user", "content": text})
	return b
}

// truncate は見積もりが max トークン以下になるよう末尾を落とす。
func truncate(s string, max int) string {
	if EstimateTokens(s) <= max {
		return s
	}
	r := []rune(s)
	lo, hi := 0, len(r)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EstimateTokens(string(r[:mid])) <= max {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return string(r[:lo])
}
