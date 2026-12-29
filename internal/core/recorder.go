package core

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// NopRecorder は何も残さない。
type NopRecorder struct{}

func (NopRecorder) Write(Record) {}
func (NopRecorder) Close() error { return nil }

const recordBuffer = 1024

// FileRecorder は1件1行のJSONで追記する。書き込みは裏で行い、
// 詰まった分は捨てて、その件数を {"time":…,"dropped":n} の行で残す。
type FileRecorder struct {
	mu      sync.RWMutex // ch を閉じることと送ることの競合を防ぐ
	closed  bool
	ch      chan Record
	done    chan struct{}
	dropped atomic.Int64
	err     error // done を閉じる前に確定する
}

var _ Recorder = (*FileRecorder)(nil)

// NewFileRecorder は path に追記する。親ディレクトリは必要なら作る。
func NewFileRecorder(path string) (*FileRecorder, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return newRecorder(f, recordBuffer), nil
}

func newRecorder(w io.WriteCloser, buffer int) *FileRecorder {
	r := &FileRecorder{ch: make(chan Record, buffer), done: make(chan struct{})}
	go r.loop(w)
	return r
}

// Write は呼び出し側を待たせない。
func (r *FileRecorder) Write(rec Record) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.closed {
		select {
		case r.ch <- rec:
			return
		default:
		}
	}
	r.dropped.Add(1)
}

// Dropped はこれまでに捨てた件数。
func (r *FileRecorder) Dropped() int64 { return r.dropped.Load() }

func (r *FileRecorder) loop(w io.WriteCloser) {
	defer close(r.done)
	enc := json.NewEncoder(w)
	var reported int64
	report := func() {
		n := r.dropped.Load()
		if n == reported {
			return
		}
		if err := enc.Encode(struct {
			Time    time.Time `json:"time"`
			Dropped int64     `json:"dropped"`
		}{time.Now(), n - reported}); err == nil {
			reported = n
		}
	}
	for rec := range r.ch {
		if err := enc.Encode(rec); err != nil {
			r.dropped.Add(1)
			r.err = err
			// Encoder は一度失敗すると使えない
			enc = json.NewEncoder(w)
			continue
		}
		report()
	}
	report()
	if err := w.Close(); err != nil {
		r.err = err
	}
}

// Close は受け付けた分を書き切ってから閉じる。
func (r *FileRecorder) Close() error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.ch)
	}
	r.mu.Unlock()
	<-r.done
	return r.err
}
