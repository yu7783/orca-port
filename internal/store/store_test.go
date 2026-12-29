package store

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// fakeProtector はテスト専用。鍵を守らない。
type fakeProtector struct{}

func (fakeProtector) Protect(b []byte) ([]byte, error) { return append([]byte("k:"), b...), nil }
func (fakeProtector) Unprotect(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, []byte("k:")) {
		return nil, errors.New("bad")
	}
	return b[2:], nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func open(t *testing.T, o Options) *Store {
	t.Helper()
	if o.Protector == nil {
		o.Protector = fakeProtector{}
	}
	s, err := Open(o)
	must(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func accept(t *testing.T, s *Store, id, body string) {
	t.Helper()
	must(t, s.Accept(NewJob{ID: id, BundleID: "b", App: "app", Request: []byte(body)}))
}

func state(t *testing.T, s *Store, id string) State {
	t.Helper()
	j, ok := s.Get(id)
	if !ok {
		t.Fatalf("%s がない", id)
	}
	return j.State
}

func TestRestore(t *testing.T) {
	o := Options{Dir: t.TempDir(), MaxAttempts: 2}
	s := open(t, o)
	for _, id := range []string{"wait", "run", "done", "fail", "cancel"} {
		accept(t, s, id, "秘密の本文 "+id)
	}
	must(t, s.Start("run"))
	must(t, s.Start("done"))
	must(t, s.Finish("done", []byte("秘密の結果")))
	must(t, s.Fail("fail", "理由"))
	must(t, s.Cancel("cancel"))
	must(t, s.PutBundle(Bundle{ID: "b", Priority: "background", Held: true, Order: 3}))
	if err := s.Start("done"); !errors.Is(err, ErrState) {
		t.Fatal(err)
	}
	if err := s.Accept(NewJob{ID: "wait"}); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	if _, err := Open(Options{Dir: o.Dir, Protector: fakeProtector{}}); !errors.Is(err, ErrLocked) {
		t.Fatal("二重起動:", err)
	}
	filepath.WalkDir(o.Dir, func(p string, d fs.DirEntry, _ error) error {
		if !d.IsDir() && d.Name() != "lock" {
			b, err := os.ReadFile(p)
			must(t, err)
			if bytes.Contains(b, []byte("秘密")) {
				t.Error("平文が残っている:", p)
			}
		}
		return nil
	})
	must(t, s.Close())

	s = open(t, o)
	for id, want := range map[string]State{"wait": Accepted, "run": Accepted, "done": Done, "fail": Failed, "cancel": Cancelled} {
		if got := state(t, s, id); got != want {
			t.Errorf("%s: %s", id, got)
		}
	}
	if b, err := s.Result("done"); err != nil || string(b) != "秘密の結果" {
		t.Fatal(string(b), err)
	}
	if b, err := s.Request("run"); err != nil || string(b) != "秘密の本文 run" {
		t.Fatal(string(b), err)
	}
	if b := s.Bundles(); len(b) != 1 || !b[0].Held || b[0].Order != 3 {
		t.Fatal(b)
	}
	// 2回目の中断で上限。
	must(t, s.Start("run"))
	must(t, s.Close())
	s = open(t, o)
	if j, _ := s.Get("run"); j.State != Failed || j.Error == "" {
		t.Fatal(j)
	}
	must(t, s.Retry("run"))
	must(t, s.Start("run"))
	must(t, s.Requeue("run"))
	if j, _ := s.Get("run"); j.Attempts != 0 {
		t.Fatal(j)
	}
}

// 任意の位置の切断と、任意の1バイトの破損で、他の記録が残ること。
func TestScanDamage(t *testing.T) {
	block, _ := aes.NewCipher(make([]byte, 32))
	aead, _ := cipher.NewGCM(block)
	var data []byte
	var ends []int
	for i := 1; i <= 5; i++ {
		data = append(data, encodeRecord(aead, record{uint64(i), recJob, fmt.Sprint("id", i), []byte("body")})...)
		ends = append(ends, len(data))
	}
	for n := range len(data) + 1 {
		want := 0
		for _, e := range ends {
			if e <= n {
				want++
			}
		}
		r := scan(aead, data[:n])
		whole := n == 0 || want > 0 && ends[want-1] == n
		if len(r.records) != want || r.damaged != 0 || r.torn == whole {
			t.Fatalf("切断 %d: %d件 damaged=%d torn=%v", n, len(r.records), r.damaged, r.torn)
		}
	}
	for i := range data {
		bad := bytes.Clone(data)
		bad[i] ^= 0x40
		r := scan(aead, bad)
		if len(r.records) != 4 || r.damaged == 0 && !r.torn {
			t.Fatalf("破損 %d: %d件 %+v", i, len(r.records), r.damaged)
		}
	}
	// 古い記録の貼り戻し。
	r := scan(aead, append(bytes.Clone(data), data[:ends[0]]...))
	if len(r.records) != 5 || r.damaged != 1 {
		t.Fatal("貼り戻し", len(r.records), r.damaged)
	}
}

func TestDamagedJournalOpen(t *testing.T) {
	o := Options{Dir: t.TempDir()}
	s := open(t, o)
	accept(t, s, "a", "1")
	accept(t, s, "b", "2")
	accept(t, s, "c", "3")
	must(t, s.Close())
	path := filepath.Join(o.Dir, journalName)
	data, err := os.ReadFile(path)
	must(t, err)
	size, _ := frameAt(data)
	data[size+headerSize+20] ^= 1 // 2件目
	data = append(data, "ORJ1 途中"...)
	must(t, os.WriteFile(path, data, 0o600))

	s = open(t, o)
	r := s.Recovery()
	if len(s.Jobs()) != 2 || r.Damaged != 1 || !r.TornTail || len(r.Quarantined) != 2 {
		t.Fatalf("%d %+v", len(s.Jobs()), r)
	}
	kept, err := os.ReadFile(r.Quarantined[0])
	if err != nil || !bytes.Equal(kept, data) {
		t.Fatal("元の記録が残っていない", err)
	}
	accept(t, s, "d", "4")
	must(t, s.Close())
	s = open(t, o)
	if r := s.Recovery(); len(s.Jobs()) != 3 || r.Damaged != 0 || r.TornTail {
		t.Fatalf("%+v", r)
	}
}

func TestSwappedBody(t *testing.T) {
	o := Options{Dir: t.TempDir()}
	s := open(t, o)
	accept(t, s, "a", "aaaa")
	accept(t, s, "b", "bbbb")
	a, b := s.path(blobDir, s.jobs["a"].ReqBlob), s.path(blobDir, s.jobs["b"].ReqBlob)
	raw, err := os.ReadFile(b)
	must(t, err)
	must(t, os.WriteFile(a, raw, 0o600))
	if _, err := s.Request("a"); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	if state(t, s, "a") != Failed {
		t.Fatal("失敗になっていない")
	}
	if err := s.Retry("a"); !errors.Is(err, ErrState) {
		t.Fatal(err)
	}
	must(t, os.Remove(b))
	must(t, s.Close())
	s = open(t, o)
	if state(t, s, "b") != Failed || len(s.Recovery().LostBodies) != 1 {
		t.Fatalf("%+v", s.Recovery())
	}
}

func TestKeyProblem(t *testing.T) {
	o := Options{Dir: t.TempDir(), Protector: fakeProtector{}}
	s := open(t, o)
	accept(t, s, "a", "1")
	must(t, s.Close())
	must(t, os.WriteFile(filepath.Join(o.Dir, keyName), []byte("x"), 0o600))
	if _, err := Open(o); !errors.Is(err, ErrKey) {
		t.Fatal(err)
	}
	must(t, os.Remove(filepath.Join(o.Dir, keyName)))
	if _, err := Open(o); !errors.Is(err, ErrKey) {
		t.Fatal(err)
	}
	to, err := SetAside(o.Dir)
	must(t, err)
	if _, err := os.Stat(filepath.Join(to, journalName)); err != nil {
		t.Fatal(err)
	}
	if s = open(t, o); len(s.Jobs()) != 0 {
		t.Fatal("空でない")
	}
}

func TestLimits(t *testing.T) {
	for _, mode := range []string{"disk", "memory"} {
		t.Run(mode, func(t *testing.T) {
			c := newClock()
			o := Options{Dir: t.TempDir(), MaxBytes: 100, MaxAge: time.Hour, Now: c.now}
			s := open(t, o)
			if mode == "memory" {
				// DPAPI のない OS と同じ状態にする。
				s.Close()
				s = &Store{opts: s.opts, jobs: map[string]*jobRec{}, bundles: map[string]Bundle{}, mem: map[string][]byte{}}
				if s.Persistent() {
					t.Fatal("persistent")
				}
			}
			body := func(n int) []byte { return make([]byte, n) }
			must(t, s.Accept(NewJob{ID: "a", Request: body(10)}))
			must(t, s.Finish("a", body(60)))
			c.add(time.Minute)
			must(t, s.Accept(NewJob{ID: "b", Request: body(30)}))
			must(t, s.Accept(NewJob{ID: "c", Request: body(40)})) // a が追い出される
			if _, ok := s.Get("a"); ok {
				t.Fatal("a が残っている")
			}
			if err := s.Accept(NewJob{ID: "d", Request: body(40)}); !errors.Is(err, ErrFull) {
				t.Fatal(err)
			}
			if err := s.Finish("b", body(90)); !errors.Is(err, ErrFull) {
				t.Fatal(err)
			}
			if state(t, s, "b") != Failed || state(t, s, "c") != Accepted {
				t.Fatal("状態")
			}
			c.add(time.Hour)
			must(t, s.Sweep())
			if j := s.Jobs(); len(j) != 1 || j[0].ID != "c" {
				t.Fatal(j)
			}
			must(t, s.Delete("c"))
			if len(s.Jobs()) != 0 {
				t.Fatal("削除")
			}
			must(t, s.Accept(NewJob{ID: "e"}))
			must(t, s.Purge())
			must(t, s.Accept(NewJob{ID: "f"}))
			if len(s.Jobs()) != 1 {
				t.Fatal("purge")
			}
		})
	}
}

func TestLargeResultAndCompaction(t *testing.T) {
	o := Options{Dir: t.TempDir()}
	s := open(t, o)
	big := bytes.Repeat([]byte("x"), 40<<20)
	accept(t, s, "big", "q")
	must(t, s.Finish("big", big))
	for i := range 300 {
		must(t, s.PutBundle(Bundle{ID: "b", Order: int64(i)}))
	}
	if s.records > 270 {
		t.Fatal("まとめ直されていない", s.records)
	}
	must(t, s.Close())
	s = open(t, o)
	if b, err := s.Result("big"); err != nil || !bytes.Equal(b, big) {
		t.Fatal(len(b), err)
	}
	if s.Bundles()[0].Order != 299 {
		t.Fatal("束")
	}
}

func TestConcurrent(t *testing.T) {
	o := Options{Dir: t.TempDir()}
	s := open(t, o)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for k := range 10 {
				id := fmt.Sprint(i, "-", k)
				for _, err := range []error{s.Accept(NewJob{ID: id, Request: []byte(id)}), s.Start(id), s.Finish(id, []byte(id))} {
					if err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	wg.Wait()
	must(t, s.Close())
	s = open(t, o)
	for _, j := range s.Jobs() {
		if b, err := s.Result(j.ID); err != nil || string(b) != j.ID {
			t.Fatal(j.ID, err)
		}
	}
	if len(s.Jobs()) != 80 || s.Recovery().Damaged != 0 {
		t.Fatal(len(s.Jobs()))
	}
}

func TestDPAPI(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows のみ")
	}
	p := defaultProtector()
	key := []byte("0123456789abcdef0123456789abcdef")
	w, err := p.Protect(key)
	must(t, err)
	if bytes.Contains(w, key) {
		t.Fatal("平文")
	}
	got, err := p.Unprotect(w)
	must(t, err)
	if !bytes.Equal(got, key) {
		t.Fatal("不一致")
	}
	w[len(w)-1] ^= 1
	if _, err := p.Unprotect(w); err == nil {
		t.Fatal("改ざんを検出しない")
	}
}

func TestSaveJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	var v map[string]int
	if err := LoadJSON(path, &v); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if err := SaveJSON(path, map[string]int{"n": i}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	must(t, LoadJSON(path, &v))
	raw, _ := os.ReadFile(path)
	raw[len(raw)-3] ^= 1
	must(t, os.WriteFile(path, raw, 0o600))
	if err := LoadJSON(path, &v); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(path + ".corrupt-*"); len(m) != 1 {
		t.Fatal("退避", m)
	}
}
