package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

var errTruncated = errors.New("モデルの応答が途中で切れました")

// captured は丸ごと受け取った上流の応答。
type captured struct {
	status int
	header http.Header
	body   []byte
}

func (c captured) write(w http.ResponseWriter) {
	copyHeader(w.Header(), c.header)
	w.Header().Set("Content-Length", strconv.Itoa(len(c.body)))
	w.WriteHeader(c.status)
	w.Write(c.body)
}

// copyHeader は上流のヘッダーを写す。llama-server の CORS 許可は引き継がない。
func copyHeader(dst, src http.Header) {
	for k, v := range src {
		switch {
		case strings.HasPrefix(k, "Access-Control-"):
		case k == "Content-Length", k == "Connection", k == "Keep-Alive", k == "Transfer-Encoding", k == "X-Orca-Warning":
		default:
			dst[k] = v
		}
	}
}

// upstreamError は llama-server が返したエラー。
type upstreamError struct{ captured }

func (e *upstreamError) message() string {
	var v struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(e.body, &v) == nil && v.Error != nil {
		var o struct {
			Message string `json:"message"`
		}
		var s string
		if json.Unmarshal(v.Error, &o) == nil && o.Message != "" {
			return o.Message
		}
		if json.Unmarshal(v.Error, &s) == nil && s != "" {
			return s
		}
	}
	return "モデルがエラーを返しました(状態 " + strconv.Itoa(e.status) + ")"
}

func (e *upstreamError) Error() string { return e.message() }

// do は上流へ送る。200以外は本文ごと upstreamError にする。
func do(ctx context.Context, be core.Backend, model, path string, body []byte) (*http.Response, error) {
	h := http.Header{"Content-Type": {"application/json"}}
	res, err := be.Do(ctx, model, path, h, body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return nil, &upstreamError{captured{res.StatusCode, res.Header, b}}
	}
	return res, nil
}

// stats は上流の usage と timings。流れの中では後から来た値で上書きする。
type stats struct {
	Usage *struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
	} `json:"usage"`
	Timings *struct {
		CacheN      int     `json:"cache_n"`
		PromptN     int     `json:"prompt_n"`
		PromptMS    float64 `json:"prompt_ms"`
		PredictedN  int     `json:"predicted_n"`
		PredictedMS float64 `json:"predicted_ms"`
	} `json:"timings"`
}

func (s *stats) merge(o stats) {
	if o.Usage != nil {
		s.Usage = o.Usage
	}
	if o.Timings != nil {
		s.Timings = o.Timings
	}
}

func ms(v float64) time.Duration { return time.Duration(v * float64(time.Millisecond)) }

func (s stats) promptTokens() int {
	if s.Usage != nil {
		return s.Usage.Prompt
	}
	if s.Timings != nil {
		return s.Timings.PromptN + s.Timings.CacheN
	}
	return 0
}

func (s stats) outputTokens() int {
	if s.Usage != nil {
		return s.Usage.Completion
	}
	if s.Timings != nil {
		return s.Timings.PredictedN
	}
	return 0
}

func (s stats) result() sched.Result {
	r := sched.Result{State: sched.Done, PromptTokens: s.promptTokens(), OutputTokens: s.outputTokens()}
	if t := s.Timings; t != nil {
		r.GenerateTime = ms(t.PredictedMS)
		// キャッシュが効くと処理したのは一部だけで、全入力数と時間が対応しない。
		// 速度の学習を狂わせないよう、その場合は時間を渡さない。
		if t.CacheN == 0 {
			r.PrefillTime = ms(t.PromptMS)
		}
	}
	return r
}

// events は SSE を1件ずつ渡す。行単位で読むので、文字の途中で切れない。
// data は data: 行の中身(なければ空)。raw は空行を含む元のバイト列。
func events(r io.Reader, fn func(raw, data []byte) error) error {
	br := bufio.NewReader(r)
	var raw, data []byte
	for {
		line, err := br.ReadBytes('\n')
		raw = append(raw, line...)
		trim := bytes.TrimRight(line, "\r\n")
		if v, ok := bytes.CutPrefix(trim, []byte("data:")); ok {
			data = append(data, bytes.TrimPrefix(v, []byte(" "))...)
		} else if v, ok := bytes.CutPrefix(trim, []byte("error:")); ok {
			// llama-server の古い形のエラー行
			data = append(data, `{"error":`...)
			data = append(append(data, bytes.TrimSpace(v)...), '}')
		}
		if (len(line) > 0 && len(trim) == 0) || (err != nil && len(raw) > 0) {
			if e := fn(raw, data); e != nil {
				return e
			}
			raw, data = nil, nil
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// streamError は流れの中のエラーを upstreamError にする。
func streamError(data []byte) error {
	var v struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &v) != nil || v.Error == nil || string(v.Error) == "null" {
		return nil
	}
	var o struct {
		Code int `json:"code"`
	}
	json.Unmarshal(v.Error, &o)
	status := http.StatusBadGateway
	if o.Code >= 400 && o.Code < 600 {
		status = o.Code
	}
	h := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	return &upstreamError{captured{status, h, append([]byte(nil), data...)}}
}

// fetch は応答を丸ごと受け取る。
func fetch(ctx context.Context, be core.Backend, model, path string, body []byte) (captured, sched.Result, error) {
	res, err := do(ctx, be, model, path, body)
	if err != nil {
		return captured{}, sched.Result{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return captured{}, sched.Result{}, &core.EngineError{Model: model, Reason: errTruncated.Error(), Err: err}
	}
	var st stats
	json.Unmarshal(b, &st)
	return captured{res.StatusCode, res.Header, b}, st.result(), nil
}
