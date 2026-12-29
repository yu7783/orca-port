// Package push は Web Push(RFC 8030 / 8291 / 8292)で端末に通知する。
// 本文には件数と、利用者が許した場合だけ束の名前を入れる。会話の内容は扱わない。
package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"orcaport/internal/auth"
	"orcaport/internal/secret"
)

// Kind は通知の種類。
type Kind string

const (
	Done   Kind = "done"   // 完了
	Failed Kind = "failed" // 失敗
	Hot    Kind = "hot"    // 高温
	Budget Kind = "budget" // 費用の上限
)

var kinds = []Kind{Done, Failed, Hot, Budget}
var kindText = map[Kind]string{Done: "完了", Failed: "失敗", Hot: "GPUが高温です", Budget: "費用の上限に達しました"}

const (
	vapidName   = "push-vapid"
	subPrefix   = "push-sub."
	batchWait   = 10 * time.Second // 続く出来事をまとめる
	minInterval = time.Minute      // 端末ごとの最短の間隔
	alarmQuiet  = 10 * time.Minute // 高温と費用は、この間は繰り返さない
	maxNames    = 3
	maxRetries  = 3
)

// Subscription は端末の購読と設定。
type Subscription struct {
	Endpoint  string `json:"endpoint"`
	P256dh    string `json:"p256dh"`
	Auth      string `json:"auth"`
	Kinds     []Kind `json:"kinds"`
	ShowNames bool   `json:"showNames"` // 既定は束の名前を表示しない
}

// Options は New の設定。Store と Active は必須。
type Options struct {
	Store   secret.Store
	Active  func(deviceID string) bool // 端末が失効していないか
	Subject string                     // VAPID の連絡先。https: か mailto:
	Now     func() time.Time

	transport http.RoundTripper // テスト用
}

type queue struct {
	counts  map[Kind]int
	names   []string
	since   time.Time // 最初の出来事
	next    time.Time // これより前には送らない
	alarmed map[Kind]time.Time
	retries int
}

// Service は購読の管理と送信。並行に使える。
type Service struct {
	o      Options
	key    vapid
	client *http.Client

	mu     sync.Mutex
	queues map[string]*queue
}

// New は VAPID の鍵を読み込む。無ければ作る。
func New(o Options) (*Service, error) {
	if o.Store == nil || o.Active == nil {
		return nil, errors.New("push: Store と Active が必要です")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Subject == "" {
		o.Subject = "mailto:admin@example.com"
	}
	v, err := o.Store.Get(vapidName)
	if errors.Is(err, secret.ErrNotFound) {
		var k *ecdh.PrivateKey
		if k, err = ecdh.P256().GenerateKey(rand.Reader); err != nil {
			return nil, err
		}
		v = secret.NewValue(k.Bytes())
		err = o.Store.Set(vapidName, v)
	}
	if err != nil {
		return nil, err
	}
	key, err := newVAPID(v.Reveal())
	if err != nil {
		return nil, fmt.Errorf("push: VAPIDの鍵が壊れています: %w", err)
	}
	if o.transport == nil {
		o.transport = newTransport()
	}
	return &Service{o: o, key: key, queues: map[string]*queue{}, client: &http.Client{
		Transport: o.transport, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// PublicKey はブラウザーの購読に渡す applicationServerKey。
func (s *Service) PublicKey() string { return s.key.public }

func (sub Subscription) keys() (*ecdh.PublicKey, []byte, error) {
	p, err1 := b64.DecodeString(strings.TrimRight(sub.P256dh, "="))
	a, err2 := b64.DecodeString(strings.TrimRight(sub.Auth, "="))
	if err1 != nil || err2 != nil || len(a) != 16 {
		return nil, nil, errors.New("push: 購読の鍵が正しくありません")
	}
	pub, err := ecdh.P256().NewPublicKey(p)
	return pub, a, err
}

var errInvalid = errors.New("push: 購読の内容が正しくありません")

// Subscribe は端末の購読を登録する。端末ごとに1つで、登録し直すと置き換える。
func (s *Service) Subscribe(deviceID string, sub Subscription) error {
	if !s.o.Active(deviceID) {
		return errInvalid
	}
	if _, err := checkEndpoint(sub.Endpoint); err != nil {
		return err
	}
	if _, _, err := sub.keys(); err != nil {
		return errInvalid
	}
	for _, k := range sub.Kinds {
		if !slices.Contains(kinds, k) {
			return errInvalid
		}
	}
	b, err := json.Marshal(sub)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.o.Store.Set(subPrefix+deviceID, secret.NewValue(b))
}

// Remove は端末の購読と未送信の通知を消す。auth.OnRevoke に渡せる。
func (s *Service) Remove(deviceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.queues, deviceID)
	_ = s.o.Store.Delete(subPrefix + deviceID) // 失敗しても Active の確認で送らない
}

// Get は端末の購読を返す。
func (s *Service) Get(deviceID string) (Subscription, bool) {
	var sub Subscription
	v, err := s.o.Store.Get(subPrefix + deviceID)
	if err != nil || json.Unmarshal(v.Reveal(), &sub) != nil {
		return Subscription{}, false
	}
	return sub, true
}

func cleanName(n string) string {
	n = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, n)
	if r := []rune(n); len(r) > 30 {
		n = string(r[:30]) + "…"
	}
	return n
}

// Notify は出来事を積む。送信は Run か Flush で、まとめて行う。name は束の名前(無ければ空)。
func (s *Service) Notify(kind Kind, name string) {
	if !slices.Contains(kinds, kind) {
		return
	}
	names, err := s.o.Store.Names()
	if err != nil {
		return
	}
	now := s.o.Now()
	name = cleanName(name)
	for _, n := range names {
		id, ok := strings.CutPrefix(n, subPrefix)
		if !ok {
			continue
		}
		sub, ok := s.Get(id)
		if !ok || !slices.Contains(sub.Kinds, kind) {
			continue
		}
		s.mu.Lock()
		q := s.queues[id]
		if q == nil {
			q = &queue{counts: map[Kind]int{}, alarmed: map[Kind]time.Time{}}
			s.queues[id] = q
		}
		if kind == Hot || kind == Budget {
			if t, seen := q.alarmed[kind]; seen && now.Sub(t) < alarmQuiet {
				s.mu.Unlock()
				continue
			}
			q.alarmed[kind] = now
		}
		if len(q.counts) == 0 {
			q.since = now
		}
		q.counts[kind]++
		if name != "" && len(q.names) < maxNames && !slices.Contains(q.names, name) {
			q.names = append(q.names, name)
		}
		s.mu.Unlock()
	}
}

type message struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Kinds []Kind `json:"kinds"`
}

type job struct {
	id     string
	counts map[Kind]int
	names  []string
}

func compose(j job, showNames bool) message {
	m := message{Title: "Orca Port"}
	var parts []string
	for _, k := range kinds {
		n := j.counts[k]
		if n == 0 {
			continue
		}
		m.Kinds = append(m.Kinds, k)
		if k == Done || k == Failed {
			parts = append(parts, fmt.Sprintf("%s %d件", kindText[k], n))
		} else {
			parts = append(parts, kindText[k])
		}
	}
	m.Body = strings.Join(parts, "、")
	if showNames && len(j.names) > 0 {
		m.Body += "(" + strings.Join(j.names, "、") + ")"
	}
	return m
}

// Flush は送る時期が来た通知を送る。
func (s *Service) Flush(ctx context.Context) {
	now := s.o.Now()
	var due []job
	s.mu.Lock()
	for id, q := range s.queues {
		if len(q.counts) > 0 && now.Sub(q.since) >= batchWait && !now.Before(q.next) {
			due = append(due, job{id, q.counts, q.names})
			q.counts, q.names, q.next = map[Kind]int{}, nil, now.Add(minInterval)
		}
	}
	s.mu.Unlock()
	for _, j := range due {
		if !s.o.Active(j.id) {
			s.Remove(j.id)
			continue
		}
		sub, ok := s.Get(j.id)
		if !ok {
			continue
		}
		status, retryAfter, err := s.send(ctx, sub, compose(j, sub.ShowNames), now)
		switch {
		case status == http.StatusNotFound || status == http.StatusGone:
			s.Remove(j.id)
		case err != nil || status == http.StatusTooManyRequests || status >= 500:
			s.retry(j, now, retryAfter)
		default:
			s.mu.Lock()
			if q := s.queues[j.id]; q != nil {
				q.retries = 0
			}
			s.mu.Unlock()
		}
	}
}

// retry は送れなかった分を戻す。続けて失敗したら捨てる。
func (s *Service) retry(j job, now time.Time, after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[j.id]
	if q == nil {
		return
	}
	if q.retries++; q.retries > maxRetries {
		q.retries = 0
		return
	}
	if len(q.counts) == 0 {
		q.since = now.Add(-batchWait)
	}
	for k, n := range j.counts {
		q.counts[k] += n
	}
	for _, n := range j.names {
		if len(q.names) < maxNames && !slices.Contains(q.names, n) {
			q.names = append(q.names, n)
		}
	}
	q.next = now.Add(min(max(after, minInterval<<(q.retries-1)), time.Hour))
}

func (s *Service) send(ctx context.Context, sub Subscription, m message, now time.Time) (int, time.Duration, error) {
	u, err := checkEndpoint(sub.Endpoint)
	if err != nil {
		return http.StatusGone, 0, err // 使えない送り先は消す
	}
	pub, authSecret, err := sub.keys()
	if err != nil {
		return http.StatusGone, 0, err
	}
	plain, err := json.Marshal(m)
	if err != nil {
		return 0, 0, err
	}
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return 0, 0, err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	body, err := encrypt(plain, pub, authSecret, sender, salt)
	if err != nil {
		return 0, 0, err
	}
	authz, err := s.key.header("https://"+u.Host, s.o.Subject, now)
	if err != nil {
		return 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	urgency := "normal"
	if slices.Contains(m.Kinds, Hot) || slices.Contains(m.Kinds, Budget) {
		urgency = "high"
	}
	for k, v := range map[string]string{
		"Authorization": authz, "Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream",
		"TTL": "86400", "Urgency": urgency,
	} {
		req.Header.Set(k, v)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	sec, _ := strconv.Atoi(res.Header.Get("Retry-After"))
	return res.StatusCode, time.Duration(max(sec, 0)) * time.Second, nil
}

// Run は ctx が終わるまで、たまった通知を送る。
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Flush(ctx)
		}
	}
}

// Handler は /push/ 以下を扱う。auth.Require の内側に置くこと。
func (s *Service) Handler() http.Handler {
	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, status int, msg string) { reply(w, status, auth.ErrorBody(status, msg)) }
	device := func(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			p, ok := auth.FromContext(r.Context())
			if !ok || !s.o.Active(p.ID) {
				fail(w, http.StatusForbidden, "登録した端末から使ってください")
				return
			}
			if r.Method == http.MethodPost && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				fail(w, http.StatusUnsupportedMediaType, "application/json で送ってください")
				return
			}
			h(w, r, p.ID)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /push/key", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]string{"publicKey": s.PublicKey()})
	})
	mux.HandleFunc("GET /push/subscription", device(func(w http.ResponseWriter, _ *http.Request, id string) {
		sub, ok := s.Get(id)
		reply(w, http.StatusOK, map[string]any{"subscribed": ok, "kinds": sub.Kinds, "showNames": sub.ShowNames})
	}))
	mux.HandleFunc("POST /push/subscribe", device(func(w http.ResponseWriter, r *http.Request, id string) {
		var sub Subscription
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&sub) != nil {
			fail(w, http.StatusBadRequest, "リクエストの内容を読めません")
			return
		}
		if err := s.Subscribe(id, sub); err != nil {
			fail(w, http.StatusBadRequest, "この購読は登録できません")
			return
		}
		reply(w, http.StatusOK, struct{}{})
	}))
	mux.HandleFunc("POST /push/unsubscribe", device(func(w http.ResponseWriter, _ *http.Request, id string) {
		s.Remove(id)
		reply(w, http.StatusOK, struct{}{})
	}))
	return mux
}
