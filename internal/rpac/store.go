package rpac

import (
	"slices"
	"sync"
	"time"
)

// Fact は原文に実在した文字列。Key は要約者が重要と挙げたもの。
type Fact struct {
	Text string `json:"text"`
	Key  bool   `json:"key,omitempty"`
}

// Snapshot は会話の先頭 Covered 件(systemを除く)の要約。
// Hash はその先頭列のハッシュなので、中身が1文字でも違う会話には使われない。
type Snapshot struct {
	App          string     `json:"app"`
	Conversation string     `json:"conversation"`
	Hash         string     `json:"hash"`
	Covered      int        `json:"covered"`
	Layers       [][]string `json:"layers"` // [0]が第1層(新しい)。各層内は古い順
	Facts        []Fact     `json:"facts"`
	Applied      bool       `json:"applied"` // 一度でも送信に使ったか
	Updated      time.Time  `json:"updated"`
}

func (s Snapshot) clone() Snapshot {
	s.Facts = slices.Clone(s.Facts)
	layers := make([][]string, len(s.Layers))
	for i, l := range s.Layers {
		layers[i] = slices.Clone(l)
	}
	s.Layers = layers
	return s
}

// Store は要約の保存先。(App, Hash) が主キー。複数の goroutine から呼ばれる。
type Store interface {
	Get(app, hash string) (Snapshot, bool, error)
	Put(s Snapshot) error
	// Delete は会話1つ分を完全に消す。
	Delete(app, conversation string) error
	DeleteApp(app string) error
	// Purge は before より前に更新されたものを消し、件数を返す。
	Purge(before time.Time) (int, error)
}

// MemStore はメモリ上の Store。
type MemStore struct {
	mu sync.Mutex
	m  map[[2]string]Snapshot
}

// NewMemStore は空の MemStore を返す。
func NewMemStore() *MemStore { return &MemStore{m: map[[2]string]Snapshot{}} }

func (s *MemStore) Get(app, hash string) (Snapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[[2]string{app, hash}]
	return v.clone(), ok, nil
}

func (s *MemStore) Put(v Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[[2]string{v.App, v.Hash}] = v.clone()
	return nil
}

func (s *MemStore) remove(match func(Snapshot) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k, v := range s.m {
		if match(v) {
			delete(s.m, k)
			n++
		}
	}
	return n
}

func (s *MemStore) Delete(app, conversation string) error {
	s.remove(func(v Snapshot) bool { return v.App == app && v.Conversation == conversation })
	return nil
}

func (s *MemStore) DeleteApp(app string) error {
	s.remove(func(v Snapshot) bool { return v.App == app })
	return nil
}

func (s *MemStore) Purge(before time.Time) (int, error) {
	return s.remove(func(v Snapshot) bool { return v.Updated.Before(before) }), nil
}
