package hostmon

import (
	"runtime"
	"sync"
	"time"
)

// KeepAwake は実行中の仕事がある間だけ自動スリープを防ぐ。既定は無効。
// 手動のスリープや蓋を閉じる操作は防げない。
type KeepAwake struct {
	mu            sync.Mutex
	enabled, busy bool
	closed        bool
	ch            chan bool
	done          chan struct{}
	last          bool
}

// NewKeepAwake は無効の状態で作る。
func NewKeepAwake() *KeepAwake { return newKeepAwake(setExecutionState) }

func newKeepAwake(set func(bool)) *KeepAwake {
	k := &KeepAwake{ch: make(chan bool), done: make(chan struct{})}
	go func() {
		// 実行状態はスレッドに結びつくので、固定する。
		runtime.LockOSThread()
		defer close(k.done)
		on := false
		for v := range k.ch {
			on = v
			set(v)
		}
		if on {
			set(false)
		}
		// Unlock せずに終えると、このスレッドは破棄される。
	}()
	return k
}

// SetEnabled は設定の切り替え。
func (k *KeepAwake) SetEnabled(v bool) { k.update(func() { k.enabled = v }) }

// SetBusy は実行中の仕事の有無を伝える。
func (k *KeepAwake) SetBusy(v bool) { k.update(func() { k.busy = v }) }

func (k *KeepAwake) update(f func()) {
	k.mu.Lock()
	defer k.mu.Unlock()
	f()
	if want := k.enabled && k.busy; !k.closed && want != k.last {
		k.last = want
		k.ch <- want
	}
}

// Close は抑止を解いて終わる。
func (k *KeepAwake) Close() {
	k.mu.Lock()
	if !k.closed {
		k.closed = true
		close(k.ch)
	}
	k.mu.Unlock()
	<-k.done
}

// ThermalGate は GPU の温度で、新しい裏方を始めてよいかを判定する。
// Limit 以上で止め、Resume 以下で再開する。並行に呼ばない。
type ThermalGate struct {
	Limit  int // 0以下は無効
	Resume int // 0以下か Limit 以上なら Limit-8

	hot      bool
	lastSeen time.Time
}

// thermalStale の間温度が取れなければ、止め続けない。
const thermalStale = 5 * time.Minute

// Allow は temp(Stats.MaxTemp)を受けて、始めてよいかを返す。
// 温度が取れない間は直前の判定を保つ。一度も熱くなっていなければ許可する。
func (g *ThermalGate) Allow(now time.Time, temp *int) bool {
	if g.Limit <= 0 {
		g.hot = false
		return true
	}
	if temp == nil {
		if g.hot && now.Sub(g.lastSeen) >= thermalStale {
			g.hot = false
		}
		return !g.hot
	}
	g.lastSeen = now
	resume := g.Resume
	if resume <= 0 || resume >= g.Limit {
		resume = g.Limit - 8
	}
	switch {
	case *temp >= g.Limit:
		g.hot = true
	case *temp <= resume:
		g.hot = false
	}
	return !g.hot
}
