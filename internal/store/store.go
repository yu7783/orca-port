// Package store は受付番号方式の仕事と結果を、再起動や電源断の後も残す。
//
// 変更を加えるメソッドは、ディスクへの同期(Windows では FlushFileBuffers)まで
// 終えてから nil を返す。本文と記録は AES-256-GCM で暗号化し、鍵は DPAPI で守る。
// DPAPI のない OS ではメモリにだけ置く(Persistent が false)。
package store

import (
	"cmp"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrLocked   = errors.New("保存先は別の Orca Port が使っています")
	ErrKey      = errors.New("保存データの鍵を読めません")
	ErrNotFound = errors.New("仕事が見つかりません")
	ErrExists   = errors.New("同じIDの仕事があります")
	ErrState    = errors.New("いまの状態ではできない操作です")
	ErrFull     = errors.New("保存の容量上限を超えます")
	ErrClosed   = errors.New("保存先は閉じられています")
)

// State は仕事の状態。
type State string

const (
	Accepted  State = "accepted"
	Running   State = "running"
	Done      State = "done"
	Failed    State = "failed"
	Cancelled State = "cancelled"
)

// Finished は最終状態かを返す。
func (s State) Finished() bool { return s == Done || s == Failed || s == Cancelled }

// Protector はデータ用の鍵を守る。
type Protector interface {
	Protect([]byte) ([]byte, error)
	Unprotect([]byte) ([]byte, error)
}

// Options は Open の設定。ゼロ値は既定値。
type Options struct {
	Dir         string
	MaxAge      time.Duration // 終了した仕事の保持期限。既定24時間
	MaxBytes    int64         // 本文と結果の合計の上限。既定1GiB
	MaxAttempts int           // 再起動をまたぐ実行の上限。既定3
	Now         func() time.Time
	Protector   Protector // 既定は DPAPI
}

// NewJob は受け付ける仕事。
type NewJob struct {
	ID       string // 512バイト以内
	BundleID string
	App      string
	Params   []byte // 優先度など、本文の外の指定。小さいもの
	Request  []byte // 依頼の本文
}

// Job は仕事の写し。本文は Request と Result で読む。
type Job struct {
	ID          string    `json:"id"`
	BundleID    string    `json:"bundleId,omitempty"`
	App         string    `json:"app,omitempty"`
	Params      []byte    `json:"params,omitempty"`
	State       State     `json:"state"`
	Error       string    `json:"error,omitempty"`
	Attempts    int       `json:"attempts"`
	Order       uint64    `json:"order"` // 受付順
	Created     time.Time `json:"created"`
	Finished    time.Time `json:"finished"`
	RequestSize int64     `json:"requestSize"`
	ResultSize  int64     `json:"resultSize"`
}

// Bundle は束の情報。
type Bundle struct {
	ID       string    `json:"id"`
	App      string    `json:"app,omitempty"`
	Label    string    `json:"label,omitempty"`
	Total    int       `json:"total,omitempty"`
	Priority string    `json:"priority,omitempty"`
	Held     bool      `json:"held,omitempty"`
	Order    int64     `json:"order"` // 並び。小さいほど先
	Updated  time.Time `json:"updated"`
}

// Recovery は Open で見つけた事柄。
type Recovery struct {
	Requeued    []string // 実行中だったので待機に戻した
	GaveUp      []string // 回数の上限で失敗にした
	LostBodies  []string // 本文か結果が失われていて失敗にした
	Damaged     int      // 読めなかった記録の区間
	TornTail    bool     // 末尾が途中で切れていた
	Quarantined []string // 退避したファイル
}

type jobRec struct {
	Job
	ReqBlob string `json:"reqBlob,omitempty"`
	ResBlob string `json:"resBlob,omitempty"`
}

// Store は仕事の保存先。並行に呼んでよい。
type Store struct {
	opts Options
	aead cipher.AEAD // nil ならメモリだけ

	// keyMu は本文を書いている間の鍵の作り直しと終了を防ぐ。mu より先に取る。
	keyMu   sync.RWMutex
	mu      sync.Mutex
	jobs    map[string]*jobRec
	bundles map[string]Bundle
	mem     map[string][]byte // メモリモードの本文
	journal *os.File
	size    int64
	seq     uint64
	order   uint64
	records int
	broken  error
	closed  bool
	unlock  func()
	rec     Recovery
}

const (
	keyName     = "key.bin"
	journalName = "journal.orj"
	blobDir     = "blobs"
	asideDir    = "quarantine"
	reqKind     = "request"
	resKind     = "result"
)

// Open は保存先を開き、前回の状態を復元する。
//
// 鍵を読めない場合は ErrKey を返し、何も変更しない。作り直すには SetAside を使う。
func Open(o Options) (*Store, error) {
	if o.MaxAge <= 0 {
		o.MaxAge = 24 * time.Hour
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 1 << 30
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Protector == nil {
		o.Protector = defaultProtector()
	}
	s := &Store{opts: o, jobs: map[string]*jobRec{}, bundles: map[string]Bundle{}}
	if o.Protector == nil {
		s.mem = map[string][]byte{}
		return s, nil
	}
	if err := os.MkdirAll(s.path(blobDir), 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockFile(s.path("lock"))
	if err != nil {
		return nil, err
	}
	s.unlock = unlock
	if err := s.load(); err != nil {
		if s.journal != nil {
			s.journal.Close()
		}
		unlock()
		return nil, err
	}
	return s, nil
}

// SetAside は開けない保存先の中身を消さずに退避する。閉じている時に呼ぶ。
func SetAside(dir string) (string, error) {
	unlock, err := lockFile(filepath.Join(dir, "lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	to := filepath.Join(dir, asideDir, fmt.Sprintf("all-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(to, 0o700); err != nil {
		return "", err
	}
	for _, name := range []string{keyName, journalName, blobDir} {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(to, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return to, err
		}
	}
	return to, nil
}

// Persistent は再起動後も残るかを返す。
func (s *Store) Persistent() bool { return s.mem == nil }

// Recovery は Open で見つけた事柄を返す。
func (s *Store) Recovery() Recovery {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rec
	r.Quarantined = slices.Clone(r.Quarantined)
	return r
}

func (s *Store) path(elem ...string) string {
	return filepath.Join(append([]string{s.opts.Dir}, elem...)...)
}

func (s *Store) loadKey() error {
	wrapped, err := os.ReadFile(s.path(keyName))
	var key []byte
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if st, err := os.Stat(s.path(journalName)); err == nil && st.Size() > 0 {
			return fmt.Errorf("%w: 鍵のファイルがありません", ErrKey)
		}
		key = make([]byte, 32)
		rand.Read(key)
		if wrapped, err = s.opts.Protector.Protect(key); err != nil {
			return fmt.Errorf("%w: %v", ErrKey, err)
		}
		if err := WriteFileAtomic(s.path(keyName), wrapped); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if key, err = s.opts.Protector.Unprotect(wrapped); err != nil || len(key) != 32 {
			return fmt.Errorf("%w: %v", ErrKey, err)
		}
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	s.aead, err = cipher.NewGCM(block)
	return err
}

func (s *Store) load() error {
	if err := s.loadKey(); err != nil {
		return err
	}
	data, err := os.ReadFile(s.path(journalName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	res := scan(s.aead, data)
	s.rec.Damaged, s.rec.TornTail = res.damaged, res.torn
	for _, r := range res.records {
		s.seq = r.seq
		switch r.kind {
		case recJob:
			j := &jobRec{}
			if json.Unmarshal(r.plain, j) != nil || j.ID != r.id {
				s.rec.Damaged++
				continue
			}
			s.jobs[j.ID] = j
			s.order = max(s.order, j.Order)
		case recJobDelete:
			delete(s.jobs, r.id)
		case recBundle:
			var b Bundle
			if json.Unmarshal(r.plain, &b) != nil || b.ID != r.id {
				s.rec.Damaged++
				continue
			}
			s.bundles[b.ID] = b
		case recBundleDelete:
			delete(s.bundles, r.id)
		}
	}
	damaged := s.rec.Damaged > 0 || s.rec.TornTail
	if damaged {
		// 作り直す前に、元のファイルをそのまま残す。
		to, err := s.asidePath(journalName)
		if err != nil {
			return err
		}
		if err := WriteFileAtomic(to, data); err != nil {
			return err
		}
		s.rec.Quarantined = append(s.rec.Quarantined, to)
	}

	now := s.opts.Now()
	used := map[string]bool{}
	for _, j := range s.jobs {
		lost := !s.blobExists(j.ReqBlob) || !s.blobExists(j.ResBlob)
		switch {
		case lost:
			j.State, j.Error, j.Finished = Failed, "保存した本文が失われました", now
			if !s.blobExists(j.ReqBlob) {
				j.ReqBlob, j.RequestSize = "", 0
			}
			j.ResBlob, j.ResultSize = "", 0
			s.rec.LostBodies = append(s.rec.LostBodies, j.ID)
		case j.State == Running && j.Attempts >= s.opts.MaxAttempts:
			j.State, j.Finished = Failed, now
			j.Error = fmt.Sprintf("実行中の停止が%d回続いたため、やり直しを止めました", j.Attempts)
			s.rec.GaveUp = append(s.rec.GaveUp, j.ID)
		case j.State == Running:
			j.State = Accepted
			s.rec.Requeued = append(s.rec.Requeued, j.ID)
		}
		used[j.ReqBlob], used[j.ResBlob] = true, true
	}

	// 参照のない本文は、受付が完了しなかったもの。記録が壊れていた場合は
	// どれかの仕事のものかもしれないので、消さずに退避する。
	entries, err := os.ReadDir(s.path(blobDir))
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case used[name]:
		case damaged && !strings.HasSuffix(name, ".tmp"):
			s.setAsideBlob(name)
		default:
			os.Remove(s.path(blobDir, name))
		}
	}
	if tmps, err := filepath.Glob(s.path("*.tmp")); err == nil {
		for _, t := range tmps {
			os.Remove(t)
		}
	}
	// まとめ直しで、復元の結果を確定する。
	if err := s.compact(); err != nil {
		return err
	}
	return s.sweep()
}

func (s *Store) asidePath(name string) (string, error) {
	if err := os.MkdirAll(s.path(asideDir), 0o700); err != nil {
		return "", err
	}
	return s.path(asideDir, fmt.Sprintf("%s.%d", name, s.opts.Now().UnixNano())), nil
}

func (s *Store) setAsideBlob(name string) {
	if err := os.MkdirAll(s.path(asideDir), 0o700); err != nil {
		return
	}
	to := s.path(asideDir, name)
	if os.Rename(s.path(blobDir, name), to) == nil {
		s.rec.Quarantined = append(s.rec.Quarantined, to)
	}
}

func (s *Store) blobExists(name string) bool {
	if name == "" {
		return true
	}
	_, err := os.Stat(s.path(blobDir, name))
	return err == nil
}

func blobAAD(id, kind, name string) []byte {
	return []byte("orcaport/blob/v1\x00" + kind + "\x00" + name + "\x00" + id)
}

// writeBlob は本文を保存して名前を返す。ロックは不要。
func (s *Store) writeBlob(id, kind string, data []byte) (string, error) {
	name := rand.Text()
	if s.mem != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mem[name] = slices.Clone(data)
		return name, nil
	}
	out := make([]byte, nonceSize, nonceSize+len(data)+s.aead.Overhead())
	rand.Read(out)
	out = s.aead.Seal(out, out[:nonceSize], data, blobAAD(id, kind, name))
	return name, WriteFileAtomic(s.path(blobDir, name), out)
}

// removeBlob は呼び出し側が mu を持つ。
func (s *Store) removeBlob(name string) {
	switch {
	case name == "":
	case s.mem != nil:
		delete(s.mem, name)
	default:
		// 失敗して残っても、次の Open で参照なしとして消える。
		os.Remove(s.path(blobDir, name))
	}
}

func (s *Store) usable() error {
	if s.closed {
		return ErrClosed
	}
	return s.broken
}

// append は記録を1件書いて同期する。呼び出し側が mu を持つ。
func (s *Store) append(kind recKind, id string, v any) error {
	if err := s.usable(); err != nil {
		return err
	}
	if s.mem != nil {
		return nil
	}
	var plain []byte
	if v != nil {
		var err error
		if plain, err = json.Marshal(v); err != nil {
			return err
		}
	}
	frame := encodeRecord(s.aead, record{s.seq + 1, kind, id, plain})
	_, err := s.journal.Write(frame)
	if err == nil {
		err = s.journal.Sync()
	}
	if err != nil {
		// 同期に失敗した後は何が残ったか分からないので、以後の書き込みを止める。
		s.journal.Truncate(s.size)
		s.broken = fmt.Errorf("保存に失敗しました。再起動するまで受け付けません: %w", err)
		return s.broken
	}
	s.seq++
	s.size += int64(len(frame))
	s.records++
	return nil
}

// maybeCompact は不要な記録が増えたらまとめ直す。失敗しても元の記録は残る。
func (s *Store) maybeCompact() {
	if s.mem == nil && s.records > 4*(len(s.jobs)+len(s.bundles))+256 {
		s.compact()
	}
}

// compact は現在の状態だけを新しいファイルに書き、置き換える。
func (s *Store) compact() error {
	if s.mem != nil {
		return nil
	}
	var out []byte
	seq, n := s.seq, 0
	add := func(kind recKind, id string, v any) error {
		plain, err := json.Marshal(v)
		if err != nil {
			return err
		}
		seq++
		n++
		out = append(out, encodeRecord(s.aead, record{seq, kind, id, plain})...)
		return nil
	}
	for _, b := range s.bundles {
		if err := add(recBundle, b.ID, b); err != nil {
			return err
		}
	}
	for _, j := range s.jobs {
		if err := add(recJob, j.ID, j); err != nil {
			return err
		}
	}
	if s.journal != nil {
		s.journal.Close()
		s.journal = nil
	}
	werr := WriteFileAtomic(s.path(journalName), out)
	f, err := os.OpenFile(s.path(journalName), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		s.broken = fmt.Errorf("記録を開けません: %w", err)
		return s.broken
	}
	s.journal = f
	if werr != nil {
		if st, err := f.Stat(); err == nil {
			s.size = st.Size()
		}
		return werr
	}
	s.seq, s.size, s.records = seq, int64(len(out)), n
	return nil
}

// put は仕事の新しい状態を保存できた場合だけ反映する。
func (s *Store) put(j jobRec) error {
	if err := s.append(recJob, j.ID, &j); err != nil {
		return err
	}
	old := s.jobs[j.ID]
	s.jobs[j.ID] = &j
	if old != nil {
		if old.ReqBlob != j.ReqBlob {
			s.removeBlob(old.ReqBlob)
		}
		if old.ResBlob != j.ResBlob {
			s.removeBlob(old.ResBlob)
		}
	}
	s.maybeCompact()
	return nil
}

func (s *Store) drop(id string) error {
	j := s.jobs[id]
	if err := s.append(recJobDelete, id, nil); err != nil {
		return err
	}
	delete(s.jobs, id)
	s.removeBlob(j.ReqBlob)
	s.removeBlob(j.ResBlob)
	s.maybeCompact()
	return nil
}

func (s *Store) total() (n int64) {
	for _, j := range s.jobs {
		n += j.RequestSize + j.ResultSize
	}
	return n
}

// finishedJobs は終了した仕事を古い順に返す。
func (s *Store) finishedJobs() []*jobRec {
	var out []*jobRec
	for _, j := range s.jobs {
		if j.State.Finished() {
			out = append(out, j)
		}
	}
	slices.SortFunc(out, func(a, b *jobRec) int {
		return cmp.Or(a.Finished.Compare(b.Finished), cmp.Compare(a.Order, b.Order))
	})
	return out
}

// makeRoom は need バイトが入るまで古い終了済みの仕事を捨てる。
// 未完了の仕事は捨てない。keep も残す。
func (s *Store) makeRoom(need int64, keep string) error {
	total := s.total()
	if total+need <= s.opts.MaxBytes {
		return nil
	}
	var victims []string
	for _, j := range s.finishedJobs() {
		if j.ID == keep || total+need <= s.opts.MaxBytes {
			continue
		}
		total -= j.RequestSize + j.ResultSize
		victims = append(victims, j.ID)
	}
	if total+need > s.opts.MaxBytes {
		return ErrFull
	}
	for _, id := range victims {
		if err := s.drop(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) sweep() error {
	now := s.opts.Now()
	for _, j := range s.finishedJobs() {
		if now.Sub(j.Finished) < s.opts.MaxAge {
			break
		}
		if err := s.drop(j.ID); err != nil {
			return err
		}
	}
	used := map[string]bool{}
	for _, j := range s.jobs {
		used[j.BundleID] = true
	}
	for id, b := range s.bundles {
		if !used[id] && now.Sub(b.Updated) >= s.opts.MaxAge {
			if err := s.append(recBundleDelete, id, nil); err != nil {
				return err
			}
			delete(s.bundles, id)
		}
	}
	return nil
}

// Sweep は保持期限を過ぎた仕事と束を消す。定期的に呼ぶ。
func (s *Store) Sweep() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	return s.sweep()
}

// Accept は仕事を保存する。nil が返ってから「受付済み」と答えること。
func (s *Store) Accept(n NewJob) error {
	if n.ID == "" || len(n.ID) > 512 {
		return errors.New("仕事のIDは1〜512バイトにしてください")
	}
	size := int64(len(n.Request))
	if size > s.opts.MaxBytes {
		return ErrFull
	}
	s.keyMu.RLock()
	defer s.keyMu.RUnlock()
	name, err := s.writeBlob(n.ID, reqKind, n.Request)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.usable()
	if err == nil && s.jobs[n.ID] != nil {
		err = ErrExists
	}
	if err == nil {
		err = s.makeRoom(size, "")
	}
	if err == nil {
		s.order++
		err = s.put(jobRec{Job: Job{ID: n.ID, BundleID: n.BundleID, App: n.App, Params: slices.Clone(n.Params),
			State: Accepted, Order: s.order, Created: s.opts.Now(), RequestSize: size}, ReqBlob: name})
	}
	// 記録の書き込みに失敗した場合は、残ったかもしれないので本文を消さない。
	if err != nil && s.broken == nil {
		s.removeBlob(name)
	}
	return err
}

// change は from のいずれかの状態の仕事を書き換える。
func (s *Store) change(id string, edit func(*jobRec), from ...State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	old := s.jobs[id]
	if old == nil {
		return ErrNotFound
	}
	if !slices.Contains(from, old.State) {
		return fmt.Errorf("%w(%s)", ErrState, old.State)
	}
	j := *old
	edit(&j)
	return s.put(j)
}

// Start は実行開始を記録する。nil の後で実行する。二重の実行は ErrState。
func (s *Store) Start(id string) error {
	return s.change(id, func(j *jobRec) { j.State = Running; j.Attempts++ }, Accepted)
}

// Requeue は割り込みなどで待機に戻す。実行回数には数えない。
func (s *Store) Requeue(id string) error {
	return s.change(id, func(j *jobRec) { j.State = Accepted; j.Attempts = max(j.Attempts-1, 0) }, Running)
}

// Fail は理由つきの失敗にする。本文は再実行のために残す。
func (s *Store) Fail(id, reason string) error {
	return s.change(id, func(j *jobRec) {
		j.State, j.Error, j.Finished = Failed, reason, s.opts.Now()
	}, Accepted, Running)
}

// Cancel は取り消しにする。
func (s *Store) Cancel(id string) error {
	return s.change(id, func(j *jobRec) { j.State, j.Finished = Cancelled, s.opts.Now() }, Accepted, Running)
}

// Retry は失敗した仕事を待機に戻す。
func (s *Store) Retry(id string) error {
	s.mu.Lock()
	lost := s.jobs[id] != nil && s.jobs[id].ReqBlob == ""
	s.mu.Unlock()
	if lost {
		return fmt.Errorf("%w: 本文がないため再実行できません", ErrState)
	}
	return s.change(id, func(j *jobRec) {
		j.State, j.Error, j.Attempts, j.Finished = Accepted, "", 0, time.Time{}
	}, Failed)
}

// Finish は結果を保存して完了にする。依頼の本文は消す。
// 結果が容量に入らない場合は失敗として記録し、ErrFull を返す。
func (s *Store) Finish(id string, result []byte) error {
	s.keyMu.RLock()
	defer s.keyMu.RUnlock()
	name, err := s.writeBlob(id, resKind, result)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = func() error {
		if err := s.usable(); err != nil {
			return err
		}
		old := s.jobs[id]
		if old == nil {
			return ErrNotFound
		}
		if old.State.Finished() {
			return fmt.Errorf("%w(%s)", ErrState, old.State)
		}
		j := *old
		j.Finished = s.opts.Now()
		// この仕事の依頼の本文は完了で消えるので、その分は空きになる。
		if err := s.makeRoom(int64(len(result))-old.RequestSize, id); err != nil {
			if errors.Is(err, ErrFull) {
				j.State, j.Error = Failed, "結果が保存の容量上限を超えました"
				if perr := s.put(j); perr != nil {
					return perr
				}
			}
			return err
		}
		j.State, j.ResBlob, j.ResultSize = Done, name, int64(len(result))
		j.ReqBlob, j.RequestSize = "", 0
		return s.put(j)
	}()
	if err != nil && s.broken == nil {
		s.removeBlob(name)
	}
	return err
}

// Get は仕事の状態を返す。
func (s *Store) Get(id string) (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || j.State.Finished() && s.opts.Now().Sub(j.Finished) >= s.opts.MaxAge {
		return Job{}, false
	}
	out := j.Job
	out.Params = slices.Clone(out.Params)
	return out, true
}

// Jobs はすべての仕事を受付順に返す。
func (s *Store) Jobs() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		c := j.Job
		c.Params = slices.Clone(c.Params)
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Job) int { return cmp.Compare(a.Order, b.Order) })
	return out
}

// Request は依頼の本文を返す。完了した仕事にはない。
func (s *Store) Request(id string) ([]byte, error) { return s.body(id, reqKind) }

// Result は完了した仕事の結果を返す。
func (s *Store) Result(id string) ([]byte, error) { return s.body(id, resKind) }

func (s *Store) body(id, kind string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	j := s.jobs[id]
	if j == nil {
		return nil, ErrNotFound
	}
	name := j.ReqBlob
	if kind == resKind {
		name = j.ResBlob
	}
	if name == "" {
		return nil, ErrState
	}
	if s.mem != nil {
		return slices.Clone(s.mem[name]), nil
	}
	raw, err := os.ReadFile(s.path(blobDir, name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err // 一時的な失敗かもしれないので、仕事は変えない
	}
	if err == nil && len(raw) >= nonceSize {
		if plain, err := s.aead.Open(nil, raw[:nonceSize], raw[nonceSize:], blobAAD(id, kind, name)); err == nil {
			return plain, nil
		}
	}
	s.setAsideBlob(name)
	c := *j
	c.State, c.Error, c.Finished = Failed, "保存した本文が壊れています", s.opts.Now()
	if kind == reqKind {
		c.ReqBlob, c.RequestSize = "", 0
	}
	c.ResBlob, c.ResultSize = "", 0
	return nil, errors.Join(ErrCorrupt, s.put(c))
}

// Delete は仕事を本文ごと消し、記録もまとめ直して痕跡を残さない。
// 実行中の仕事は先に取り消すこと。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	if s.jobs[id] == nil {
		return ErrNotFound
	}
	if err := s.drop(id); err != nil {
		return err
	}
	return s.compact()
}

// Purge はすべての仕事、束、退避ファイル、鍵を消して作り直す。
func (s *Store) Purge() error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	clear(s.jobs)
	clear(s.bundles)
	if s.mem != nil {
		clear(s.mem)
		return nil
	}
	if s.journal != nil {
		s.journal.Close()
		s.journal = nil
	}
	s.broken = errors.New("削除の途中で失敗しました。再起動してください")
	// 記録を先に消す。途中で落ちても、消した仕事は戻らない。
	for _, name := range []string{journalName, blobDir, asideDir, keyName} {
		if err := os.RemoveAll(s.path(name)); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.path(blobDir), 0o700); err != nil {
		return err
	}
	if err := s.loadKey(); err != nil {
		return err
	}
	s.broken, s.seq = nil, 0
	return s.compact()
}

// PutBundle は束の情報を保存する。
func (s *Store) PutBundle(b Bundle) error {
	if b.ID == "" || len(b.ID) > 512 {
		return errors.New("束のIDは1〜512バイトにしてください")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b.Updated = s.opts.Now()
	if err := s.append(recBundle, b.ID, b); err != nil {
		return err
	}
	s.bundles[b.ID] = b
	s.maybeCompact()
	return nil
}

// DeleteBundle は束の情報を消す。仕事は残る。
func (s *Store) DeleteBundle(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.append(recBundleDelete, id, nil); err != nil {
		return err
	}
	delete(s.bundles, id)
	return nil
}

// Bundles は束を並び順に返す。
func (s *Store) Bundles() []Bundle {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Bundle, 0, len(s.bundles))
	for _, b := range s.bundles {
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b Bundle) int {
		return cmp.Or(cmp.Compare(a.Order, b.Order), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// Close は保存先を閉じる。
func (s *Store) Close() error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var err error
	if s.journal != nil {
		err = s.journal.Close()
	}
	if s.unlock != nil {
		s.unlock()
	}
	return err
}
