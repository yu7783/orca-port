package cloud

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"orcaport/internal/secret"
)

// 割引の一括処理(Anthropic Message Batches と OpenAI Batch)。どちらも通常の半額。

// BatchPolicy はどの仕事を一括処理に回してよいか。ゼロ値は何も回さない。
type BatchPolicy struct {
	Enabled bool     `json:"enabled,omitempty"`
	Apps    []string `json:"apps,omitempty"` // 許可するアプリ
}

// BatchRequest は1件。Body は chat/completions の形式。
type BatchRequest struct {
	ID   string // 英数字と _ - で64文字まで
	Body []byte
}

// BatchJob はまとめて送る仕事。
type BatchJob struct {
	Key           string // 呼び出し側が決める一意な名前。同じ Key は二度送らない
	App, Bundle   string
	Model         string
	Background    bool // 裏方の仕事だけ受け付ける
	AllowExternal bool
	Requests      []BatchRequest
}

// BatchState は一括処理の状態。
type BatchState string

const (
	BatchSubmitting BatchState = "submitting" // 送ったか分からない。自動では送り直さない
	BatchRunning    BatchState = "running"
	BatchCanceling  BatchState = "canceling"
	BatchEnded      BatchState = "ended"   // 結果を取れる
	BatchFetched    BatchState = "fetched" // 精算済み
)

// BatchItem は1件の予約。
type BatchItem struct {
	ID          string `json:"id"`
	Reservation string `json:"reservation,omitempty"`
	Estimate    int64  `json:"estimate,omitempty"`
	Priced      bool   `json:"priced,omitempty"`
}

// BatchRecord は再起動後も続けるための識別子。本文は含めない。
type BatchRecord struct {
	Key      string      `json:"key"`
	Provider string      `json:"provider"`
	Model    string      `json:"model"`
	App      string      `json:"app"`
	Bundle   string      `json:"bundle,omitempty"`
	RemoteID string      `json:"remoteId,omitempty"`
	State    BatchState  `json:"state"`
	Expired  bool        `json:"expired,omitempty"`
	Items    []BatchItem `json:"items"`
	Created  time.Time   `json:"created"`
	Digest   string      `json:"digest"`
}

// BatchStore は BatchRecord の保存先。
type BatchStore interface {
	Put(BatchRecord) error
	Delete(key string) error
	List() ([]BatchRecord, error)
}

// FileBatchStore は1つの JSON ファイルに保存する。
type FileBatchStore struct {
	mu   sync.Mutex
	Path string
}

func (s *FileBatchStore) load() (map[string]BatchRecord, error) {
	m := map[string]BatchRecord{}
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

func (s *FileBatchStore) change(f func(map[string]BatchRecord)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return err
	}
	f(m)
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return secret.WriteFile(s.Path, b)
}

func (s *FileBatchStore) Put(r BatchRecord) error {
	return s.change(func(m map[string]BatchRecord) { m[r.Key] = r })
}

func (s *FileBatchStore) Delete(key string) error {
	return s.change(func(m map[string]BatchRecord) { delete(m, key) })
}

func (s *FileBatchStore) List() ([]BatchRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	var out []BatchRecord
	for _, r := range m {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b BatchRecord) int { return strings.Compare(a.Key, b.Key) })
	return out, err
}

// BatchResult は1件の結果。
type BatchResult struct {
	ID     string
	Status string // succeeded / errored / canceled / expired
	Body   []byte // 成功時は chat.completion の形式
	Cost   *int64 // nil は不明
}

var (
	ErrUncertain  = errors.New("前回の送信が届いたか分からないため、送り直しません。提供元の画面で確かめてから Discard してください")
	ErrNotAllowed = errors.New("一括処理に回せるのは、許可された裏方の仕事だけです")
	ErrNoBatch    = errors.New("その一括処理はありません")
)

// Batcher は一括処理の受付。同じ BatchStore は1つの Batcher で使う。
type Batcher struct {
	mu     sync.Mutex
	b      *Backend
	store  BatchStore
	policy BatchPolicy

	policyMu sync.Mutex
}

// SetPolicy は一括処理に回してよい条件を入れ替える。
func (x *Batcher) SetPolicy(p BatchPolicy) {
	x.policyMu.Lock()
	defer x.policyMu.Unlock()
	x.policy = p
}

func (x *Batcher) allowed(app string) bool {
	x.policyMu.Lock()
	defer x.policyMu.Unlock()
	return x.policy.Enabled && slices.Contains(x.policy.Apps, app)
}

// Batcher は一括処理の受付を作る。
func (b *Backend) Batcher(store BatchStore, policy BatchPolicy) *Batcher {
	return &Batcher{b: b, store: store, policy: policy}
}

var customID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (x *Batcher) find(key string) (BatchRecord, bool, error) {
	list, err := x.store.List()
	if err != nil {
		return BatchRecord{}, false, errors.New("一括処理の記録を読めません")
	}
	for _, r := range list {
		if r.Key == key {
			return r, true, nil
		}
	}
	return BatchRecord{}, false, nil
}

// Submit は送る。同じ Key が送信済みなら、送らずにその記録を返す。
func (x *Batcher) Submit(ctx context.Context, job BatchJob) (BatchRecord, error) {
	var none BatchRecord
	b := x.b
	if !job.Background || !job.AllowExternal || !x.allowed(job.App) {
		return none, ErrNotAllowed
	}
	m, ok := b.models[job.Model]
	if !ok {
		return none, errors.New("そのクラウドのモデルは登録されていません")
	}
	p := b.providers[m.Provider]
	if p.Kind != Anthropic && p.Kind != OpenAI {
		return none, errors.New("一括処理は Anthropic と OpenAI だけに対応します")
	}
	if job.Key == "" || len(job.Key) > 128 || len(job.Requests) == 0 || len(job.Requests) > 50000 {
		return none, errors.New("Key か件数が不正です")
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q", job.Model)
	for _, r := range job.Requests {
		fmt.Fprintf(h, "%q%q", r.ID, r.Body)
	}
	digest := fmt.Sprintf("%x", h.Sum(nil))

	x.mu.Lock()
	defer x.mu.Unlock()
	list, err := x.store.List()
	if err != nil {
		return none, errors.New("一括処理の記録を読めません")
	}
	for _, r := range list {
		if r.Key == job.Key || r.Digest == digest && r.App == job.App {
			if r.State == BatchSubmitting {
				return r, ErrUncertain
			}
			return r, nil
		}
	}

	rec := BatchRecord{Key: job.Key, Provider: p.Name, Model: m.Name, App: job.App, Bundle: job.Bundle,
		State: BatchSubmitting, Created: b.opt.Now(), Digest: digest}
	price, priced := b.opt.Prices.Lookup(p.Provider, m.Upstream, b.opt.Now())
	capped := b.opt.Ledger != nil && b.opt.Ledger.HasLimit(job.App)
	if b.opt.Ledger != nil {
		priced = priced && price.Currency == b.opt.Ledger.Currency()
	}
	seen := map[string]bool{}
	bodies := make([][]byte, len(job.Requests))
	for i, r := range job.Requests {
		if !customID.MatchString(r.ID) || seen[r.ID] {
			return none, fmt.Errorf("%d件目の ID が不正か重複しています", i+1)
		}
		seen[r.ID] = true
		f, err := parseObject(r.Body)
		if err != nil {
			return none, fmt.Errorf("%d件目の本文が不正です", i+1)
		}
		f.del("stream")
		f.del("stream_options")
		var out []byte
		var maxOut int
		if p.Kind == Anthropic {
			out, maxOut, _, err = toAnthropic(f, m)
		} else {
			if k := unpriced(f); capped && k != "" {
				return none, &LimitError{k + " は追加料金が見積もれません"}
			}
			out, maxOut, _, err = toCompatible(f, m, p.Provider, false, capped)
		}
		if err != nil {
			return none, fmt.Errorf("%d件目: %w", i+1, err)
		}
		bodies[i] = out
		it := BatchItem{ID: r.ID, Priced: priced}
		if priced {
			it.Estimate = (price.estimate(estimateTokens(r.Body), maxOut) + 1) / 2
		}
		rec.Items = append(rec.Items, it)
	}
	release := func() {
		for _, it := range rec.Items {
			if it.Reservation != "" {
				b.opt.Ledger.Release(it.Reservation)
			}
		}
	}
	if b.opt.Ledger != nil {
		for i := range rec.Items {
			id, err := b.opt.Ledger.Reserve(job.App, job.Bundle, rec.Items[i].Estimate, priced)
			if err != nil {
				release()
				return none, err
			}
			rec.Items[i].Reservation = id
		}
	}
	// 送る前に記録する。途中で落ちても二重には送らない。
	if err := x.store.Put(rec); err != nil {
		release()
		return none, errors.New("一括処理の記録を保存できないため、送りません")
	}
	id, sure, err := x.create(ctx, p, rec, bodies)
	if err != nil {
		if sure { // 作られていないと分かる失敗だけ、記録と予約を消す
			release()
			x.store.Delete(rec.Key)
			return none, err
		}
		return rec, fmt.Errorf("%w(%v)", ErrUncertain, err)
	}
	rec.RemoteID, rec.State = id, BatchRunning
	if err := x.store.Put(rec); err != nil {
		return rec, errors.New("送りましたが、識別子を保存できません: " + id)
	}
	return rec, nil
}

// create は作成する。sure=true は「作られていない」と言える失敗。
func (x *Batcher) create(ctx context.Context, p target, rec BatchRecord, bodies [][]byte) (id string, sure bool, err error) {
	var url string
	var body []byte
	if p.Kind == Anthropic {
		var reqs []msg
		for i, it := range rec.Items {
			reqs = append(reqs, msg{"custom_id": it.ID, "params": json.RawMessage(bodies[i])})
		}
		url, body = p.url+"/batches", marshal(msg{"requests": reqs})
	} else {
		base := strings.TrimSuffix(p.url, "/chat/completions")
		var file bytes.Buffer
		w := multipart.NewWriter(&file)
		w.WriteField("purpose", "batch")
		part, _ := w.CreateFormFile("file", "batch.jsonl")
		for i, it := range rec.Items {
			var line bytes.Buffer
			if err := json.Compact(&line, bodies[i]); err != nil {
				return "", true, errors.New("本文が不正です")
			}
			part.Write(marshal(msg{"custom_id": it.ID, "method": "POST", "url": "/v1/chat/completions", "body": json.RawMessage(line.Bytes())}))
			part.Write([]byte("\n"))
		}
		w.Close()
		// ファイルを置くだけでは実行されないので、ここまでの失敗は確実に未送信。
		fid, _, err := x.post(ctx, p, base+"/files", w.FormDataContentType(), file.Bytes())
		if err != nil {
			return "", true, err
		}
		url = base + "/batches"
		body = marshal(msg{"input_file_id": fid, "endpoint": "/v1/chat/completions", "completion_window": "24h",
			"metadata": msg{"orca_key": rec.Key}})
	}
	return x.post(ctx, p, url, "application/json", body)
}

func (x *Batcher) post(ctx context.Context, p target, url, ct string, body []byte) (string, bool, error) {
	status, raw, err := x.b.api(ctx, p, http.MethodPost, url, ct, body)
	if err != nil {
		return "", errors.Is(err, errNoKey), err
	}
	var v struct {
		ID string `json:"id"`
	}
	if status != 200 {
		return "", status >= 400 && status < 500 && status != 408 && status != 409,
			fmt.Errorf("接続先 %q が作成を受け付けませんでした(状態 %d)", p.Name, status)
	}
	if json.Unmarshal(raw, &v) != nil || !safeToken.MatchString(v.ID) {
		return "", false, errors.New("作成の応答を読み取れません")
	}
	return v.ID, false, nil
}

type remoteBatch struct {
	Processing string `json:"processing_status"` // Anthropic
	Status     string `json:"status"`            // OpenAI
	Output     string `json:"output_file_id"`
	Errors     string `json:"error_file_id"`
	Counts     struct {
		Expired int `json:"expired"`
	} `json:"request_counts"`
}

func (x *Batcher) load(key string) (BatchRecord, target, error) {
	rec, ok, err := x.find(key)
	if err != nil {
		return rec, target{}, err
	}
	if !ok {
		return rec, target{}, ErrNoBatch
	}
	p, ok := x.b.providers[rec.Provider]
	if !ok {
		return rec, p, errors.New("記録の接続先が設定にありません")
	}
	if rec.State == BatchSubmitting {
		return rec, p, ErrUncertain
	}
	return rec, p, nil
}

func (x *Batcher) url(p target, id string) string {
	if p.Kind == Anthropic {
		return p.url + "/batches/" + id
	}
	return strings.TrimSuffix(p.url, "/chat/completions") + "/batches/" + id
}

func (x *Batcher) get(ctx context.Context, p target, url string) ([]byte, int, error) {
	status, raw, err := x.b.api(ctx, p, http.MethodGet, url, "", nil)
	if err == nil && status != 200 {
		err = fmt.Errorf("接続先 %q の参照に失敗しました(状態 %d)", p.Name, status)
	}
	return raw, status, err
}

func (x *Batcher) refresh(ctx context.Context, key string) (BatchRecord, target, remoteBatch, error) {
	var r remoteBatch
	rec, p, err := x.load(key)
	if err != nil || rec.State == BatchFetched {
		return rec, p, r, err
	}
	raw, _, err := x.get(ctx, p, x.url(p, rec.RemoteID))
	if err != nil {
		return rec, p, r, err
	}
	if json.Unmarshal(raw, &r) != nil {
		return rec, p, r, errors.New("状態を読み取れません")
	}
	switch {
	case r.Processing == "ended", slices.Contains([]string{"completed", "failed", "expired", "cancelled"}, r.Status):
		rec.State = BatchEnded
		rec.Expired = r.Status == "expired" || p.Kind == Anthropic && r.Counts.Expired > 0
	case r.Processing == "canceling" || r.Status == "cancelling":
		rec.State = BatchCanceling
	default:
		rec.State = BatchRunning
	}
	if err := x.store.Put(rec); err != nil {
		return rec, p, r, errors.New("状態を保存できません")
	}
	return rec, p, r, nil
}

// Refresh は状態を確かめて保存する。
func (x *Batcher) Refresh(ctx context.Context, key string) (BatchRecord, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	rec, _, _, err := x.refresh(ctx, key)
	return rec, err
}

// Cancel は取り消しを頼む。処理済みの分は課金されるので、後で Results を呼ぶ。
func (x *Batcher) Cancel(ctx context.Context, key string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	rec, p, err := x.load(key)
	if err != nil {
		return err
	}
	if rec.State == BatchEnded || rec.State == BatchFetched {
		return nil
	}
	status, _, err := x.b.api(ctx, p, http.MethodPost, x.url(p, rec.RemoteID)+"/cancel", "application/json", []byte("{}"))
	if err != nil {
		return err
	}
	if status != 200 {
		return fmt.Errorf("取り消せませんでした(状態 %d)", status)
	}
	rec.State = BatchCanceling
	return x.store.Put(rec)
}

// Sweep は取り消した一括処理の終わりを確かめ、費用を精算して記録を消す。
// 取り消しは提供元で後から終わるので、時々呼ぶ。
func (x *Batcher) Sweep(ctx context.Context) {
	list, err := x.store.List()
	if err != nil {
		return
	}
	for _, r := range list {
		if r.State != BatchCanceling {
			continue
		}
		if _, err := x.Results(ctx, r.Key); err == nil {
			x.Discard(r.Key)
		}
	}
}

// Results は終わった一括処理の結果を取り、費用を精算する。
// 提供元が結果を持つ間は何度でも呼べる(精算は1回だけ)。
func (x *Batcher) Results(ctx context.Context, key string) ([]BatchResult, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	rec, p, r, err := x.refresh(ctx, key)
	if err != nil {
		return nil, err
	}
	fetched := rec.State == BatchFetched
	if fetched { // 取り直し
		raw, _, err := x.get(ctx, p, x.url(p, rec.RemoteID))
		if err != nil || json.Unmarshal(raw, &r) != nil {
			return nil, errors.New("結果を取り直せません")
		}
	} else if rec.State != BatchEnded {
		return nil, errors.New("まだ終わっていません")
	}
	var urls []string
	if p.Kind == Anthropic {
		urls = []string{x.url(p, rec.RemoteID) + "/results"}
	} else {
		base := strings.TrimSuffix(p.url, "/chat/completions")
		for _, id := range []string{r.Output, r.Errors} {
			if safeToken.MatchString(id) {
				urls = append(urls, base+"/files/"+id+"/content")
			}
		}
	}
	got := map[string]BatchResult{}
	usages := map[string]*Usage{}
	gone := false
	for _, u := range urls {
		raw, status, err := x.get(ctx, p, u)
		if status == 404 || status == 410 {
			gone = true // 保存期間切れ
			continue
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(nil, maxBody)
		for sc.Scan() {
			res, usage, ok := x.parseResult(p, rec.Model, sc.Bytes())
			if ok {
				got[res.ID], usages[res.ID] = res, usage
			}
		}
		if sc.Err() != nil {
			return nil, errors.New("結果が大きすぎて読めません")
		}
	}

	price, priced := x.b.opt.Prices.Lookup(p.Provider, x.b.models[rec.Model].Upstream, rec.Created)
	var out []BatchResult
	for _, it := range rec.Items {
		res, ok := got[it.ID]
		if !ok {
			res = BatchResult{ID: it.ID, Status: "errored"}
			switch {
			case rec.Expired:
				res.Status = "expired"
			case r.Status == "cancelled":
				res.Status = "canceled"
			}
		}
		// 課金されないのは、失敗・取り消し・期限切れ。行がないまま正常終了した分や
		// 結果が消えた分は、分からないので見積もりで数える。
		unbilled := ok && res.Status != "succeeded" || !ok && !gone && (rec.Expired || r.Status == "cancelled" || r.Status == "failed")
		var cost *int64
		switch {
		case unbilled:
			cost = new(int64)
		case it.Priced && usages[it.ID] != nil && priced:
			v := (price.Cost(*usages[it.ID]) + 1) / 2
			cost = &v
		case it.Priced:
			v := it.Estimate
			cost = &v
		}
		res.Cost = cost
		out = append(out, res)
		if !fetched && it.Reservation != "" && x.b.opt.Ledger != nil {
			switch {
			case unbilled:
				x.b.opt.Ledger.Release(it.Reservation)
			case cost != nil:
				x.b.opt.Ledger.Settle(it.Reservation, *cost)
			default:
				x.b.opt.Ledger.Settle(it.Reservation, 0)
			}
		}
	}
	if !fetched {
		rec.State = BatchFetched
		if err := x.store.Put(rec); err != nil {
			return out, errors.New("精算の状態を保存できません")
		}
	}
	return out, nil
}

func (x *Batcher) parseResult(p target, model string, line []byte) (BatchResult, *Usage, bool) {
	var v struct {
		ID     string `json:"custom_id"`
		Result struct {
			Type    string          `json:"type"`
			Message json.RawMessage `json:"message"`
		} `json:"result"` // Anthropic
		Response *struct {
			Status int             `json:"status_code"`
			Body   json.RawMessage `json:"body"`
		} `json:"response"` // OpenAI
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(line, &v) != nil || v.ID == "" {
		return BatchResult{}, nil, false
	}
	r := BatchResult{ID: v.ID, Status: "errored"}
	if p.Kind == Anthropic {
		if v.Result.Type != "succeeded" {
			if v.Result.Type == "canceled" || v.Result.Type == "expired" {
				r.Status = v.Result.Type
			}
			return r, nil, true
		}
		r.Status = "succeeded"
		body, usage, err := fromAnthropic(v.Result.Message, model, x.b.opt.Now())
		if err == nil {
			r.Body = body
		}
		return r, usage, true
	}
	if v.Response != nil && v.Response.Status == 200 {
		var u struct {
			Usage *wireUsage `json:"usage"`
		}
		json.Unmarshal(v.Response.Body, &u)
		r.Status, r.Body = "succeeded", v.Response.Body
		return r, u.Usage.usage(), true
	}
	if v.Error.Code == "batch_expired" {
		r.Status = "expired"
	}
	return r, nil, true
}

// Records は保存されている一覧。再起動後はここから続ける。
func (x *Batcher) Records() ([]BatchRecord, error) { return x.store.List() }

// Discard は記録を消す。結果を保存した後か、送信が不確かな記録を利用者が確かめた後に呼ぶ。
// 不確かな記録の予約は、届いていた場合に備えて見積もりのまま数える。
func (x *Batcher) Discard(key string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	rec, ok, err := x.find(key)
	if err != nil || !ok {
		return errors.Join(err, ErrNoBatch)
	}
	if rec.State != BatchFetched && rec.State != BatchSubmitting {
		return errors.New("実行中か未精算の記録は消せません")
	}
	return x.store.Delete(key)
}
