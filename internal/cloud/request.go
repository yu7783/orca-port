package cloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
)

// object は順序と値のバイト列を保つ JSON のオブジェクト。
// 加工でキャッシュの先頭一致を壊さないために使う。
type object struct {
	keys []string
	vals map[string]json.RawMessage
}

func parseObject(b []byte) (*object, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	o := &object{vals: map[string]json.RawMessage{}}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		o.set(k, v)
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return o, nil
}

func (o *object) get(k string) json.RawMessage { return o.vals[k] }

func (o *object) has(k string) bool {
	v, ok := o.vals[k]
	return ok && string(v) != "null"
}

func (o *object) set(k string, v json.RawMessage) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *object) del(k string) {
	if _, ok := o.vals[k]; ok {
		delete(o.vals, k)
		o.keys = slices.DeleteFunc(o.keys, func(s string) bool { return s == k })
	}
}

func (o *object) bytes() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(marshal(k))
		b.WriteByte(':')
		b.Write(o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}

// marshal は HTML 向けの置き換えをしない json.Marshal。
func marshal(v any) json.RawMessage {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return json.RawMessage("null")
	}
	return bytes.TrimRight(b.Bytes(), "\n")
}

func (o *object) int(k string) int {
	n, _ := strconv.Atoi(string(o.get(k)))
	return max(n, 0)
}

// llama-server だけの項目。クラウドへは送らず、警告にする。
var llamaOnly = []string{"id_slot", "cache_prompt", "chat_template_kwargs", "timings_per_token", "return_progress"}

// toCompatible は OpenAI 互換の本文を作る。model 以外の値は元のバイト列のまま。
func toCompatible(f *object, m Model, p Provider, stream, capped bool) ([]byte, int, []string, error) {
	var warns []string
	f.set("model", marshal(m.Upstream))
	for _, k := range llamaOnly {
		if f.has(k) {
			f.del(k)
			warns = append(warns, "ignored="+k)
		}
	}
	limit := max(f.int("max_tokens"), f.int("max_completion_tokens"))
	if limit == 0 {
		limit = m.MaxOutput
		// 上限があるときは、見積もりを超える出力をさせない。
		if capped {
			k := "max_tokens"
			if p.Kind == OpenAI {
				k = "max_completion_tokens"
			}
			f.del("max_tokens")
			f.del("max_completion_tokens")
			f.set(k, marshal(limit))
			warns = append(warns, "added="+k)
		}
	}
	if stream && !p.NoStreamUsage {
		so := &object{vals: map[string]json.RawMessage{}}
		if f.has("stream_options") {
			v, err := parseObject(f.get("stream_options"))
			if err != nil {
				return nil, 0, nil, errors.New("stream_options が不正です")
			}
			so = v
		}
		so.set("include_usage", json.RawMessage("true"))
		f.set("stream_options", so.bytes())
	}
	n := max(f.int("n"), 1)
	if n > 128 || limit > 1<<24 {
		return nil, 0, nil, errors.New("n または出力の上限が大きすぎます")
	}
	return f.bytes(), limit * n, warns, nil
}

// unpriced はトークン以外の料金が出る指定を返す。
func unpriced(f *object) string {
	for _, k := range []string{"web_search_options", "audio", "plugins", "models"} {
		if f.has(k) {
			return k
		}
	}
	if v := string(f.get("service_tier")); f.has("service_tier") && v != `"auto"` && v != `"default"` && v != `"flex"` {
		return "service_tier"
	}
	var tools []struct {
		Type string `json:"type"`
	}
	json.Unmarshal(f.get("tools"), &tools)
	for _, t := range tools {
		if t.Type != "function" && t.Type != "custom" {
			return "提供元の組み込みツール"
		}
	}
	return ""
}

// estimateTokens は入力トークン数の上限寄りの見積もり。
// 1バイトを1トークンと数え、画像は1枚を一定の値にする。
func estimateTokens(body []byte) int {
	var v any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	d.Decode(&v)
	n := len(body) + 2000
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			if img, ok := t["image_url"].(map[string]any); ok {
				u, _ := img["url"].(string)
				n += 10000 - len(u)
			}
			for _, c := range t {
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(v)
	return max(n, 2000)
}
