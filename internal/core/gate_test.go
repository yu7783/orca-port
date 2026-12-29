package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"orcaport/internal/sched"
)

func TestGateStopsAndUnloads(t *testing.T) {
	e, f, _ := setup(t, nil)
	started := make(chan int, 4)
	release := make(chan struct{})
	h := submit(t, e, req("a", sched.Interactive), block(started, release))
	recv(t, started)
	e.SetGate(sched.Gate{LocalStopped: true, Detail: "ゲーム中"})
	for i := 0; ; i++ {
		f.mu.Lock()
		n := f.unloads
		f.mu.Unlock()
		if n == 1 {
			break
		}
		if i > 2000 {
			t.Fatal("モデルが降りない")
		}
		time.Sleep(time.Millisecond)
	}
	if v := e.Snapshot(); !v.Gate.LocalStopped || len(v.Loaded) != 0 || v.Jobs[0].Reason.Detail != "ゲーム中" || v.Jobs[0].Restarts != 0 {
		t.Fatalf("%+v", v)
	}
	close(release)
	e.SetGate(sched.Gate{})
	if res, err := wait(t, h); err != nil || res.State != sched.Done {
		t.Fatal(res, err)
	}
}

func TestCancelledThenPreemptedLeavesNothing(t *testing.T) {
	e, _, _ := setup(t, nil)
	started := make(chan struct{})
	finish := make(chan struct{})
	h := submit(t, e, req("a", sched.Background), func(ctx context.Context, _ int, _ Backend, _ Control) (sched.Result, error) {
		close(started)
		<-ctx.Done()
		<-finish
		return sched.Result{}, context.Cause(ctx)
	})
	recv(t, started)
	h.Cancel()
	e.SetGate(sched.Gate{LocalStopped: true}) // 取り消し済みの実行も止める対象になる
	close(finish)
	if _, err := wait(t, h); !errors.Is(err, ErrCancelled) {
		t.Fatal(err)
	}
	if v := e.Snapshot(); len(v.Jobs) != 0 {
		t.Fatalf("待ち行列に残っている: %+v", v.Jobs)
	}
}

func TestRemoteRunsWhileLocalStopped(t *testing.T) {
	e, f, _ := setup(t, func(c *sched.Config) {
		c.Models = append(c.Models, sched.ModelSpec{Name: "cloud", Slots: 2, Remote: true})
	})
	e.SetGate(sched.Gate{LocalStopped: true})
	local := submit(t, e, req("a", sched.Normal), ok)
	if _, err := wait(t, submit(t, e, req("cloud", sched.Normal), ok)); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	loads := len(f.loads)
	f.mu.Unlock()
	if loads != 0 {
		t.Fatal("クラウドは読み込まない", loads)
	}
	v := e.Snapshot()
	if err := e.ResetClass(v.Version, v.Bundles[0].ID); err != nil {
		t.Fatal(err)
	}
	e.SetGate(sched.Gate{})
	wait(t, local)
}
