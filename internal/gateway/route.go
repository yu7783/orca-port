package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/rpac"
	"orcaport/internal/sched"
)

// 自動で選ぶ別名。登録名と設定の別名が優先する。
var autoAliases = map[string]cloud.Policy{
	"auto": "", "auto-fast": cloud.PolicyFast, "auto-quality": cloud.PolicyQuality, "auto-saving": cloud.PolicySave,
}

const (
	pinTTL      = time.Hour   // 明示された束と会話
	implicitPin = time.Minute // 束の指定がない依頼のまとまり(sched の束の既定と同じ)
	pinMax      = 2000
	routeMax    = 500
)

// ask は振り分けと圧縮に使う、chat の依頼の特徴。
type ask struct {
	body     []byte
	messages []rpac.Message
	raw      []json.RawMessage
	tools    json.RawMessage
	images   bool
	wantJSON bool
	managed  bool // アプリが文脈を管理している。圧縮も、比較用の控えもしない
}

func newAsk(body []byte) *ask {
	var v struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
		Format   struct {
			Type string `json:"type"`
		} `json:"response_format"`
	}
	json.Unmarshal(body, &v)
	a := &ask{body: body, raw: v.Messages, tools: v.Tools, wantJSON: v.Format.Type == "json_object" || v.Format.Type == "json_schema"}
	if !present(a.tools) {
		a.tools = nil
	}
	a.messages, _ = rpac.ParseMessages(v.Messages)
	a.images = slices.ContainsFunc(a.messages, func(m rpac.Message) bool { return m.Images > 0 })
	return a
}

// conversation は会話の識別子。本文は残さず、最初の利用者の発言のハッシュにする。
// continued は返事を含む(会話の途中である)こと。
func (a *ask) conversation(app string) (id string, continued bool) {
	for _, m := range a.messages {
		if m.Role == "assistant" {
			continued = true
		}
		if m.Role == "user" && id == "" {
			sum := sha256.Sum256([]byte(app + "\x00" + m.Text))
			id = string(sum[:16])
		}
	}
	return id, continued
}

// RouteInfo は自動で選んだ実行先と理由。管理画面用。
type RouteInfo struct {
	JobID    string    `json:"jobId"`
	BundleID string    `json:"bundleId"`
	App      string    `json:"app"`
	Model    string    `json:"model"`
	Where    string    `json:"where"` // local / cloud
	Reason   string    `json:"reason"`
	Time     time.Time `json:"time"`
}

type pin struct {
	model string
	until time.Time
}

type routes struct {
	mu        sync.Mutex
	pins      map[string]pin
	overrides map[string]pin       // お試し比較で利用者が選んだ実行先
	stats     map[[2]string][2]int // アプリとモデルごとの件数と失敗数
	log       []RouteInfo
}

func newRoutes() *routes {
	return &routes{pins: map[string]pin{}, overrides: map[string]pin{}, stats: map[[2]string][2]int{}}
}

func (g *Gateway) record(info RouteInfo) {
	t := g.routes
	t.mu.Lock()
	defer t.mu.Unlock()
	t.log = append(t.log, info)
	if len(t.log) > routeMax {
		t.log = slices.Delete(t.log, 0, len(t.log)-routeMax)
	}
}

// Routes は最近の自動選択を古い順に返す。
func (g *Gateway) Routes() []RouteInfo {
	g.routes.mu.Lock()
	defer g.routes.mu.Unlock()
	return slices.Clone(g.routes.log)
}

// BundleRoute は束の直近の自動選択を返す。
func (g *Gateway) BundleRoute(bundleID string) (RouteInfo, bool) {
	list := g.Routes()
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].BundleID == bundleID {
			return list[i], true
		}
	}
	return RouteInfo{}, false
}

// outcome は実績を数える。
func (g *Gateway) outcome(app, model string, bad bool) {
	t := g.routes
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.stats) >= pinMax {
		clear(t.stats)
	}
	s := t.stats[[2]string{app, model}]
	s[0]++
	if bad {
		s[1]++
	}
	// 古い実績に引きずられないように半減させる。
	if s[0] >= 40 {
		s[0], s[1] = s[0]/2, s[1]/2
	}
	t.stats[[2]string{app, model}] = s
}

func (g *Gateway) capabilities(model string) []string {
	if g.opts.Capabilities == nil {
		return nil
	}
	return g.opts.Capabilities(model)
}

// candidates は振り分けの候補。routes.mu を持って呼ぶ。
func (g *Gateway) candidates(app string, a *ask, prompt, output int) []cloud.Candidate {
	var out []cloud.Candidate
	for _, m := range g.models() {
		caps := g.capabilities(m.Spec.Name)
		if slices.Contains(caps, "embedding") {
			continue
		}
		s := g.routes.stats[[2]string{app, m.Spec.Name}]
		c := cloud.Candidate{Model: m.Spec.Name, Cloud: m.Spec.Remote, CtxSize: m.CtxSize,
			Images: slices.Contains(caps, "vision"), Tools: slices.Contains(caps, "tools"), Runs: s[0], Fails: s[1]}
		if g.opts.Quality != nil {
			c.Quality = g.opts.Quality(m.Spec.Name)
		}
		pre, gen := m.Spec.PrefillTPS, m.Spec.GenerateTPS
		if pre <= 0 {
			pre = 500
		}
		if gen <= 0 {
			gen = 20
		}
		c.ETA = time.Duration((float64(prompt)/pre + float64(output)/gen) * float64(time.Second))
		if !m.Spec.Remote && m.State != core.ModelReady {
			c.ETA += m.Spec.LoadTime
		}
		if m.Spec.Remote && g.opts.Estimate != nil {
			if v, ok := g.opts.Estimate(m.Spec.Name, a.body); ok {
				c.Cost = &v
			}
		}
		out = append(out, c)
	}
	return out
}

func outputGuess(max int) int {
	if max > 0 {
		return max
	}
	return 512
}

func overrideKey(app, bundle, model string) string {
	if bundle != "" {
		return "b\x00" + app + "\x00" + bundle
	}
	return "m\x00" + app + "\x00" + model
}

type choice struct {
	m       core.ModelInfo
	aliased bool // 本文の model を書き換える
	auto    bool // 自動の別名が指定された
	reason  string
}

// choose は実行先を決める。失敗時は応答まで済ませる。a が nil なら自動で選ばない。
func (g *Gateway) choose(w http.ResponseWriter, s style, name string, req *sched.Request, a *ask) (c choice, ok bool) {
	g.applyClass(req)
	effective := name
	if effective == "" {
		_, effective = g.aliasConfig()
	}
	m, aliased, found := g.resolve(name)
	prefer, isAuto := autoAliases[effective]
	isAuto = isAuto && !found && a != nil
	pol := g.policy(req.App, req.BundleKey)
	if !found && !isAuto {
		m, aliased, ok = g.model(w, s, name)
		return choice{m: m, aliased: aliased}, ok
	}
	c = choice{m: m, aliased: aliased, auto: isAuto}
	if a != nil && (isAuto || pol.AutoRoute) {
		if !isAuto || prefer == "" {
			prefer = pol.Prefer
		}
		d, cands := g.decide(req, a, pol, effective, prefer)
		if !d.OK {
			if !pol.AllowExternal && len(cands) > 0 && !slices.ContainsFunc(cands, func(c cloud.Candidate) bool { return !c.Cloud }) {
				writeError(w, s, http.StatusForbidden, deniedMessage(req.App, effective))
			} else {
				writeError(w, s, http.StatusBadRequest, "実行先を選べません: "+d.Reason)
			}
			return c, false
		}
		c.m, _ = find(g.models(), d.Model)
		c.aliased, c.reason = true, d.Reason
	}
	if a != nil {
		if over, ok := g.override(req, c.m, pol); ok {
			c.m, c.aliased, c.reason = over, true, "お試し比較で利用者が選んだ実行先を使います"
		}
	}
	if c.m.Spec.Remote && !pol.AllowExternal {
		writeError(w, s, http.StatusForbidden, deniedMessage(req.App, c.m.Spec.Name))
		return c, false
	}
	if c.aliased {
		w.Header().Set("X-Orca-Model", url.PathEscape(c.m.Spec.Name))
	}
	if c.reason != "" {
		w.Header().Set("X-Orca-Route", url.PathEscape(c.reason))
	}
	return c, true
}

func (g *Gateway) override(req *sched.Request, m core.ModelInfo, pol AppPolicy) (core.ModelInfo, bool) {
	t := g.routes
	t.mu.Lock()
	p, ok := t.overrides[overrideKey(req.App, req.BundleKey, m.Spec.Name)]
	t.mu.Unlock()
	if !ok || !g.opts.Now().Before(p.until) {
		return m, false
	}
	o, ok := find(g.models(), p.model)
	if !ok || o.Spec.Remote && !pol.AllowExternal {
		return m, false
	}
	return o, true
}

// decide は束や会話の途中なら同じ実行先を使い、そうでなければ cloud.Route で選ぶ。
func (g *Gateway) decide(req *sched.Request, a *ask, pol AppPolicy, name string, prefer cloud.Policy) (cloud.Decision, []cloud.Candidate) {
	t := g.routes
	t.mu.Lock()
	defer t.mu.Unlock()
	now := g.opts.Now()
	output := outputGuess(req.MaxTokens)
	cands := g.candidates(req.App, a, req.PromptTokens, output)

	conv, continued := a.conversation(req.App)
	var strict, implicit, convKey string
	if conv != "" {
		convKey = "c\x00" + req.App + "\x00" + conv
	}
	switch {
	case req.BundleKey != "":
		strict = "b\x00" + req.App + "\x00" + req.BundleKey
	case continued:
		strict = convKey
	default:
		implicit = "a\x00" + req.App + "\x00" + name
	}
	get := func(k string) string {
		if p, ok := t.pins[k]; ok && now.Before(p.until) {
			return p.model
		}
		return ""
	}
	r := cloud.RouteRequest{Model: "auto", AllowExternal: pol.AllowExternal, PromptTokens: req.PromptTokens, OutputTokens: output,
		NeedImages: a.images, NeedTools: a.tools != nil, Policy: prefer, BudgetLeft: pol.BudgetLeft}
	route := func() cloud.Decision {
		d := cloud.Route(r, cands)
		// 圧縮するアプリは、長さが足りなくても圧縮で収まることがある。
		if !d.OK && pol.RPAC && g.rpac != nil && !a.managed {
			short := r
			short.PromptTokens = 0
			d = cloud.Route(short, cands)
		}
		return d
	}
	var d cloud.Decision
	switch {
	case strict != "" && get(strict) != "":
		r.Pinned = get(strict)
		d = route()
	case implicit != "" && get(implicit) != "":
		r.Pinned = get(implicit)
		// 推測でまとめた依頼なので、使えなければ選び直す。
		if d = route(); !d.OK {
			r.Pinned = ""
			d = route()
		}
	default:
		d = route()
	}
	if d.OK {
		if len(t.pins) >= pinMax {
			for k, p := range t.pins {
				if !now.Before(p.until) || len(t.pins) >= pinMax {
					delete(t.pins, k)
				}
			}
		}
		if strict != "" {
			t.pins[strict] = pin{d.Model, now.Add(pinTTL)}
		}
		if implicit != "" {
			t.pins[implicit] = pin{d.Model, now.Add(implicitPin)}
		}
		if convKey != "" {
			t.pins[convKey] = pin{d.Model, now.Add(pinTTL)}
		}
	}
	return d, cands
}
