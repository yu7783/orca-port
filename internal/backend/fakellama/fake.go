// Package fakellama はテスト専用の偽 llama-server。本体からは import しない。
//
// テスト実行ファイル自身を子として起動し、Main を呼んで使う。
package fakellama

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Status は /status の返り値。
type Status struct {
	PID          int      `json:"pid"`
	Args         []string `json:"args"`
	LlamaEnv     []string `json:"llamaEnv"`
	Active       int64    `json:"active"`       // 生成中の数
	Disconnected int64    `json:"disconnected"` // 切断で生成を止めた数
}

// Main は終了コードを返さず、サーバーとして動き続ける。
//
// --fake-exit=文        起動に失敗する
// --fake-health-delay=時間  /health が 503 を返す時間
// --fake-crash-after=時間   起動後に落ちる
func Main(args []string) {
	opts := map[string]string{}
	port := ""
	for i, a := range args {
		if a == "--port" && i+1 < len(args) {
			port = args[i+1]
		}
		if k, v, ok := strings.Cut(a, "="); ok {
			opts[k] = v
		}
	}
	dur := func(k string) time.Duration { d, _ := time.ParseDuration(opts[k]); return d }
	fmt.Println("fake llama-server starting")
	if msg, ok := opts["--fake-exit"]; ok {
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(3)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bind failed:", err)
		os.Exit(1)
	}
	if d := dur("--fake-crash-after"); d > 0 {
		time.AfterFunc(d, func() {
			fmt.Fprintln(os.Stderr, "fake crash")
			os.Exit(2)
		})
	}
	ready := time.Now().Add(dur("--fake-health-delay"))
	var active, disconnected atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if time.Now().Before(ready) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		st := Status{PID: os.Getpid(), Args: args, Active: active.Load(), Disconnected: disconnected.Load()}
		for _, e := range os.Environ() {
			if strings.HasPrefix(strings.ToUpper(e), "LLAMA_") {
				st.LlamaEnv = append(st.LlamaEnv, e)
			}
		}
		json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("/crash", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(os.Stderr, "fake crash")
		os.Exit(2)
	})
	// 本文: {"stream":bool,"n":個数,"delayMs":開始までの時間,"intervalMs":間隔,"crashAt":何個目で落ちるか}
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Stream                          bool
			N, DelayMs, IntervalMs, CrashAt int
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		active.Add(1)
		defer active.Add(-1)
		wait := func(ms int) bool {
			select {
			case <-r.Context().Done():
				disconnected.Add(1)
				return false
			case <-time.After(time.Duration(ms) * time.Millisecond):
				return true
			}
		}
		if !wait(q.DelayMs) {
			return
		}
		w.Header().Set("X-Fake", "yes")
		if !q.Stream {
			fmt.Fprintf(w, `{"text":%q}`, strings.Repeat("x", q.N))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for i := range q.N {
			if q.CrashAt > 0 && i == q.CrashAt {
				os.Exit(2)
			}
			fmt.Fprint(w, "data: "+strconv.Itoa(i)+"\n\n")
			f.Flush()
			if !wait(q.IntervalMs) {
				return
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	// 本物と同じく、/health 以外は鍵を求める
	key := os.Getenv("LLAMA_API_KEY")
	http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.URL.Path != "/health" && r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, `{"error":{"code":401,"message":"Invalid API Key","type":"authentication_error"}}`, http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}
