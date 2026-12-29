package cloud

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCompare(t *testing.T) {
	var sent atomic.Int32
	g, _ := ledger(t, Limits{Monthly: 1_000_000})
	b := setup(t, OpenAI, Options{Ledger: g, Prices: testPrices("p")}, Model{MaxOutput: 100}, func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"content":"雲"}}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`)
	})
	if !b.Models()[0].Spec.Remote {
		t.Fatal("Remote")
	}
	now := time.Now()
	c := NewCompare(CompareConfig{App: "app", LocalModel: "l", CloudModel: "c", Total: 120, Estimate: b.Estimate,
		Now: func() time.Time { return now }})
	for _, id := range []string{"1", "2", "3"} {
		if !c.Add(id, []byte(`{"stream":true,"messages":[]}`)) {
			t.Fatal(id)
		}
	}
	if c.Add("4", []byte(`{}`)) {
		t.Fatal("件数")
	}
	exec := func(ctx context.Context, model string, body []byte) (*http.Response, error) {
		if model == "c" {
			return b.Do(ctx, model, "/v1/chat/completions", nil, body)
		}
		return reply(200, "", "", ""), nil
	}
	if err := c.Run(context.Background(), "1", true, exec); !errors.Is(err, ErrNotApproved) || sent.Load() != 0 {
		t.Fatal(err)
	}
	small := int64(1)
	if err := c.Approve(&small); err == nil {
		t.Fatal("残り不足")
	}
	if err := c.Approve(nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2", "3"} {
		if err := c.Run(context.Background(), id, true, exec); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Run(context.Background(), "1", true, exec); err == nil || sent.Load() != 3 {
		t.Fatal("二重送信")
	}
	r := c.Report()
	if r.Remaining != 117 || r.CloudCost == nil || r.CloudCost.Min != 150*117 || r.Items[0].Cloud.Content != "雲" {
		t.Fatalf("%+v", r)
	}
	now = now.Add(2 * time.Hour)
	if r = c.Report(); !r.Expired || r.Items[0].Cloud.Content != "" {
		t.Fatal("期限")
	}
}

func batchSetup(t *testing.T, kind Kind, l *Ledger, h http.HandlerFunc) (*Backend, *Batcher, BatchStore) {
	b := setup(t, kind, Options{Ledger: l, Prices: testPrices("p")}, Model{MaxOutput: 100}, h)
	s := &FileBatchStore{Path: filepath.Join(t.TempDir(), "batch.json")}
	return b, b.Batcher(s, BatchPolicy{Enabled: true, Apps: []string{"app"}}), s
}

func job(key string) BatchJob {
	body := []byte(`{"messages":[{"role":"user","content":"` + secretText + `"}],"stream":true}`)
	return BatchJob{Key: key, App: "app", Model: "c", Background: true, AllowExternal: true,
		Requests: []BatchRequest{{"a", body}, {"b", body}}}
}

func TestBatchAnthropic(t *testing.T) {
	var creates atomic.Int32
	var state atomic.Value
	state.Store("in_progress")
	g, _ := ledger(t, Limits{Monthly: 1_000_000})
	b, x, store := batchSetup(t, Anthropic, g, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/messages/batches":
			creates.Add(1)
			if strings.Contains(string(body), `"stream"`) || !strings.Contains(string(body), `"custom_id":"a"`) {
				t.Error(string(body))
			}
			io.WriteString(w, `{"id":"msgbatch_1"}`)
		case "POST /v1/messages/batches/msgbatch_1/cancel":
			state.Store("canceling")
			io.WriteString(w, `{}`)
		case "GET /v1/messages/batches/msgbatch_1":
			io.WriteString(w, `{"processing_status":"`+state.Load().(string)+`","request_counts":{"expired":1}}`)
		case "GET /v1/messages/batches/msgbatch_1/results":
			io.WriteString(w, `{"custom_id":"b","result":{"type":"expired"}}`+"\n"+
				`{"custom_id":"a","result":{"type":"succeeded","message":{"type":"message","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":20}}}}`+"\n")
		default:
			t.Error(r.URL.Path)
		}
	})
	ctx := context.Background()
	for _, j := range []BatchJob{{}, {Key: "k", App: "app", Model: "c", AllowExternal: true}, {Key: "k", App: "other", Model: "c", Background: true, AllowExternal: true}} {
		if _, err := x.Submit(ctx, j); !errors.Is(err, ErrNotAllowed) {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"k", "k", "same-content"} {
		if r, err := x.Submit(ctx, job(key)); err != nil || r.RemoteID != "msgbatch_1" {
			t.Fatal(err)
		}
	}
	if creates.Load() != 1 {
		t.Fatal("二重送信")
	}
	if _, err := x.Results(ctx, "k"); err == nil {
		t.Fatal("未完了")
	}
	if err := x.Cancel(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	state.Store("ended")
	// 再起動: 同じ保存先から続ける。
	x = b.Batcher(store, BatchPolicy{})
	for range 2 {
		res, err := x.Results(ctx, "k")
		if err != nil || len(res) != 2 || res[0].Status != "succeeded" || res[1].Status != "expired" || *res[1].Cost != 0 {
			t.Fatal(res, err)
		}
		// (100*1 + 20*5) / 2
		if all, _, _ := g.Spent("app"); all != 100 || *res[0].Cost != 100 {
			t.Fatal(all)
		}
	}
	if err := x.Discard("k"); err != nil {
		t.Fatal(err)
	}

	// 取り消した分は、終わった後に精算して片付ける
	state.Store("in_progress")
	x = b.Batcher(store, BatchPolicy{Enabled: true, Apps: []string{"app"}})
	if _, err := x.Submit(ctx, job("k2")); err != nil {
		t.Fatal(err)
	}
	if err := x.Cancel(ctx, "k2"); err != nil {
		t.Fatal(err)
	}
	x.Sweep(ctx)
	if list, _ := store.List(); len(list) != 1 {
		t.Fatal("終わる前に消した", list)
	}
	state.Store("ended")
	x.Sweep(ctx)
	if list, _ := store.List(); len(list) != 0 {
		t.Fatal("片付かない", list)
	}
	if all, _, _ := g.Spent("app"); all != 200 {
		t.Fatal("精算", all)
	}
}

func TestLedgerCurrencyChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.jsonl")
	g, err := OpenLedger(path, "USD", Limits{Monthly: 100e6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := g.Reserve("app", "", 5e6, true)
	g.Settle(id, 5e6)
	g.Close()
	if g, err = OpenLedger(path, "JPY", Limits{Monthly: 10000e6}, nil); err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if all, _, unknown := g.Spent(""); all != 0 || unknown != 1 {
		t.Fatal("別の通貨を足した", all, unknown)
	}
}

func TestBatchOpenAIAndUncertain(t *testing.T) {
	var fail atomic.Int32
	var creates atomic.Int32
	_, x, _ := batchSetup(t, OpenAI, nil, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/files":
			if !strings.Contains(string(body), `"url":"/v1/chat/completions"`) {
				t.Error(string(body))
			}
			io.WriteString(w, `{"id":"file-in"}`)
		case "/batches":
			creates.Add(1)
			if s := int(fail.Load()); s != 0 {
				w.WriteHeader(s)
				return
			}
			io.WriteString(w, `{"id":"batch_1"}`)
		case "/batches/batch_1":
			io.WriteString(w, `{"status":"expired","output_file_id":"file-out"}`)
		case "/files/file-out/content":
			io.WriteString(w, `{"custom_id":"a","response":{"status_code":200,"body":{"usage":{"prompt_tokens":100,"completion_tokens":20}}}}`+"\n")
		}
	})
	ctx := context.Background()
	fail.Store(400)
	if _, err := x.Submit(ctx, job("k")); err == nil || errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	fail.Store(500)
	for range 2 {
		if _, err := x.Submit(ctx, job("k")); !errors.Is(err, ErrUncertain) {
			t.Fatal(err)
		}
	}
	if creates.Load() != 2 {
		t.Fatal(creates.Load())
	}
	if err := x.Discard("k"); err != nil {
		t.Fatal(err)
	}
	fail.Store(0)
	if _, err := x.Submit(ctx, job("k")); err != nil {
		t.Fatal(err)
	}
	res, err := x.Results(ctx, "k")
	if err != nil || res[0].Status != "succeeded" || *res[0].Cost != 100 || res[1].Status != "expired" {
		t.Fatal(res, err)
	}
}
