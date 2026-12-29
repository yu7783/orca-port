// Package auth は別の端末から管理画面を使うための鍵の発行、登録、失効、確認を扱う。
//
// 鍵は保存しない。元の秘密(secret に保存)と「種類・ID・世代番号」から HMAC-SHA-256 で作る。
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"orcaport/internal/secret"
)

// Role は権限。大きいほど強い。
type Role int

const (
	RoleNone Role = iota
	RoleView
	RoleQueue
	RoleAdmin // このPCからだけ。端末には付けない
)

var roleNames = []string{"none", "view", "queue", "admin"}

func (r Role) String() string {
	if r < 0 || int(r) >= len(roleNames) {
		return "none"
	}
	return roleNames[r]
}

func (r Role) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

func (r *Role) UnmarshalText(b []byte) error {
	i := slices.Index(roleNames, string(b))
	if i < 0 {
		return fmt.Errorf("auth: 権限 %q はありません", b)
	}
	*r = Role(i)
	return nil
}

var (
	ErrNotFound = errors.New("auth: 見つかりません")
	ErrRole     = errors.New("auth: 端末の権限は view か queue です")
	ErrName     = errors.New("auth: 名前は1〜40文字で、制御文字は使えません")
	ErrCode     = errors.New("auth: 登録コードが違うか、期限切れか、使用済みです")
	ErrLimited  = errors.New("auth: 失敗が多すぎます。しばらく待ってください")
	ErrFull     = errors.New("auth: これ以上登録できません")
	ErrCorrupt  = errors.New("auth: 保存ファイルが壊れています")
)

const (
	masterName = "auth-master"
	stateFile  = "auth.json"
	logFile    = "auth-log.json"

	kindDevice = "device"
	kindApp    = "app"
	kindLocal  = "local"
	localID    = "pc"
	keyPrefix  = "op1"

	maxDevices  = 32
	maxRevoked  = 32
	maxApps     = 128
	maxLog      = 500
	seenEvery   = time.Minute
	maxKeyBytes = 256
)

// Options は New の設定。
type Options struct {
	Store secret.Store     // 必須
	Dir   string           // 端末情報を置くフォルダー。必須
	Now   func() time.Time // 省略時は time.Now

	// TrustLoopback を true にすると、直接の接続と判定した要求は鍵なしで admin になる。
	// false(既定)では PC でも LocalKey が要る。ヘッダーを付けない中継があっても管理権限は渡らない。
	TrustLoopback bool

	PairBaseURL   string   // 登録用URLの元。例: https://pc.example.ts.net
	PublicOrigins []string // 書き込みで追加で認める Origin
}

// Device は登録した端末。鍵は含まない。
type Device struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Role     Role      `json:"role"`
	Created  time.Time `json:"created"`
	LastSeen time.Time `json:"lastSeen"`
	Gen      uint64    `json:"generation"`
	Revoked  bool      `json:"revoked,omitempty"`
}

type app struct {
	ID      string `json:"id"`
	Gen     uint64 `json:"generation"`
	Revoked bool   `json:"revoked,omitempty"`
}

type state struct {
	Version int      `json:"version"`
	Devices []Device `json:"devices"`
	Apps    []app    `json:"apps"`
}

// Entry は操作の記録の1件。本文や鍵は入れない。
type Entry struct {
	Time   time.Time `json:"time"`
	Actor  string    `json:"actor"` // 端末ID か "pc"
	Action string    `json:"action"`
}

// Auth は認証の状態。並行に使える。
type Auth struct {
	opts Options

	mu     sync.Mutex
	master []byte
	st     state
	log    []Entry
	pair   pairing
	limit  limiter
	hooks  []func(deviceID string)

	appsChanged []func()
}

// New は元の秘密と端末情報を読み込む。秘密が無ければ作る。壊れた保存ファイルは上書きせずにエラーにする。
func New(opts Options) (*Auth, error) {
	if opts.Store == nil || opts.Dir == "" {
		return nil, errors.New("auth: Store と Dir が必要です")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, err
	}
	a := &Auth{opts: opts, st: state{Version: 1}}
	var err error
	if a.st, err = loadState(filepath.Join(opts.Dir, stateFile)); err != nil {
		return nil, err
	}
	v, err := opts.Store.Get(masterName)
	switch {
	case errors.Is(err, secret.ErrNotFound):
		if err := a.newMaster(); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if a.master = v.Reveal(); len(a.master) != 32 {
			return nil, fmt.Errorf("%w: 元の秘密の長さが違います", ErrCorrupt)
		}
	}
	// 操作の記録は参考情報なので、読めなくても起動する。
	if b, err := os.ReadFile(filepath.Join(opts.Dir, logFile)); err == nil {
		if json.Unmarshal(b, &a.log) != nil {
			a.log = nil
		}
		a.log = a.log[max(0, len(a.log)-maxLog):]
	}
	return a, nil
}

func loadState(path string) (state, error) {
	st := state{Version: 1}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil || st.Version != 1 {
		return st, fmt.Errorf("%w: %s", ErrCorrupt, path)
	}
	seen := map[string]bool{}
	for _, d := range st.Devices {
		if !validID(d.ID) || seen[d.ID] || (d.Role != RoleView && d.Role != RoleQueue) || d.Gen == 0 {
			return st, fmt.Errorf("%w: %s の端末情報", ErrCorrupt, path)
		}
		seen[d.ID] = true
	}
	seen = map[string]bool{}
	for _, p := range st.Apps {
		if !validID(p.ID) || seen[p.ID] || p.Gen == 0 {
			return st, fmt.Errorf("%w: %s のアプリ情報", ErrCorrupt, path)
		}
		seen[p.ID] = true
	}
	return st, nil
}

func (a *Auth) newMaster() error {
	m := random(32)
	if err := a.opts.Store.Set(masterName, secret.NewValue(m)); err != nil {
		return err
	}
	a.master = m
	return nil
}

func (a *Auth) saveLocked() error {
	b, err := json.MarshalIndent(a.st, "", "  ")
	if err != nil {
		return err
	}
	return secret.WriteFile(filepath.Join(a.opts.Dir, stateFile), b)
}

func random(n int) []byte {
	b := make([]byte, n)
	rand.Read(b) // 失敗しない(失敗する場合はプロセスが止まる)
	return b
}

var b64 = base64.RawURLEncoding

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func newID() string { return hex.EncodeToString(random(8)) }

func cleanName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > 40 {
		return "", ErrName
	}
	for _, r := range s {
		// 書字方向の制御文字などは、承認画面の表示を偽れるので断る。
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return "", ErrName
		}
	}
	return s, nil
}

// derive は種類ごとに分けた部分鍵で、長さを前置した ID と世代番号を認証する。
func derive(master []byte, kind, id string, gen uint64) []byte {
	sub := hmac.New(sha256.New, master)
	sub.Write([]byte("orcaport/auth/v1/" + kind))
	m := hmac.New(sha256.New, sub.Sum(nil))
	msg := binary.BigEndian.AppendUint32(nil, uint32(len(id)))
	msg = append(msg, id...)
	m.Write(binary.BigEndian.AppendUint64(msg, gen))
	return m.Sum(nil)
}

func formatKey(master []byte, kind, id string, gen uint64) string {
	return strings.Join([]string{keyPrefix, kind, id, strconv.FormatUint(gen, 10), b64.EncodeToString(derive(master, kind, id, gen))}, ".")
}

// parseKey は形だけを調べる。正しさは matches で確かめる。
func parseKey(key string) (kind, id string, gen uint64, ok bool) {
	p := strings.Split(key, ".")
	if len(key) > maxKeyBytes || len(p) != 5 || p[0] != keyPrefix || !validID(p[2]) {
		return "", "", 0, false
	}
	gen, err := strconv.ParseUint(p[3], 10, 64)
	return p[1], p[2], gen, err == nil
}

// matches は鍵全体を定数時間で比べる。
func matches(master []byte, key, kind, id string, gen uint64) bool {
	return hmac.Equal([]byte(key), []byte(formatKey(master, kind, id, gen)))
}

// LocalKey はこのPC用の管理の鍵を返す。同じユーザーの CLI が管理画面を開くときに使う。
// 秘密がまだ無ければ secret.ErrNotFound を返す。
func LocalKey(s secret.Store) (string, error) {
	v, err := s.Get(masterName)
	if err != nil {
		return "", err
	}
	return formatKey(v.Reveal(), kindLocal, localID, 1), nil
}

// LocalKey はこのPC用の管理の鍵を返す。
func (a *Auth) LocalKey() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return formatKey(a.master, kindLocal, localID, 1)
}

func (a *Auth) deviceLocked(id string) *Device {
	for i := range a.st.Devices {
		if a.st.Devices[i].ID == id {
			return &a.st.Devices[i]
		}
	}
	return nil
}

// verifyDeviceLocked は端末の鍵を確かめ、最終接続を更新する。
func (a *Auth) verifyDeviceLocked(key string) (Device, bool) {
	kind, id, gen, ok := parseKey(key)
	if !ok || kind != kindDevice {
		return Device{}, false
	}
	d := a.deviceLocked(id)
	if d == nil || d.Revoked || gen != d.Gen || !matches(a.master, key, kindDevice, id, d.Gen) {
		return Device{}, false
	}
	a.pair.delivered(id)
	if now := a.opts.Now(); now.Sub(d.LastSeen) >= seenEvery {
		d.LastSeen = now
		_ = a.saveLocked() // 最終接続の保存に失敗しても認証は続ける
	}
	return *d, true
}

// Devices は端末の一覧を返す。
func (a *Auth) Devices() []Device {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Device{}, a.st.Devices...)
}

// Rename は端末の名前を変える。
func (a *Auth) Rename(id, name string) error {
	name, err := cleanName(name)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.deviceLocked(id)
	if d == nil {
		return ErrNotFound
	}
	d.Name = name
	a.recordLocked("pc", "端末の名前を変更 "+id)
	return a.saveLocked()
}

// OnRevoke は端末が失効するたびに呼ぶ関数を足す。ロックの外で呼ぶ。
func (a *Auth) OnRevoke(f func(deviceID string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hooks = append(a.hooks, f)
}

// Role は有効な端末の権限を返す。無い端末と失効した端末は false。
func (a *Auth) Role(deviceID string) (Role, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.deviceLocked(deviceID)
	if d == nil || d.Revoked {
		return RoleNone, false
	}
	return d.Role, true
}

func notify(hooks []func(string), ids ...string) {
	for _, f := range hooks {
		for _, id := range ids {
			f(id)
		}
	}
}

// Revoke は1台だけを無効にする。保存に失敗しても、動いている間は無効のままになる。
func (a *Auth) Revoke(id string) error {
	a.mu.Lock()
	d := a.deviceLocked(id)
	if d == nil {
		a.mu.Unlock()
		return ErrNotFound
	}
	hooks := a.hooks
	defer notify(hooks, id) // 後に登録した Unlock が先に動く
	defer a.mu.Unlock()
	if !d.Revoked {
		d.Revoked = true
		d.Gen++
	}
	a.pair.delivered(id)
	a.pruneLocked()
	a.recordLocked("pc", "端末を失効 "+id)
	return a.saveLocked()
}

func (a *Auth) pruneLocked() {
	n := 0
	for _, d := range a.st.Devices {
		if d.Revoked {
			n++
		}
	}
	a.st.Devices = slices.DeleteFunc(a.st.Devices, func(d Device) bool {
		if d.Revoked && n > maxRevoked {
			n--
			return true
		}
		return false
	})
}

// RevokeAll は元の秘密を作り直し、すべての鍵(端末、アプリ、PC)と登録待ちを無効にする。
func (a *Auth) RevokeAll() error {
	defer a.notifyApps()
	var ids []string
	a.mu.Lock()
	hooks := a.hooks
	defer func() { notify(hooks, ids...) }()
	defer a.mu.Unlock()
	if err := a.newMaster(); err != nil {
		return err
	}
	for i := range a.st.Devices {
		if d := &a.st.Devices[i]; !d.Revoked {
			d.Revoked = true
			d.Gen++
			ids = append(ids, d.ID)
		}
	}
	for i := range a.st.Apps {
		if p := &a.st.Apps[i]; !p.Revoked {
			p.Revoked = true
			p.Gen++
		}
	}
	a.pair = pairing{}
	a.pruneLocked()
	a.recordLocked("pc", "すべての鍵を失効")
	return a.saveLocked()
}

// AppInfo は鍵を発行したことのあるアプリ。
type AppInfo struct {
	ID     string `json:"id"`
	Active bool   `json:"active"`
}

// Apps は鍵を発行したことのあるアプリを返す。
func (a *Auth) Apps() []AppInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []AppInfo{}
	for _, p := range a.st.Apps {
		out = append(out, AppInfo{p.ID, !p.Revoked})
	}
	return out
}

// AppState は、その名前に鍵を発行したことがあるか(issued)と、今も有効か(active)を返す。
func (a *Auth) AppState(id string) (issued, active bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.st.Apps {
		if p.ID == id {
			return true, !p.Revoked
		}
	}
	return false, false
}

// IdentifyApp はアプリが送ってきた鍵を調べる。ours は Orca Port の鍵の形をしているか。
// 形が違うものは、互換クライアントが入れる適当な値なので、無いものとして扱ってよい。
func (a *Auth) IdentifyApp(key string) (id string, ours, ok bool) {
	if !strings.HasPrefix(key, keyPrefix+".") {
		return "", false, false
	}
	id, ok = a.VerifyApp(key)
	return id, true, ok
}

// OnAppsChange はアプリの鍵の発行と失効の後に呼ぶ関数を登録する。
func (a *Auth) OnAppsChange(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appsChanged = append(a.appsChanged, f)
}

func (a *Auth) notifyApps() {
	a.mu.Lock()
	list := slices.Clone(a.appsChanged)
	a.mu.Unlock()
	for _, f := range list {
		f()
	}
}

// IssueAppKey は新しい鍵を発行する。前の鍵は使えなくなる。
func (a *Auth) IssueAppKey(id string) (string, error) {
	if issued, active := a.AppState(id); issued && active {
		if err := a.RevokeApp(id); err != nil {
			return "", err
		}
	}
	key, err := a.AppKey(id)
	a.notifyApps()
	return key, err
}

// AppKey はアプリ用の鍵を返す。失効したアプリには新しい世代の鍵を作る。
func (a *Auth) AppKey(id string) (string, error) {
	if !validID(id) {
		return "", ErrName
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.st.Apps, func(p app) bool { return p.ID == id })
	if i < 0 || a.st.Apps[i].Revoked {
		if i < 0 {
			if len(a.st.Apps) >= maxApps {
				return "", ErrFull
			}
			a.st.Apps = append(a.st.Apps, app{ID: id, Gen: 1})
			i = len(a.st.Apps) - 1
		}
		a.st.Apps[i].Revoked = false
		a.recordLocked("pc", "アプリの鍵を発行 "+id)
		if err := a.saveLocked(); err != nil {
			return "", err
		}
	}
	return formatKey(a.master, kindApp, id, a.st.Apps[i].Gen), nil
}

// VerifyApp はアプリの鍵を確かめてアプリIDを返す。アプリの鍵は管理画面では使えない。
func (a *Auth) VerifyApp(key string) (string, bool) {
	kind, id, gen, ok := parseKey(key)
	if !ok || kind != kindApp {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.st.Apps {
		if p.ID == id {
			return id, !p.Revoked && p.Gen == gen && matches(a.master, key, kindApp, id, gen)
		}
	}
	return "", false
}

// RevokeApp は1つのアプリの鍵だけを無効にする。
func (a *Auth) RevokeApp(id string) error {
	defer a.notifyApps() // 登録の逆順なので、mu を放した後に呼ばれる
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.st.Apps, func(p app) bool { return p.ID == id })
	if i < 0 {
		return ErrNotFound
	}
	if !a.st.Apps[i].Revoked {
		a.st.Apps[i].Revoked = true
		a.st.Apps[i].Gen++
	}
	a.recordLocked("pc", "アプリの鍵を失効 "+id)
	return a.saveLocked()
}

// Record は操作を記録する。action に本文や鍵を入れないこと。
func (a *Auth) Record(actor, action string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recordLocked(actor, action)
}

func (a *Auth) recordLocked(actor, action string) {
	if len(action) > 200 {
		action = strings.ToValidUTF8(action[:200], "")
	}
	a.log = append(a.log, Entry{a.opts.Now(), actor, action})
	a.log = a.log[max(0, len(a.log)-maxLog):]
	if b, err := json.Marshal(a.log); err == nil {
		_ = secret.WriteFile(filepath.Join(a.opts.Dir, logFile), b)
	}
}

// Log は操作の記録を古い順に返す。
func (a *Auth) Log() []Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Entry{}, a.log...)
}
