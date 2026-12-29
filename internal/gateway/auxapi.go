package gateway

import (
	"encoding/json"
	"io"
	"net/http"

	"orcaport/internal/core"
)

// apiVersion は Orca 専用APIの版。互換性のない変更で上げる。
const apiVersion = 1

func health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (g *Gateway) info(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name": "orcaport", "version": g.opts.Version, "apiVersion": apiVersion,
		"features": []string{"openai", "ollama", "headers", "jobs", "bundles", "embeddings", "aliases", "props", "tokenize", "retry", "idempotency", "route", "context", "context-managed", "escalation"},
	})
}

// direct は読み込み済みのモデルにだけ、順番待ちを通さず問い合わせる。
// Backend.Do は読み込みを起こさないので、直前に降ろされても失敗するだけで済む。
func (g *Gateway) direct(r *http.Request, m core.ModelInfo, path string, body []byte) (captured, bool, error) {
	// クラウドへは順番待ちを通さずに何も送らない。
	if g.opts.Backend == nil || m.State != core.ModelReady || m.Spec.Remote {
		return captured{}, false, nil
	}
	var h http.Header
	if body != nil {
		h = http.Header{"Content-Type": {"application/json"}}
	}
	res, err := g.opts.Backend.Do(r.Context(), m.Spec.Name, path, h, body)
	if err != nil {
		return captured{}, true, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, g.opts.MaxBodyBytes))
	return captured{res.StatusCode, res.Header, b}, true, err
}

// props は設定値を返し、読み込み済みなら上流の値で補う。
// 上流の値には直近の入力や内部のパスが混ざりうるので、許した項目だけを写す。
func (g *Gateway) props(w http.ResponseWriter, r *http.Request) {
	m, _, ok := g.model(w, styleOpenAI, r.URL.Query().Get("model"))
	if !ok {
		return
	}
	nctx := any(m.CtxSize)
	out := map[string]any{"model": m.Spec.Name, "loaded": false, "total_slots": m.Spec.Slots}
	if res, asked, err := g.direct(r, m, "/props", nil); asked && err == nil && res.status == http.StatusOK {
		var up object
		if json.Unmarshal(res.body, &up) == nil {
			out["loaded"] = true
			for _, k := range []string{"total_slots", "modalities", "chat_template", "chat_template_caps", "bos_token", "eos_token", "build_info"} {
				if v, ok := up[k]; ok {
					out[k] = v
				}
			}
			var d struct {
				NCtx int `json:"n_ctx"`
			}
			if json.Unmarshal(up["default_generation_settings"], &d) == nil && d.NCtx > 0 {
				nctx = d.NCtx
			}
		}
	}
	out["default_generation_settings"] = map[string]any{"n_ctx": nctx}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) tokenize(w http.ResponseWriter, r *http.Request) {
	var f struct {
		Model string `json:"model"`
	}
	body, ok := g.readBody(w, r, &f)
	if !ok {
		return
	}
	m, aliased, ok := g.model(w, styleOpenAI, f.Model)
	if !ok {
		return
	}
	res, asked, err := g.direct(r, m, "/tokenize", upstreamBody(w, body, m, aliased))
	switch {
	case !asked:
		writeError(w, styleOpenAI, http.StatusServiceUnavailable, "モデルが読み込まれていないため数えられません。読み込みは起こしません")
	case err != nil:
		writeError(w, styleOpenAI, http.StatusServiceUnavailable, err.Error())
	default:
		res.write(w)
	}
}
