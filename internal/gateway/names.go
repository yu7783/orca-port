package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"orcaport/internal/core"
)

// gpuModel はGPUの順番待ちに使う疑似モデル。アプリからは見えず、指定もできない。
const gpuModel = "@gpu"

// models はアプリに見せるモデルの一覧。
func (g *Gateway) models() []core.ModelInfo {
	return slices.DeleteFunc(slices.Clone(g.e.Models()), func(m core.ModelInfo) bool { return m.Spec.Name == gpuModel })
}

// variants は ":latest" の有無を補った照合の候補。
func variants(name string) []string {
	return []string{name, strings.TrimSuffix(name, ":latest"), name + ":latest"}
}

func find(models []core.ModelInfo, name string) (core.ModelInfo, bool) {
	for _, alt := range variants(name) {
		if i := slices.IndexFunc(models, func(m core.ModelInfo) bool { return m.Spec.Name == alt }); i >= 0 {
			return models[i], true
		}
	}
	return core.ModelInfo{}, false
}

// SetAliases は別名と既定のモデルをその場で入れ替える。
func (g *Gateway) SetAliases(aliases map[string]string, defaultModel string) {
	g.aliasMu.Lock()
	defer g.aliasMu.Unlock()
	g.aliasMap, g.defaultModel = maps.Clone(aliases), defaultModel
}

// aliasConfig は今の別名と既定のモデル。返した対応表は書き換えない。
func (g *Gateway) aliasConfig() (map[string]string, string) {
	g.aliasMu.RLock()
	defer g.aliasMu.RUnlock()
	return g.aliasMap, g.defaultModel
}

// resolve は指定された名前を登録モデルにする。登録名が別名より優先する。
// aliased は別名か既定のモデルを使ったこと。
func (g *Gateway) resolve(name string) (m core.ModelInfo, aliased, ok bool) {
	aliases, def := g.aliasConfig()
	if name == "" {
		name, aliased = def, true
		if name == "" {
			return m, false, false
		}
	}
	models := g.models()
	if m, ok = find(models, name); ok {
		return m, aliased, true
	}
	for _, alt := range variants(name) {
		if target, found := aliases[alt]; found {
			m, ok = find(models, target)
			return m, true, ok
		}
	}
	return m, false, false
}

// model は登録モデルを返す。なければ一覧を添えて404を返す。
func (g *Gateway) model(w http.ResponseWriter, s style, name string) (core.ModelInfo, bool, bool) {
	_, def := g.aliasConfig()
	if name == "" && def == "" {
		writeError(w, s, http.StatusBadRequest, "model がありません")
		return core.ModelInfo{}, false, false
	}
	m, aliased, ok := g.resolve(name)
	if !ok {
		if name == "" {
			name = def
		}
		writeError(w, s, http.StatusNotFound, g.unknownModel(name))
		return m, false, false
	}
	if aliased {
		w.Header().Set("X-Orca-Model", url.PathEscape(m.Spec.Name))
	}
	return m, aliased, true
}

func (g *Gateway) unknownModel(name string) string {
	var names []string
	for _, m := range g.models() {
		names = append(names, m.Spec.Name)
	}
	return fmt.Sprintf("モデル %q は登録されていません。使えるモデル: %s", name, strings.Join(names, ", "))
}

// aliases は使える別名を名前順で返す。登録名と重なる別名は効かないので出さない。
func (g *Gateway) aliases() (names []string, targets map[string]core.ModelInfo) {
	models := g.models()
	targets = map[string]core.ModelInfo{}
	current, _ := g.aliasConfig()
	for _, a := range slices.Sorted(maps.Keys(current)) {
		if _, shadowed := find(models, a); shadowed {
			continue
		}
		if m, ok := find(models, current[a]); ok {
			names = append(names, a)
			targets[a] = m
		}
	}
	return names, targets
}

// rewriteBody は上流に渡す本文を直す。model が空でなければ置き換え、id_slot は除く。
// スロットの割り当ては Orca Port が管理するため。直す必要がなければ元のバイト列のまま返し、
// 直す場合も各項目の値は元の表記を保つ。body は検査済みのJSONであること。
func rewriteBody(body []byte, model string) (out []byte, droppedSlot bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return body, false
	}
	var members [][]byte
	changed := false
	for dec.More() {
		start := dec.InputOffset()
		key, err := dec.Token()
		if err != nil {
			return body, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return body, false
		}
		end := dec.InputOffset()
		switch {
		case key == "id_slot":
			changed, droppedSlot = true, true
			continue
		case key == "model" && model != "":
			changed = true
			members = append(members, append([]byte(`"model":`), encode(model)...))
			continue
		}
		members = append(members, bytes.TrimLeft(body[start:end], ", \t\r\n"))
	}
	if !changed {
		return body, false
	}
	out = append([]byte{'{'}, bytes.Join(members, []byte(","))...)
	return append(out, '}'), droppedSlot
}

// upstreamBody は本文を直し、除いた項目があれば知らせる。
func upstreamBody(w http.ResponseWriter, body []byte, m core.ModelInfo, aliased bool) []byte {
	name := ""
	if aliased {
		name = m.Spec.Name
	}
	out, dropped := rewriteBody(body, name)
	if dropped {
		var warn warnings
		warn.add("ignored", "id_slot")
		warn.set(w.Header())
	}
	return out
}
