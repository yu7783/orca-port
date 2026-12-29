package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

const embedPath = "/v1/embeddings"

// inputTexts は input(文字列、文字列の配列、トークン列)から概算に使う文章とトークン数を取り出す。
func inputTexts(raw json.RawMessage) (texts []string, tokens int) {
	var v any
	json.Unmarshal(raw, &v)
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			texts = append(texts, x)
		case float64:
			tokens++
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	return texts, tokens
}

// embed はベクトル化を順番待ちに積み、上流の応答を受け取る。失敗時は応答まで済ませる。
func (g *Gateway) embed(w http.ResponseWriter, r *http.Request, model string, input json.RawMessage, body []byte) (captured, bool) {
	s := styleOf(r)
	req, ok := g.meta(w, r, s, "")
	if !ok {
		return captured{}, false
	}
	texts, tokens := inputTexts(input)
	req.Model, req.PromptTokens = model, estimateTokens(texts...)+tokens
	var res captured
	ok = g.serve(w, r, s, req, nil, &stream{w: w}, func(ctx context.Context, _ int, be core.Backend, ctl core.Control) (sched.Result, error) {
		c, result, err := fetch(ctx, be, model, embedPath, body)
		if err != nil {
			return failed(ctx, result, err)
		}
		if !ctl.Sent() {
			return failed(ctx, result, core.ErrPreempted)
		}
		res = c
		return result, nil
	})
	return res, ok
}

func (g *Gateway) openaiEmbeddings(w http.ResponseWriter, r *http.Request) {
	var f struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	body, ok := g.readBody(w, r, &f)
	if !ok {
		return
	}
	m, aliased, ok := g.model(w, styleOpenAI, f.Model)
	if !ok {
		return
	}
	if res, ok := g.embed(w, r, m.Spec.Name, f.Input, upstreamBody(w, body, m, aliased)); ok {
		res.write(w)
	}
}

// ollamaEmbed は /api/embed。llama-server は正規化したベクトルを返し、Ollama の同じ口と揃う。
func (g *Gateway) ollamaEmbed(w http.ResponseWriter, r *http.Request) {
	g.ollamaVectors(w, r, false)
}

// ollamaEmbeddings は旧 /api/embeddings。
func (g *Gateway) ollamaEmbeddings(w http.ResponseWriter, r *http.Request) {
	g.ollamaVectors(w, r, true)
}

func (g *Gateway) ollamaVectors(w http.ResponseWriter, r *http.Request, legacy bool) {
	start := g.opts.Now()
	var f object
	if _, ok := g.readBody(w, r, &f); !ok {
		return
	}
	fail := func(msg string) { writeError(w, styleOllama, http.StatusBadRequest, msg) }
	name, err := field[string](f, "model")
	if err != nil {
		fail(err.Error())
		return
	}
	inputKey := "input"
	if legacy {
		inputKey = "prompt"
	}
	var warn warnings
	unknownFields(f, &warn, "model", inputKey, "truncate", "dimensions", "options", "keep_alive")
	input := f[inputKey]
	if len(input) == 0 || string(input) == "null" {
		fail(inputKey + " がありません")
		return
	}
	// 次元を変えられないまま返すと、保存先の次元と食い違うので断る。
	if present(f["dimensions"]) && string(f["dimensions"]) != "0" {
		fail("dimensions の指定には対応していません")
		return
	}
	// false(切り詰めずに失敗させる)は llama-server の動きと同じ。
	if string(f["truncate"]) == "true" {
		warn.add("unsupported", "truncate")
	}
	if present(f["keep_alive"]) {
		warn.add("ignored", "keep_alive")
	}
	opts, err := field[object](f, "options")
	if err != nil {
		fail(err.Error())
		return
	}
	for k := range opts {
		warn.add("ignored", "options."+k)
	}
	if legacy {
		// 旧APIは正規化しない値を返していたが、ここでは正規化済みになる。
		warn.add("normalized", "embedding")
	}
	m, _, ok := g.model(w, styleOllama, name)
	if !ok {
		return
	}
	if name == "" {
		name = m.Spec.Name
	}
	warn.set(w.Header())

	res, ok := g.embed(w, r, m.Spec.Name, input, encode(map[string]any{"model": m.Spec.Name, "input": input}))
	if !ok {
		return
	}
	var v struct {
		stats
		Data []struct {
			Index     int             `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.body, &v); err != nil {
		writeError(w, styleOllama, http.StatusBadGateway, errBadEmbedding.Error())
		return
	}
	vectors := make([]json.RawMessage, len(v.Data))
	for _, d := range v.Data {
		if d.Index < 0 || d.Index >= len(vectors) || vectors[d.Index] != nil || d.Embedding == nil {
			writeError(w, styleOllama, http.StatusBadGateway, errBadEmbedding.Error())
			return
		}
		vectors[d.Index] = d.Embedding
	}
	if legacy {
		if len(vectors) == 0 {
			vectors = []json.RawMessage{json.RawMessage("[]")}
		}
		writeJSON(w, http.StatusOK, map[string]any{"embedding": vectors[0]})
		return
	}
	out := map[string]any{"model": name, "embeddings": vectors, "total_duration": g.opts.Now().Sub(start).Nanoseconds()}
	if v.Usage != nil || v.Timings != nil {
		out["prompt_eval_count"] = v.promptTokens()
	}
	writeJSON(w, http.StatusOK, out)
}

var errBadEmbedding = errors.New("モデルのベクトル化の応答を読めません")
