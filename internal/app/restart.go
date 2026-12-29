package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/lease"
)

// Restart は設定を反映するための再起動の依頼。Run がこれを返す。
type Restart struct{ Paused bool }

func (*Restart) Error() string { return "設定を反映するための再起動" }

// Serve は Run を呼び、再起動の依頼があれば設定を読み直して続ける。
func Serve(ctx context.Context, cfg Config, load func() (Config, error), l net.Listener, opts Options) error {
	for {
		err := Run(ctx, cfg, l, opts)
		var again *Restart
		if !errors.As(err, &again) || ctx.Err() != nil {
			if errors.As(err, &again) {
				return nil
			}
			return err
		}
		opts.Paused = again.Paused
		if cfg, err = load(); err != nil {
			return err
		}
		for try := 0; ; try++ {
			if l, err = net.Listen("tcp4", cfg.Addr()); err == nil {
				break
			}
			if try >= 100 {
				return fmt.Errorf("%s で待ち受けし直せません: %w", cfg.Addr(), err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// restarter は、待っている依頼を失わないように終わりを待ってから再起動する。
type restarter struct {
	draining atomic.Bool
	inflight atomic.Int64 // 応答を待っている生成の依頼
	stop     context.CancelCauseFunc

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (r *restarter) close() {
	r.mu.Lock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// generates は新しい仕事を始める依頼か。
func generates(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := r.URL.Path
	switch p {
	case "/completion", "/infill", "/embedding", "/embeddings", "/orca/v1/gpu-leases":
		return true
	}
	return strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/api/")
}

// drainable は依頼を数え、再起動を待っている間は新しいものを断る。
func (a *App) drainable(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !generates(r) {
			next.ServeHTTP(w, r)
			return
		}
		if a.restart.draining.Load() {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"message":"設定を反映するため再起動します。少し待ってからやり直してください","type":"server_error","code":"restarting"}}`)
			return
		}
		a.restart.inflight.Add(1)
		defer a.restart.inflight.Add(-1)
		next.ServeHTTP(w, r)
	})
}

// waiting は再起動の前に終わらせる依頼の数。受付番号の仕事は保存できれば引き継ぐ。
func (a *App) waiting() int {
	leases, jobs := 0, 0
	for _, j := range a.engine.Snapshot().Jobs {
		jobs++
		if lease.Hidden(j.Model) {
			leases++
		}
	}
	n := int(a.restart.inflight.Load()) + leases
	if a.saved == nil || !a.saved.Persistent() {
		n = max(n, jobs)
	}
	return n
}

func (a *App) restartState() admin.RestartState {
	if !a.restart.draining.Load() {
		return admin.RestartState{}
	}
	return admin.RestartState{Pending: true, Waiting: a.waiting()}
}

func (x api) Restart(cancel bool) (admin.RestartState, error) {
	a := x.a
	r := &a.restart
	if !cancel {
		// 壊れた設定で止まってしまわないように、先に確かめる
		if _, err := LoadServeConfig(a.cfg.Path); err != nil {
			return admin.RestartState{}, admin.NewError(400, "config_invalid", err.Error())
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case cancel:
		if r.cancel != nil {
			r.cancel()
			r.cancel = nil
		}
		r.draining.Store(false)
	case r.cancel == nil:
		ctx, stop := context.WithCancel(context.Background())
		r.cancel = stop
		r.draining.Store(true)
		r.wg.Go(func() {
			// 応答を返してから始める
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(300 * time.Millisecond):
				}
				if a.waiting() == 0 {
					r.stop(&Restart{Paused: a.engine.Snapshot().Paused})
					return
				}
				a.broadcast()
			}
		})
	}
	a.broadcast()
	return a.restartState(), nil
}
