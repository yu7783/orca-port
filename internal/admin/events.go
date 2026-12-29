package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"orcaport/internal/hostmon"
)

// events は状態(state)、GPU(gpu)、接続維持(ping)を Server-Sent Events で送る。
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	changed, stop := s.e.Subscribe()
	defer stop()
	// 裏に回った画面は ?gpu=0 で接続し直すと、GPUの測定を頼まない
	var gpu <-chan hostmon.Stats
	if r.URL.Query().Get("gpu") != "0" {
		ch, leave := s.opts.Sampler.Subscribe()
		defer leave()
		gpu = ch
	}
	var extra <-chan struct{}
	if s.opts.API != nil {
		ch, leave := s.opts.API.Watch()
		defer leave()
		extra = ch
	}

	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event string, v any) bool {
		data, err := json.Marshal(v)
		if err != nil {
			return false
		}
		// 読まない相手を待ち続けない。期限を設定できない実装ではそのまま書く。
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	var version int64
	sendState := func() bool {
		v := s.state(r)
		version = v.Snapshot.Version
		return send("state", v)
	}
	if !sendState() {
		return
	}

	beat := time.NewTicker(s.opts.Heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.opts.Done:
			return
		case _, ok := <-changed:
			if !ok {
				return
			}
			// 続く変化はまとめて1回で送る
			select {
			case <-time.After(s.opts.MinInterval):
			case <-r.Context().Done():
				return
			}
			select {
			case <-changed:
			default:
			}
			if !sendState() {
				return
			}
		case <-extra:
			if !sendState() {
				return
			}
		case g := <-gpu:
			if !send("gpu", gpuOf(g)) {
				return
			}
		case <-beat.C:
			// 通知のない時間経過の変化(束の終了など)もここで拾う
			if s.e.Snapshot().Version != version && !sendState() {
				return
			}
			if !send("ping", struct{}{}) {
				return
			}
		}
	}
}
