package cloud

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"orcaport/internal/core"
)

const maxBody = 64 << 20

var errTimeout = errors.New("時間切れ")

// Do は OpenAI の /v1/chat/completions 形式を受け、同じ形式で返す。
// 上限や変換の都合で断る場合は、理由を書いた 4xx の応答を返す(err は nil)。
// app のヘッダーは外へ送らない。
func (b *Backend) Do(ctx context.Context, model, path string, _ http.Header, body []byte) (*http.Response, error) {
	if err := b.check(model); err != nil {
		return nil, err
	}
	m := b.models[model]
	p := b.providers[m.Provider]
	if path != "/v1/chat/completions" {
		return reply(404, "unsupported_path", "クラウドのモデルは /v1/chat/completions だけに対応します", ""), nil
	}
	caller, ok := ctx.Value(callerKey{}).(Caller)
	if !ok || !caller.AllowExternal {
		return reply(403, "external_not_allowed", "外部送信が許可されていないため、クラウドへは送りません", ""), nil
	}
	f, err := parseObject(body)
	if err != nil {
		return reply(400, "invalid_request_error", "本文が JSON のオブジェクトではありません", ""), nil
	}
	stream := string(f.get("stream")) == "true"
	price, priced := b.opt.Prices.Lookup(p.Provider, m.Upstream, b.opt.Now())
	capped := false
	if b.opt.Ledger != nil {
		capped = b.opt.Ledger.HasLimit(caller.App)
		priced = priced && price.Currency == b.opt.Ledger.Currency()
	}

	var out []byte
	var warns []string
	var maxOut int
	if p.Kind == Anthropic {
		out, maxOut, warns, err = toAnthropic(f, m)
	} else {
		out, maxOut, warns, err = toCompatible(f, m, p.Provider, stream, capped)
	}
	if err != nil {
		return reply(400, "invalid_request_error", err.Error(), ""), nil
	}

	sink, _ := ctx.Value(sinkKey{}).(func(UsageReport))
	meter := &meter{b: b, sink: sink, report: UsageReport{App: caller.App, Bundle: caller.Bundle, Model: m.Name, Provider: p.Name}, price: price, priced: priced}
	if capped {
		if !priced {
			return reply(402, "price_unknown", "このモデルは価格が不明です。費用の上限があるため送りません", ""), nil
		}
		if k := unpriced(f); k != "" && p.Kind != Anthropic {
			return reply(402, "price_unknown", k+" は追加料金が見積もれないため、費用の上限がある場合は使えません", ""), nil
		}
	}
	if b.opt.Ledger != nil {
		var est int64
		if priced {
			est = price.estimate(estimateTokens(body), maxOut)
		}
		id, err := b.opt.Ledger.Reserve(caller.App, caller.Bundle, est, priced)
		if err != nil {
			var le *LimitError
			if errors.As(err, &le) {
				return reply(402, "budget_exceeded", le.Error(), ""), nil
			}
			return nil, &core.EngineError{Model: model, Reason: "費用の記録に失敗したため、送りません", Err: err}
		}
		meter.id, meter.estimate = id, est
	} else if priced {
		meter.estimate = price.estimate(estimateTokens(body), maxOut)
	}

	ctx, cancel := context.WithCancelCause(ctx)
	unhook := context.AfterFunc(b.root, func() { cancel(core.ErrClosed) })
	var total *time.Timer
	if b.opt.TotalTimeout > 0 {
		total = time.AfterFunc(b.opt.TotalTimeout, func() { cancel(errTimeout) })
	}
	done := func() {
		unhook()
		if total != nil {
			total.Stop()
		}
		cancel(nil)
	}

	res, err := b.send(ctx, p, model, out, meter)
	if err != nil {
		done()
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		defer done()
		meter.release()
		return upstreamFailure(res, p.Name, meter.key), nil
	}

	h := http.Header{}
	if len(warns) > 0 {
		h.Set("X-Orca-Cloud-Warning", strings.Join(warns, ", "))
	}
	if stream {
		h.Set("Content-Type", "text/event-stream; charset=utf-8")
		s := &streamBody{ctx: ctx, cancel: cancel, done: done, src: res.Body, br: bufio.NewReader(res.Body),
			meter: meter, idle: b.opt.IdleTimeout, model: model}
		if p.Kind == Anthropic {
			s.conv = newStreamConverter(m.Name, b.opt.Now())
		}
		return &http.Response{StatusCode: 200, Status: "200 OK", Header: h, Body: s, ContentLength: -1}, nil
	}

	defer done()
	defer res.Body.Close()
	idle := time.AfterFunc(b.opt.HeaderTimeout, func() { cancel(errTimeout) })
	defer idle.Stop()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		meter.settle(nil)
		return nil, netError(ctx, model, "応答が途中で切れました")
	}
	var usage *Usage
	if p.Kind == Anthropic {
		raw, usage, err = fromAnthropic(raw, m.Name, b.opt.Now())
	} else {
		var v struct {
			Usage *wireUsage `json:"usage"`
		}
		err = json.Unmarshal(raw, &v)
		usage = v.Usage.usage()
	}
	if err != nil {
		meter.settle(nil)
		return nil, &core.EngineError{Model: model, Reason: "クラウドの応答を読み取れません"}
	}
	cost := meter.settle(usage)
	h.Set("Content-Type", "application/json; charset=utf-8")
	if cost == nil {
		h.Set("X-Orca-Cost", "unknown")
	} else {
		h.Set("X-Orca-Cost", fmt.Sprintf("%.6f %s", float64(*cost)/1e6, price.Currency))
	}
	return &http.Response{StatusCode: 200, Status: "200 OK", Header: h,
		Body: io.NopCloser(bytes.NewReader(raw)), ContentLength: int64(len(raw))}, nil
}

// send は送って、429 と 5xx だけをやり直す。失敗した場合、予約はここで片付ける。
func (b *Backend) send(ctx context.Context, p target, model string, body []byte, meter *meter) (*http.Response, error) {
	var key string
	if !p.NoKey {
		var err error
		key, err = b.keys.Key(p.Name)
		key = strings.TrimSpace(key)
		if err != nil || key == "" || strings.ContainsAny(key, "\r\n\x00") {
			// KeySource のエラー文は信用しない(値が混ざる恐れがある)。
			meter.release()
			return nil, &core.EngineError{Model: model, Reason: fmt.Sprintf("接続先 %q の API キーが使えません。設定してください", p.Name)}
		}
	}
	meter.key = key
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			meter.release()
			return nil, netError(ctx, model, "取り消されました")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
		if err != nil {
			meter.release()
			return nil, &core.EngineError{Model: model, Reason: "要求を作れません"}
		}
		req.GetBody = nil // net/http による黙った再送をさせない
		req.Header.Set("Content-Type", "application/json")
		if p.Kind == Anthropic {
			req.Header.Set("anthropic-version", anthropicVersion)
			if key != "" {
				req.Header.Set("x-api-key", key)
			}
		} else if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		cctx, ccancel := context.WithCancelCause(ctx)
		timer := time.AfterFunc(b.opt.HeaderTimeout, func() { ccancel(errTimeout) })
		res, err := b.client.Do(req.WithContext(cctx))
		timedOut := !timer.Stop()
		if err != nil || timedOut {
			if res != nil {
				res.Body.Close()
			}
			ccancel(nil)
			var op *net.OpError
			if errors.As(err, &op) && op.Op == "dial" {
				meter.release() // 届いていないので課金されない
			} else {
				meter.settle(nil) // 届いたか分からないので見積もりで数える
			}
			if timedOut {
				return nil, &core.EngineError{Model: model, Reason: "クラウドからの応答が時間切れになりました", Err: errTimeout}
			}
			return nil, netError(ctx, model, fmt.Sprintf("接続先 %q に接続できません", p.Name))
		}
		// cctx は本文を読み終えるまで生かす。親の ctx が終われば一緒に終わる。
		res.Body = &cancelBody{res.Body, func() { ccancel(nil) }}
		retryable := res.StatusCode == 429 || res.StatusCode >= 500
		if !retryable || attempt >= b.opt.MaxRetries {
			return res, nil
		}
		wait := b.opt.RetryBase << attempt
		if v, ok := retryAfter(res.Header.Get("Retry-After"), b.opt.Now()); ok {
			wait = v
		}
		if wait > b.opt.MaxRetryWait {
			return res, nil
		}
		res.Body.Close()
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
		}
	}
}

type cancelBody struct {
	io.ReadCloser
	cancel func()
}

func (c *cancelBody) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

func retryAfter(v string, now time.Time) (time.Duration, bool) {
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(min(n, 1<<30)) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0), true
	}
	return 0, false
}

// netError は取り消しならその原因を、それ以外は決まった文だけのエラーを返す。
func netError(ctx context.Context, model, reason string) error {
	if ctx.Err() != nil {
		if c := context.Cause(ctx); c == errTimeout {
			return &core.EngineError{Model: model, Reason: "クラウドの処理が時間切れになりました", Err: errTimeout}
		} else if c == core.ErrClosed {
			return core.ErrClosed
		}
		return ctx.Err()
	}
	return &core.EngineError{Model: model, Reason: reason}
}

func errorJSON(status int, code, message, param string) []byte {
	e := map[string]any{"message": message, "type": code, "code": status}
	if param != "" {
		e["param"] = param
	}
	b, _ := json.Marshal(map[string]any{"error": e})
	return b
}

func reply(status int, code, message, param string) *http.Response {
	b := errorJSON(status, code, message, param)
	return &http.Response{StatusCode: status, Status: http.StatusText(status),
		Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
		Body:   io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b))}
}

var safeToken = regexp.MustCompile(`^[A-Za-z0-9_.\[\]-]{1,64}$`)

// safeField は提供元のエラーから、識別子の形のものだけを通す。
// 説明文は会話の本文やキーを含むことがあるので使わない。
func safeField(v any, key string) string {
	s, _ := v.(string)
	if !safeToken.MatchString(s) || key != "" && (strings.Contains(s, key) || strings.Contains(key, s) && len(s) > 8) {
		return ""
	}
	return s
}

func describeError(raw []byte, key string) (typ, param string) {
	var v struct {
		Error map[string]any `json:"error"`
	}
	json.Unmarshal(raw, &v)
	typ = safeField(v.Error["type"], key)
	if c := safeField(v.Error["code"], key); c != "" {
		typ = c
	}
	return typ, safeField(v.Error["param"], key)
}

func upstreamFailure(res *http.Response, provider, key string) *http.Response {
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	status := res.StatusCode
	typ, param := describeError(raw, key)
	msg := fmt.Sprintf("接続先 %q がエラーを返しました(状態 %d)", provider, status)
	switch {
	case status/100 == 3:
		status, msg = 502, fmt.Sprintf("接続先 %q が別の場所への転送を求めました。安全のため追いません", provider)
	case status == 401 || status == 403:
		msg += "。API キーと権限を確認してください"
	case status == 429:
		msg += "。利用の上限に達しています"
	}
	if typ != "" {
		msg += " 種類: " + typ
	}
	if param != "" {
		msg += " 項目: " + param
	}
	if typ == "" {
		typ = "upstream_error"
	}
	out := reply(status, typ, msg, param)
	if v := res.Header.Get("Retry-After"); v != "" {
		if _, ok := retryAfter(v, time.Now()); ok {
			out.Header.Set("Retry-After", v)
		}
	}
	return out
}

// streamBody は上流の SSE を1行ずつ読み、OpenAI 形式の SSE にする。
type streamBody struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   func()
	src    io.ReadCloser
	br     *bufio.Reader
	meter  *meter
	idle   time.Duration
	model  string
	conv   *streamConverter // Anthropic だけ

	mu       sync.Mutex
	out      bytes.Buffer
	err      error
	usage    *Usage
	output   bool // 出力を受け取った
	finished bool // 正常な終わりの印を見た
	failed   bool // 流れの中のエラーを見た
}

func (s *streamBody) Read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.out.Len() == 0 && s.err == nil {
		t := time.AfterFunc(s.idle, func() { s.cancel(errTimeout) })
		line, err := s.br.ReadBytes('\n')
		t.Stop()
		if len(line) > 0 && (err == nil || err == io.EOF) {
			s.line(line)
		}
		if err == nil {
			continue
		}
		switch {
		case s.finished || s.failed:
			s.err = io.EOF
		case err == io.EOF && s.ctx.Err() == nil:
			s.err = io.ErrUnexpectedEOF
		default:
			s.err = netError(s.ctx, s.model, "応答が途中で切れました")
		}
		s.finish()
	}
	if s.out.Len() > 0 {
		return s.out.Read(p)
	}
	return 0, s.err
}

func (s *streamBody) line(line []byte) {
	data, isData := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:"))
	data = bytes.TrimPrefix(data, []byte(" "))
	if s.conv != nil {
		if isData {
			c := s.conv.event(data, s.meter.key)
			s.out.Write(c.out)
			s.output = s.output || c.output
			s.finished = s.finished || c.finished
			s.failed = s.failed || c.failed
			if c.usage != nil {
				s.usage = c.usage
			}
		}
		return
	}
	if isData {
		if string(data) == "[DONE]" {
			s.finished = true
		} else {
			var v struct {
				Usage   *wireUsage `json:"usage"`
				Error   any        `json:"error"`
				Choices []struct {
					Delta  map[string]any `json:"delta"`
					Finish *string        `json:"finish_reason"`
				} `json:"choices"`
			}
			if json.Unmarshal(data, &v) == nil {
				if v.Error != nil {
					s.failed = true
					typ, param := describeError(data, s.meter.key)
					fmt.Fprintf(&s.out, "data: %s\n", errorJSON(502, "upstream_error",
						strings.TrimSpace("クラウドの処理が途中で失敗しました "+typ), param))
					return
				}
				if v.Usage != nil {
					s.usage = v.Usage.usage()
				}
				for _, c := range v.Choices {
					for k, d := range c.Delta {
						if k != "role" && d != nil && d != "" {
							s.output = true
						}
					}
				}
			}
		}
	}
	s.out.Write(line) // 加工せずに渡す
}

// finish は費用を精算する。mu を持って呼ぶ。
func (s *streamBody) finish() {
	switch {
	case s.finished && !s.failed:
		s.meter.settle(s.usage)
	case s.failed && !s.output && s.usage == nil:
		s.meter.release()
	default: // 途中で切れた。実績が分からない分は見積もりで数える
		s.meter.settle(nil)
	}
	s.src.Close()
	s.done()
}

// Close は接続を切る。読み切る前に呼ぶと生成を取り消す。
func (s *streamBody) Close() error {
	s.cancel(context.Canceled)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = errors.New("閉じられた応答です")
		s.finish()
	}
	return nil
}
