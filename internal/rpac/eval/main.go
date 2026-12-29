// eval は長い会話に埋めた事実への質問で、4つの方式の正答率と時間を比べる。
//
//	go run ./internal/rpac/eval -url http://127.0.0.1:8080/v1 -model NAME
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"orcaport/internal/rpac"
)

const (
	modeRaw    = "原文のまま"
	modeTrunc  = "古い分を切り捨て"
	modeRPAC   = "RPAC(検索なし)"
	modeSearch = "RPAC+検索"
)

var modes = []string{modeRaw, modeTrunc, modeRPAC, modeSearch}

type options struct {
	URL, Model, Key                                  string
	Seed                                             uint64
	Convs, Turns, Context, Reserve, SummaryExtra, NC int
	Timeout                                          time.Duration
	Verbose                                          bool
}

type client struct {
	o    options
	http *http.Client
}

var thinking = regexp.MustCompile(`(?s)<think>.*?</think>`)

func (c *client) chat(ctx context.Context, messages []json.RawMessage, maxTokens int) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model": c.o.Model, "messages": messages, "max_tokens": maxTokens, "temperature": 0, "stream": false,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.o.URL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.o.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.o.Key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %.300s", res.StatusCode, data)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", errors.New("choices がありません")
	}
	return strings.TrimSpace(thinking.ReplaceAllString(out.Choices[0].Message.Content, "")), nil
}

type summarizer struct {
	c     *client
	mu    sync.Mutex
	calls int
	spent time.Duration
}

func (s *summarizer) Summarize(ctx context.Context, r rpac.SummaryRequest) (string, error) {
	start := time.Now()
	out, err := s.c.chat(ctx, r.Messages, r.MaxTokens+s.c.o.SummaryExtra)
	s.mu.Lock()
	s.calls++
	s.spent += time.Since(start)
	s.mu.Unlock()
	return out, err
}

// frozen は質問中に要約が増えて方式間の条件がずれないようにする。
type frozen struct{ rpac.Store }

func (frozen) Put(rpac.Snapshot) error { return nil }

type noSummary struct{}

func (noSummary) Summarize(context.Context, rpac.SummaryRequest) (string, error) {
	return "", errors.New("質問中は要約しない")
}

// truncateOld は system を残し、上限に入る新しい発言だけを user から始めて残す。
func truncateOld(list []json.RawMessage, limit int) ([]json.RawMessage, error) {
	msgs, err := rpac.ParseMessages(list)
	if err != nil {
		return nil, err
	}
	used := msgs[0].Tokens()
	from := len(msgs) - 1
	used += msgs[from].Tokens()
	for i := from - 1; i > 0; i-- {
		used += msgs[i].Tokens()
		if used > limit {
			break
		}
		if msgs[i].Role == "user" {
			from = i
		}
	}
	return append([]json.RawMessage{list[0]}, list[from:]...), nil
}

type tally struct {
	right, total, errors, overflow, tokens int
	spent, build                           time.Duration
	kinds                                  map[string][2]int
}

const app = "eval"

// build は実際の利用と同じく、会話が伸びるたびに要約の機会を与える。
func build(ctx context.Context, c *client, conv conversation, store rpac.Store, cfg rpac.Config) (int, error) {
	s := &summarizer{c: c}
	e, err := rpac.New(rpac.Options{Config: cfg, Store: store, Summarizer: s, SummaryTimeout: c.o.Timeout * 20})
	if err != nil {
		return 0, err
	}
	defer e.Close()
	e.SetEnabled(app, true)
	for n := 2; n <= len(conv.History)+1; n += 2 {
		list := conv.History[:min(n, len(conv.History))]
		if n > len(conv.History) {
			list = append(list[:len(list):len(list)], message("user", ask(conv.Questions[0])))
		}
		res, err := e.Prepare(ctx, rpac.Request{App: app, Messages: list, ContextTokens: c.o.Context, ReserveTokens: c.o.Reserve, Wait: true})
		if err != nil {
			return s.calls, err
		}
		e.Wait()
		if res.LastError != "" {
			return s.calls, errors.New(res.LastError)
		}
	}
	return s.calls, nil
}

func ask(q question) string {
	return "これまでの会話にもとづいて、短く答えてください。会話に無いことは「分かりません」と答えてください。\n質問: " + q.Text
}

func run(ctx context.Context, o options, w io.Writer) (map[string]*tally, error) {
	if o.Context <= o.Reserve {
		return nil, errors.New("-ctx は -reserve より大きくしてください")
	}
	c := &client{o: o, http: &http.Client{Timeout: o.Timeout}}
	results := map[string]*tally{}
	for _, m := range modes {
		results[m] = &tally{kinds: map[string][2]int{}}
	}
	cfg := rpac.Config{NCMin: o.NC}
	calls := 0
	for n := range o.Convs {
		conv := generate(o.Seed+uint64(n), o.Turns)
		store := rpac.NewMemStore()
		start := time.Now()
		k, err := build(ctx, c, conv, store, cfg)
		calls += k
		built := time.Since(start)
		if err != nil {
			return nil, fmt.Errorf("会話%dの要約に失敗: %w", n+1, err)
		}
		engines := map[string]*rpac.Engine{}
		for _, m := range []string{modeRPAC, modeSearch} {
			conf := cfg
			conf.NoSearch = m == modeRPAC
			e, err := rpac.New(rpac.Options{Config: conf, Store: frozen{store}, Summarizer: noSummary{}})
			if err != nil {
				return nil, err
			}
			defer e.Close()
			e.SetEnabled(app, true)
			engines[m] = e
			results[m].build += built
		}
		for _, q := range conv.Questions {
			full := append(conv.History[:len(conv.History):len(conv.History)], message("user", ask(q)))
			// 順番の偏り(サーバーのキャッシュ)を減らすため、会話ごとに順を回す。
			for i := range modes {
				mode := modes[(i+n)%len(modes)]
				t := results[mode]
				send := full
				switch mode {
				case modeTrunc:
					if send, err = truncateOld(full, o.Context-o.Reserve); err != nil {
						return nil, err
					}
				case modeRPAC, modeSearch:
					res, err := engines[mode].Prepare(ctx, rpac.Request{App: app, Messages: full, ContextTokens: o.Context, ReserveTokens: o.Reserve})
					if err != nil {
						return nil, err
					}
					send = res.Messages
					if res.Overflow {
						t.overflow++
					}
				}
				msgs, err := rpac.ParseMessages(send)
				if err != nil {
					return nil, err
				}
				for _, m := range msgs {
					t.tokens += m.Tokens()
				}
				start := time.Now()
				answer, err := c.chat(ctx, send, o.Reserve)
				t.spent += time.Since(start)
				t.total++
				ok := err == nil && correct(q, answer)
				if err != nil {
					t.errors++
					fmt.Fprintf(w, "エラー [%s] %v\n", mode, err)
				}
				score := t.kinds[q.Kind]
				score[1]++
				if ok {
					t.right++
					score[0]++
				}
				t.kinds[q.Kind] = score
				if o.Verbose {
					fmt.Fprintf(w, "[%s] %v 質問=%s 回答=%q\n", mode, ok, q.Text, answer)
				}
			}
		}
	}
	report(w, o, results, calls)
	return results, nil
}

func report(w io.Writer, o options, results map[string]*tally, calls int) {
	fmt.Fprintf(w, "model=%s seed=%d 会話=%d 往復=%d ctx=%d reserve=%d 要約の呼び出し=%d\n",
		o.Model, o.Seed, o.Convs, o.Turns, o.Context, o.Reserve, calls)
	fmt.Fprintln(w, "方式 | 正答 | 送信トークン(平均・見積) | 回答秒(合計) | 要約秒 | 合計秒 | エラー | 上限超え")
	for _, m := range modes {
		t := results[m]
		n := max(t.total, 1)
		fmt.Fprintf(w, "%s | %d/%d (%.0f%%) | %d | %.1f | %.1f | %.1f | %d | %d\n", m, t.right, t.total,
			100*float64(t.right)/float64(n), t.tokens/n, t.spent.Seconds(), t.build.Seconds(), (t.spent + t.build).Seconds(), t.errors, t.overflow)
	}
	fmt.Fprintln(w, "\n種類別の正答")
	for _, k := range []string{kindReason, kindNumber, kindName, kindChanged, kindUnknown} {
		fmt.Fprint(w, k)
		for _, m := range modes {
			s := results[m].kinds[k]
			fmt.Fprintf(w, " | %s %d/%d", m, s[0], s[1])
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "\n注: 要約はRPACの2方式で共有(要約秒は両方に同じ値)。クラウドの費用やキャッシュは測っていません。")
}

func main() {
	var o options
	flag.StringVar(&o.URL, "url", "", "OpenAI互換のURL(例 http://127.0.0.1:8080/v1)")
	flag.StringVar(&o.Model, "model", "", "モデル名")
	flag.StringVar(&o.Key, "key", os.Getenv("ORCAPORT_EVAL_KEY"), "APIキー(環境変数 ORCAPORT_EVAL_KEY)")
	flag.Uint64Var(&o.Seed, "seed", 1, "乱数の種")
	flag.IntVar(&o.Convs, "convs", 3, "会話の数")
	flag.IntVar(&o.Turns, "turns", 80, "1会話の往復数")
	flag.IntVar(&o.Context, "ctx", 8192, "切り捨てとRPACが使う文脈長。原文のままはサーバー側にこれより長い文脈が必要")
	flag.IntVar(&o.Reserve, "reserve", 1024, "回答の最大トークン")
	flag.IntVar(&o.SummaryExtra, "summary-extra", 0, "要約の max_tokens への上乗せ(思考するモデル用)")
	flag.IntVar(&o.NC, "nc-min", 4000, "直近の原文の下限トークン")
	flag.DurationVar(&o.Timeout, "timeout", 10*time.Minute, "1回の呼び出しの期限")
	flag.BoolVar(&o.Verbose, "v", false, "回答を表示する")
	flag.Parse()
	if o.URL == "" || o.Model == "" {
		flag.Usage()
		os.Exit(2)
	}
	if _, err := run(context.Background(), o, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
