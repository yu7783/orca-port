package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 偽サーバー: 要約の依頼には本文の抜き書きを、質問には「分かりません」を返す。
func TestRunAgainstFakeServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		answer := "分かりません"
		if strings.Contains(req.Messages[0].Content, "記録係") {
			s := []rune(req.Messages[1].Content)
			answer = "<think>x</think>" + string(s[:min(len(s), 200)])
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, answer)
	}))
	defer srv.Close()
	var out strings.Builder
	res, err := run(context.Background(), options{URL: srv.URL + "/v1", Model: "fake", Seed: 3, Convs: 2, Turns: 40,
		Context: 6000, Reserve: 500, NC: 1500, Timeout: 5 * time.Second}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if testing.Verbose() {
		io.WriteString(os.Stdout, out.String())
	}
	for _, m := range modes {
		r := res[m]
		if r.total != 20 || r.right != 4 || r.errors != 0 || r.overflow != 0 {
			t.Errorf("%s: %+v", m, *r)
		}
	}
	if res[modeRPAC].tokens >= res[modeRaw].tokens || res[modeSearch].tokens <= res[modeRPAC].tokens {
		t.Errorf("送信量が想定外: raw=%d rpac=%d search=%d", res[modeRaw].tokens, res[modeRPAC].tokens, res[modeSearch].tokens)
	}
}

func TestGenerateAndScore(t *testing.T) {
	a := generate(1, 40)
	if !reflect.DeepEqual(a, generate(1, 40)) {
		t.Fatal("同じ種で結果が違う")
	}
	all := ""
	for _, m := range a.History {
		all += string(m)
	}
	for _, q := range a.Questions {
		for _, e := range q.Expect {
			if !strings.Contains(all, e) {
				t.Errorf("答えが会話にない: %s", e)
			}
		}
	}
	q := question{Kind: kindChanged, Expect: []string{"90秒"}, Old: "45秒"}
	if !correct(q, "９０秒です") || correct(q, "45秒か90秒です") || !correct(q, "45秒から90秒に変更されました") || correct(q, "45秒") {
		t.Error("変更の採点")
	}
	if correct(q, "90秒への変更がありますが、分かりません") {
		t.Error("分からないと答えたのに正解にした")
	}
	if !correct(question{Kind: kindUnknown}, "分かりません。") || correct(question{Kind: kindUnknown}, "5000円です") {
		t.Error("不明の採点")
	}
}
