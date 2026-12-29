package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	codeTTL     = 5 * time.Minute
	approvalTTL = 5 * time.Minute // 承認を待つ時間
	deliverTTL  = 2 * time.Minute // 承認後に鍵を受け取れる時間
	maxPending  = 8
	shortTries  = 5 // 短い形式は合計でこの回数を間違えると使えなくなる
	shortLen    = 8
	// 紛らわしい I L O U を除いた32文字
	shortAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
)

// Code は1回限りの登録コード。
type Code struct {
	Long    string    `json:"code"`  // URL(QR)用。128ビット
	Short   string    `json:"short"` // 手入力用。XXXX-XXXX
	Expires time.Time `json:"expiresAt"`
}

// Ticket は登録を申し込んだ端末に返す。
type Ticket struct {
	ID        string    `json:"requestId"`
	PollToken string    `json:"pollToken"` // 鍵を受け取るための合言葉。申し込んだ端末だけが持つ
	Verify    string    `json:"verify"`    // PCの画面と見比べる番号
	Expires   time.Time `json:"expiresAt"`
}

// Pending は承認を待つ申し込み。
type Pending struct {
	ID      string    `json:"requestId"`
	Name    string    `json:"name"`
	Source  string    `json:"source"`
	Verify  string    `json:"verify"`
	Expires time.Time `json:"expiresAt"`
}

type request struct {
	Pending
	poll     [32]byte
	deviceID string // 承認後
	rejected bool
}

type pairing struct {
	long, short [32]byte
	expires     time.Time
	active      bool
	shortLeft   int
	requests    []*request
}

// delivered は鍵を使い始めた端末(または失効した端末)への受け渡しを終える。
func (p *pairing) delivered(deviceID string) {
	p.requests = slices.DeleteFunc(p.requests, func(r *request) bool { return r.deviceID == deviceID })
}

func (p *pairing) expire(now time.Time) {
	if !now.Before(p.expires) {
		p.active = false
	}
	p.requests = slices.DeleteFunc(p.requests, func(r *request) bool { return !now.Before(r.Expires) })
}

func normalizeShort(s string) string {
	s = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(s))
	return strings.NewReplacer("O", "0", "I", "1", "L", "1").Replace(s)
}

// IssueCode は新しい登録コードを作る。前のコードは使えなくなる。
func (a *Auth) IssueCode() Code {
	long := b64.EncodeToString(random(16))
	s := random(shortLen)
	for i := range s {
		s[i] = shortAlphabet[s[i]&31]
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pair.long, a.pair.short = sha256.Sum256([]byte(long)), sha256.Sum256(s)
	a.pair.expires = a.opts.Now().Add(codeTTL)
	a.pair.active, a.pair.shortLeft = true, shortTries
	a.recordLocked("pc", "登録コードを発行")
	return Code{long, string(s[:4]) + "-" + string(s[4:]), a.pair.expires}
}

// Register は登録コードと端末名を受け取り、承認待ちにする。source は回数制限に使う送信元。
func (a *Auth) Register(code, name, source string) (Ticket, error) {
	name, nameErr := cleanName(name)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.opts.Now()
	a.pair.expire(now)
	if a.limit.blocked(source, now) {
		return Ticket{}, ErrLimited
	}
	if nameErr != nil {
		return Ticket{}, nameErr
	}
	long := sha256.Sum256([]byte(code))
	isLong := a.pair.active && subtle.ConstantTimeCompare(long[:], a.pair.long[:]) == 1
	// 正しい128ビットのコードは、他の送信元の失敗が多くても通す。短い形式は全体の制限も受ける。
	if !isLong {
		if a.limit.globalBlocked(now) {
			return Ticket{}, ErrLimited
		}
		n := normalizeShort(code)
		short := sha256.Sum256([]byte(n))
		ok := a.pair.active && a.pair.shortLeft > 0 && subtle.ConstantTimeCompare(short[:], a.pair.short[:]) == 1
		if !ok {
			a.limit.fail(source, now)
			if len(n) == shortLen && a.pair.shortLeft > 0 {
				a.pair.shortLeft--
			}
			return Ticket{}, ErrCode
		}
	}
	if len(a.pair.requests) >= maxPending {
		return Ticket{}, ErrFull
	}
	a.pair.active = false
	token := b64.EncodeToString(random(32))
	r := &request{
		Pending: Pending{
			ID:      newID(),
			Name:    name,
			Source:  source,
			Verify:  fmt.Sprintf("%06d", binary.BigEndian.Uint32(random(4))%1_000_000),
			Expires: now.Add(approvalTTL),
		},
		poll: sha256.Sum256([]byte(token)),
	}
	a.pair.requests = append(a.pair.requests, r)
	a.recordLocked(r.ID, "登録の申し込み")
	return Ticket{r.ID, token, r.Verify, r.Expires}, nil
}

// Pending は承認を待つ申し込みを返す。
func (a *Auth) Pending() []Pending {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pair.expire(a.opts.Now())
	res := []Pending{}
	for _, r := range a.pair.requests {
		if r.deviceID == "" && !r.rejected {
			res = append(res, r.Pending)
		}
	}
	return res
}

func (a *Auth) waitingLocked(id string) *request {
	a.pair.expire(a.opts.Now())
	for _, r := range a.pair.requests {
		if r.ID == id && r.deviceID == "" && !r.rejected {
			return r
		}
	}
	return nil
}

// Approve は申し込みを承認して端末を登録する。role は view か queue。
func (a *Auth) Approve(requestID string, role Role) (Device, error) {
	if role != RoleView && role != RoleQueue {
		return Device{}, ErrRole
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.waitingLocked(requestID)
	if r == nil {
		return Device{}, ErrNotFound
	}
	active := 0
	for _, d := range a.st.Devices {
		if !d.Revoked {
			active++
		}
	}
	if active >= maxDevices {
		return Device{}, ErrFull
	}
	now := a.opts.Now()
	d := Device{ID: newID(), Name: r.Name, Role: role, Created: now, Gen: 1}
	a.st.Devices = append(a.st.Devices, d)
	if err := a.saveLocked(); err != nil {
		a.st.Devices = a.st.Devices[:len(a.st.Devices)-1]
		return Device{}, err
	}
	r.deviceID, r.Expires = d.ID, now.Add(deliverTTL)
	a.recordLocked("pc", "端末を承認 "+d.ID+" "+role.String())
	return d, nil
}

// Reject は申し込みを断る。
func (a *Auth) Reject(requestID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.waitingLocked(requestID)
	if r == nil {
		return ErrNotFound
	}
	r.rejected = true
	a.recordLocked("pc", "登録を拒否 "+requestID)
	return nil
}

// PollResult は申し込みの状態。
type PollResult struct {
	Status string  `json:"status"` // pending / approved / rejected
	Device *Device `json:"device,omitempty"`
	Key    string  `json:"key,omitempty"`
}

// Poll は申し込んだ端末が結果と鍵を受け取る。鍵は最初に使うか期限が来るまで再取得できる。
// 期限切れや合言葉の違いは ErrNotFound。
func (a *Auth) Poll(requestID, pollToken string) (PollResult, error) {
	h := sha256.Sum256([]byte(pollToken))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pair.expire(a.opts.Now())
	for _, r := range a.pair.requests {
		if r.ID != requestID || subtle.ConstantTimeCompare(h[:], r.poll[:]) != 1 {
			continue
		}
		switch {
		case r.rejected:
			return PollResult{Status: "rejected"}, nil
		case r.deviceID == "":
			return PollResult{Status: "pending"}, nil
		}
		d := a.deviceLocked(r.deviceID)
		if d == nil || d.Revoked {
			break
		}
		cp := *d
		return PollResult{"approved", &cp, formatKey(a.master, kindDevice, d.ID, d.Gen)}, nil
	}
	return PollResult{}, ErrNotFound
}

// PairURL は登録用QRに入れるURLを作る。コードはフラグメントに置くので、サーバーや中継の記録に残らない。
// base にパスが無ければ /ui/ を使う。
func PairURL(base, code string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("auth: 登録用URLの元が正しくありません")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/ui/"
	}
	u.Fragment = "pair=" + code
	return u.String(), nil
}
