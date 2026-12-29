package cloud

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Limits は費用の上限(通貨の100万分の1)。0 は上限なし。
type Limits struct {
	Monthly    int64            `json:"monthly,omitempty"`    // 全体の月の上限
	AppMonthly map[string]int64 `json:"appMonthly,omitempty"` // アプリ別の月の上限
	AppDefault int64            `json:"appDefault,omitempty"` // AppMonthly にないアプリ
	Bundle     int64            `json:"bundle,omitempty"`     // 束ごとの上限(月をまたいで合算)
}

func (l Limits) app(a string) int64 {
	if v, ok := l.AppMonthly[a]; ok {
		return v
	}
	return l.AppDefault
}

// LimitError は上限に達したための拒否。
type LimitError struct{ Reason string }

func (e *LimitError) Error() string { return e.Reason }

type entry struct {
	Op      string    `json:"op"` // reserve / settle / release
	ID      string    `json:"id"`
	Time    time.Time `json:"time,omitzero"`
	App     string    `json:"app,omitempty"`
	Bundle  string    `json:"bundle,omitempty"`
	Amount  int64     `json:"amount,omitempty"`
	Unknown bool      `json:"unknown,omitempty"` // 価格が不明
	Cur     string    `json:"cur,omitempty"`     // reserve の通貨。空は記録を始めた頃のもの
}

// Ledger は費用の予約と精算。追記だけのファイルに保存する。
// 1つのファイルは1つのプロセスで使う。
type Ledger struct {
	mu       sync.Mutex
	f        *os.File
	currency string
	limits   Limits
	now      func() time.Time

	months  map[string]int64 // 月 → 合計
	apps    map[[2]string]int64
	bundles map[[2]string]int64 // アプリ, 束
	open    map[string]entry
	unknown map[string]int // 月 → 価格不明の件数
}

// OpenLedger は記録を読み直して開く。壊れた行は飛ばす。
// 精算されずに残った予約は、予約額のまま数える。
func OpenLedger(path, currency string, limits Limits, now func() time.Time) (*Ledger, error) {
	if now == nil {
		now = time.Now
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	l := &Ledger{f: f, currency: currency, limits: limits, now: now, months: map[string]int64{},
		apps: map[[2]string]int64{}, bundles: map[[2]string]int64{}, open: map[string]entry{}, unknown: map[string]int{}}
	br := bufio.NewReader(f)
	partial := false
	for {
		line, err := br.ReadBytes('\n')
		var e entry
		if len(line) > 0 && json.Unmarshal(bytes.TrimSpace(line), &e) == nil {
			l.apply(e)
		}
		if len(line) > 0 {
			partial = line[len(line)-1] != '\n'
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			f.Close()
			return nil, err
		}
	}
	if partial { // 書きかけの行に続けて書かない
		if _, err := f.Write([]byte("\n")); err != nil {
			f.Close()
			return nil, err
		}
	}
	return l, nil
}

func month(t time.Time) string { return t.Local().Format("2006-01") }

func (l *Ledger) add(e entry, v int64) {
	m := month(e.Time)
	l.months[m] += v
	l.apps[[2]string{m, e.App}] += v
	if e.Bundle != "" {
		l.bundles[[2]string{e.App, e.Bundle}] += v
	}
}

func (l *Ledger) apply(e entry) {
	switch e.Op {
	case "reserve":
		if _, ok := l.open[e.ID]; ok || e.ID == "" || e.Amount < 0 {
			return
		}
		if e.Cur != "" && e.Cur != l.currency {
			// 別の通貨で使った分は足せない。金額が不明な分として見せる
			e.Amount, e.Unknown = 0, true
		}
		l.open[e.ID] = e
		l.add(e, e.Amount)
		if e.Unknown {
			l.unknown[month(e.Time)]++
		}
	case "settle", "release":
		r, ok := l.open[e.ID]
		if !ok || e.Amount < 0 {
			return
		}
		delete(l.open, e.ID)
		if r.Cur != "" && r.Cur != l.currency {
			return
		}
		l.add(r, e.Amount-r.Amount)
		if e.Op == "release" && r.Unknown {
			l.unknown[month(r.Time)]--
		}
	}
}

func (l *Ledger) write(e entry) error {
	if l.f == nil {
		return errors.New("費用の記録は閉じています")
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	// 先頭の改行で、直前の書き込み失敗の残りと切り離す。
	if _, err := l.f.Write(append(append([]byte{'\n'}, b...), '\n')); err != nil {
		return err
	}
	return l.f.Sync()
}

// SetLimits は上限を入れ替える。使った分は保つ。
func (l *Ledger) SetLimits(limits Limits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limits = limits
}

// Currency は上限と合計の通貨。
func (l *Ledger) Currency() string { return l.currency }

// HasLimit はそのアプリに何かの上限があるか。
func (l *Ledger) HasLimit(app string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hasLimit(app)
}

// hasLimit は l.mu を持って呼ぶ。
func (l *Ledger) hasLimit(app string) bool {
	return l.limits.Monthly > 0 || l.limits.Bundle > 0 || l.limits.app(app) > 0
}

// Reserve は見積もりを確保する。上限を超える場合は *LimitError。
// known=false は価格が不明で、上限がある場合は断る。
func (l *Ledger) Reserve(app, bundle string, amount int64, known bool) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if amount < 0 {
		return "", errors.New("見積もりが負です")
	}
	if !known && l.hasLimit(app) {
		return "", &LimitError{"価格が不明なため、費用の上限を守れません"}
	}
	t := l.now()
	m := month(t)
	over := func(name string, used, limit int64) error {
		if limit <= 0 || amount <= limit-used {
			return nil
		}
		return &LimitError{fmt.Sprintf("%sの上限に達します(上限 %.4f、使用済みと予約 %.4f、今回の見積もり %.4f %s)",
			name, float64(limit)/1e6, float64(used)/1e6, float64(amount)/1e6, l.currency)}
	}
	if err := over("今月全体", l.months[m], l.limits.Monthly); err != nil {
		return "", err
	}
	if err := over("このアプリの今月", l.apps[[2]string{m, app}], l.limits.app(app)); err != nil {
		return "", err
	}
	if bundle != "" {
		if err := over("この束", l.bundles[[2]string{app, bundle}], l.limits.Bundle); err != nil {
			return "", err
		}
	}
	e := entry{Op: "reserve", ID: rand.Text(), Time: t, App: app, Bundle: bundle, Amount: amount, Unknown: !known, Cur: l.currency}
	if err := l.write(e); err != nil {
		return "", err
	}
	l.apply(e)
	return e.ID, nil
}

func (l *Ledger) finish(e entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.open[e.ID]; !ok {
		return errors.New("予約がありません")
	}
	if err := l.write(e); err != nil {
		return err
	}
	l.apply(e)
	return nil
}

// Settle は実績で精算する。
func (l *Ledger) Settle(id string, actual int64) error {
	return l.finish(entry{Op: "settle", ID: id, Amount: actual})
}

// Release は費用がかからなかった予約を取り消す。
func (l *Ledger) Release(id string) error { return l.finish(entry{Op: "release", ID: id}) }

// Spent は今月の合計(予約中を含む)と、価格が不明で合計に入らない件数。
func (l *Ledger) Spent(app string) (all, appTotal int64, unknownCalls int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := month(l.now())
	return l.months[m], l.apps[[2]string{m, app}], l.unknown[m]
}

// Remaining は今回使える残り。上限がなければ ok=false。Router に渡す。
func (l *Ledger) Remaining(app, bundle string) (left int64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := month(l.now())
	use := func(limit, used int64) {
		if limit > 0 && (!ok || limit-used < left) {
			left, ok = max(limit-used, 0), true
		}
	}
	use(l.limits.Monthly, l.months[m])
	use(l.limits.app(app), l.apps[[2]string{m, app}])
	if bundle != "" {
		use(l.limits.Bundle, l.bundles[[2]string{app, bundle}])
	}
	return left, ok
}

// Close はファイルを閉じる。
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
