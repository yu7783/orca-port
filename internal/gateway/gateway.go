// Package gateway はアプリからの HTTP を受け、仕事にして core.Engine へ積む。
//
// OpenAI互換、Ollama互換、Orca専用API(docs/専用API.md)の3つの受け口を持つ。
// 会話の本文はログに出さない。このパッケージはログ自体を出さない。
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"orcaport/internal/core"
	"orcaport/internal/rpac"
	"orcaport/internal/sched"
	"orcaport/internal/store"
)

// Options は受け口の設定。ゼロ値の項目は既定値を使う。
type Options struct {
	Heartbeat    time.Duration // 接続維持の信号の間隔。既定15秒
	MaxBodyBytes int64         // 本文の上限。既定64MiB(画像のbase64を含むため大きめ)
	// OllamaVersion は /api/version で返す互換版数。
	OllamaVersion string
	// Capabilities は completion 以外にモデルが実際に持つ能力("tools" "vision" "thinking" "insert")を返す。
	// ModelInfo に能力の情報がないため、分かる呼び出し側だけが指定する。
	Capabilities func(model string) []string
	Now          func() time.Time

	// Aliases は別名から登録名への対応。DefaultModel は model が空のときに使う。
	Aliases      map[string]string
	DefaultModel string
	// Version は /orca/v1/info で返す Orca Port の版。
	Version string
	// Backend は順番待ちを通さない問い合わせ(/props と /tokenize)に使う。
	// nil なら /props は設定値だけを返し、/tokenize は503になる。
	Backend core.Backend
	// Store は受付番号方式の仕事の保存先。nil ならメモリだけに置く。閉じるのは呼び出し側。
	Store *store.Store

	// Policy はアプリごとの方針。nil ならすべて「許可しない・無効」。
	Policy Policy
	// Apps はアプリの鍵の照合先。nil なら鍵を使わない。
	Apps Apps
	// Estimate はクラウドの1件の費用の見積もり(cloud.Backend.Estimate)。nil は価格不明。
	Estimate func(model string, body []byte) (int64, bool)
	// Quality は自動選択で使うモデルの性能の順位。大きいほど高性能。
	Quality func(model string) int
	// RPAC を指定すると会話の圧縮を使える。Summarizer は受け口が差し替える。
	RPAC *rpac.Options
	// SummaryModel は要約に使うモデル。空ならローカルのモデル。
	SummaryModel string
	// CloudCache はクラウドのモデルのキャッシュの条件。nil なら一般的な値。
	CloudCache func(model string) rpac.CloudPolicy
	// Batcher を指定すると、許可された裏方の受付番号方式の仕事を割引の一括処理に回す。
	Batcher   Batcher
	BatchPoll time.Duration // 完了を確かめる間隔。既定1分
	// Samples はお試し比較のために束ごとに控える依頼の件数。0(既定)は控えない。上限5。
	Samples   int
	SampleTTL time.Duration // 控えと比較結果の本文を残す時間。既定1時間
}

// Gateway はアプリ向けの受け口。
type Gateway struct {
	e       core.Engine
	opts    Options
	orca    *orcaState
	handler http.Handler

	aliasMu      sync.RWMutex
	aliasMap     map[string]string
	defaultModel string

	routes  *routes
	samples *samples
	rpac    *rpac.Engine
	seenMu  sync.Mutex
	seen    map[string]time.Time // 会話ごとの前回の依頼の時刻
	pendMu  sync.Mutex
	pending map[string]int  // アプリごとの、順番待ちに積む前の chat の数
	pended  chan struct{}   // pending が減るたびに閉じて作り直す
	root    context.Context // Close で取り消す
	stop    context.CancelCauseFunc
}

// ServeHTTP は http.Handler の実装。
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.handler.ServeHTTP(w, r) }

// New は受け口を作る。
func New(e core.Engine, opts Options) *Gateway {
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = 15 * time.Second
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 64 << 20
	}
	if opts.OllamaVersion == "" {
		opts.OllamaVersion = "0.12.0"
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.BatchPoll <= 0 {
		opts.BatchPoll = time.Minute
	}
	if opts.SampleTTL <= 0 {
		opts.SampleTTL = time.Hour
	}
	g := &Gateway{e: e, opts: opts, orca: newOrcaState(opts), routes: newRoutes(),
		samples: &samples{sets: map[string]*sampleSet{}}, seen: map[string]time.Time{},
		pending: map[string]int{}, pended: make(chan struct{})}
	g.SetAliases(opts.Aliases, opts.DefaultModel)
	g.root, g.stop = context.WithCancelCause(context.Background())
	if opts.RPAC != nil {
		o := *opts.RPAC
		o.Summarizer = summarizer{g}
		// Summarizer を与えているので失敗しない。
		g.rpac, _ = rpac.New(o)
	}
	if opts.Store != nil {
		g.watchBundles()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", g.chatCompletions)
	mux.HandleFunc("GET /v1/models", g.openaiModels)
	mux.HandleFunc("POST /v1/embeddings", g.openaiEmbeddings)
	mux.HandleFunc("POST /api/embed", g.ollamaEmbed)
	mux.HandleFunc("POST /api/embeddings", g.ollamaEmbeddings)
	mux.HandleFunc("GET /health", health)
	for _, p := range []string{"POST /api/pull", "POST /api/push", "POST /api/create", "POST /api/copy", "DELETE /api/delete"} {
		mux.HandleFunc(p, func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, styleOllama, http.StatusNotImplemented, "モデルの取得や変更には対応していません。登録済みのモデルを使うか、Orca Port の画面でモデルを追加してください")
		})
	}
	mux.HandleFunc("GET /props", g.props)
	mux.HandleFunc("POST /tokenize", g.tokenize)
	mux.HandleFunc("GET /orca/v1/info", g.info)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "Ollama is running")
	})
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"version": g.opts.OllamaVersion})
	})
	mux.HandleFunc("GET /api/tags", g.tags)
	mux.HandleFunc("GET /api/ps", g.ps)
	mux.HandleFunc("POST /api/show", g.show)
	mux.HandleFunc("POST /api/chat", g.ollamaChat)
	mux.HandleFunc("POST /api/generate", g.ollamaGenerate)
	mux.HandleFunc("POST /orca/v1/jobs", g.orcaSubmit)
	mux.HandleFunc("GET /orca/v1/jobs/{id}", g.orcaStatus)
	mux.HandleFunc("GET /orca/v1/jobs/{id}/result", g.orcaResult)
	mux.HandleFunc("DELETE /orca/v1/jobs/{id}", g.orcaDelete)
	mux.HandleFunc("POST /orca/v1/jobs/{id}/retry", g.orcaRetry)
	mux.HandleFunc("GET /orca/v1/bundles/{id}", g.orcaBundle)

	g.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNSリバインディング対策。名前解決で127.0.0.1に向けた別サイトは Host が違う。
		if !localHost(r.Host) {
			writeError(w, styleOf(r), http.StatusForbidden, "このホスト名では利用できません")
			return
		}
		// ブラウザーは書き込みに必ず Origin を付ける。CORSは許可しないので preflight もここでは通らない。
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" && !localOrigin(o) {
				writeError(w, styleOf(r), http.StatusForbidden, "別のサイトからの書き込みは受け付けません")
				return
			} else if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); o != "" && r.Method != http.MethodDelete && t != "application/json" {
				// ブラウザーが事前の確認なしに送れる形を断る。Origin の無いコマンドなどは今までどおり通す
				writeError(w, styleOf(r), http.StatusUnsupportedMediaType, "Content-Type は application/json にしてください")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
	return g
}

func localHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	return strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
}

func localOrigin(o string) bool {
	u, err := url.Parse(o)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && localHost(u.Host)
}

// style はエラーの返し方。
type style int

const (
	styleOpenAI style = iota // 専用APIもこの形
	styleOllama
)

func styleOf(r *http.Request) style {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return styleOllama
	}
	return styleOpenAI
}

func errorBody(s style, status int, msg string) []byte {
	var v any = map[string]string{"error": msg}
	if s == styleOpenAI {
		typ := "invalid_request_error"
		if status >= 500 {
			typ = "server_error"
		}
		v = map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": status}}
	}
	return encode(v)
}

// encode は改行なしのJSONにする。<>& は置き換えない。
func encode(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte(`{"error":"応答を作れません"}`)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(encode(v))
}

func writeError(w http.ResponseWriter, s style, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(errorBody(s, status, msg))
}

// readBody は本文を読み、JSONとして v に入れる。失敗時は応答まで済ませる。
func (g *Gateway) readBody(w http.ResponseWriter, r *http.Request, v any) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.opts.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, styleOf(r), http.StatusRequestEntityTooLarge, "本文が大きすぎます")
		} else {
			writeError(w, styleOf(r), http.StatusBadRequest, "本文を読めません")
		}
		return nil, false
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeError(w, styleOf(r), http.StatusBadRequest, "JSONが不正です: "+err.Error())
		return nil, false
	}
	return body, true
}

// meta はヘッダーから仕事の属性を作る。claimed は本文で名乗ったアプリ名で、ヘッダーより優先する。
// 解釈できなければ応答まで済ませる。
func (g *Gateway) meta(w http.ResponseWriter, r *http.Request, s style, claimed string) (sched.Request, bool) {
	req, err := parseMeta(r)
	if err != nil {
		writeError(w, s, http.StatusBadRequest, err.Error())
		return req, false
	}
	if claimed != "" {
		req.App = claimed
	}
	if req.App, err = g.identify(r, req.App); err != nil {
		writeError(w, s, http.StatusUnauthorized, err.Error())
		return req, false
	}
	return req, true
}

func parseMeta(r *http.Request) (sched.Request, error) {
	var req sched.Request
	decode := func(name string) (string, error) {
		v, err := url.PathUnescape(r.Header.Get(name))
		if err != nil || !utf8.ValidString(v) {
			return "", fmt.Errorf("%s を解釈できません。UTF-8のパーセントエンコードで送ってください", name)
		}
		return v, nil
	}
	var err error
	if req.App, err = decode("X-Orca-App"); err != nil {
		return req, err
	}
	if req.BundleKey, err = decode("X-Orca-Bundle"); err != nil {
		return req, err
	}
	if req.BundleLabel, err = decode("X-Orca-Bundle-Label"); err != nil {
		return req, err
	}
	if v := r.Header.Get("X-Orca-Bundle-Total"); v != "" {
		if req.BundleTotal, err = strconv.Atoi(v); err != nil || req.BundleTotal < 0 {
			return req, errors.New("X-Orca-Bundle-Total は0以上の整数で指定してください")
		}
	}
	if v := r.Header.Get("X-Orca-Priority"); v != "" {
		if req.Class, err = parseClass(v); err != nil {
			return req, err
		}
	}
	if req.App == "" {
		req.App = appFromUA(r.UserAgent())
	}
	return req, nil
}

// contextManaged は、アプリが文脈を自分で管理している印を読む。
func contextManaged(r *http.Request) (bool, error) {
	switch r.Header.Get("X-Orca-Context-Managed") {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	}
	return false, errors.New("X-Orca-Context-Managed は 0 か 1 で指定してください")
}

func parseClass(v string) (*sched.Class, error) {
	c, ok := map[string]sched.Class{"background": sched.Background, "normal": sched.Normal, "interactive": sched.Interactive,
		// 以前のアプリが使う別名
		"high": sched.Interactive, "low": sched.Background}[v]
	if !ok {
		return nil, fmt.Errorf("優先度 %q は指定できません(background / normal / interactive)", v)
	}
	return &c, nil
}

// appFromUA は User-Agent の製品名だけを取り出す。版数やOSの情報は束を割るので捨てる。
func appFromUA(ua string) string {
	name := ""
	fields := strings.Fields(ua)
	if len(fields) > 0 {
		name, _, _ = strings.Cut(fields[0], "/")
	}
	if name == "Mozilla" {
		// ブラウザー系の UA は先頭が共通なので、アプリ固有の製品名を探す。
		depth := 0
		for _, f := range fields[1:] {
			open := strings.Count(f, "(")
			inside := depth > 0 || open > 0
			depth += open - strings.Count(f, ")")
			p, _, ok := strings.Cut(f, "/")
			if !inside && ok && !slices.Contains([]string{"AppleWebKit", "Chrome", "Safari", "Gecko", "Version", "Mobile", "Electron"}, p) {
				name = p
				break
			}
		}
	}
	if name == "" || !utf8.ValidString(name) || len(name) > 64 {
		return "unknown"
	}
	return name
}

// estimateTokens は文字数からの概算。英数字は約4文字、日本語などは約1文字で1トークン。
func estimateTokens(texts ...string) int {
	ascii, other := 0, 0
	for _, s := range texts {
		for _, c := range s {
			if c < utf8.RuneSelf {
				ascii++
			} else {
				other++
			}
		}
	}
	return (ascii+3)/4 + other
}

// contentText は content(文字列か部品の配列)から文章だけを取り出す。
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}
