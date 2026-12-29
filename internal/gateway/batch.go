package gateway

import (
	"context"
	"errors"
	"time"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// Batcher は割引の一括処理。*cloud.Batcher がそのまま使える。
type Batcher interface {
	Submit(ctx context.Context, job cloud.BatchJob) (cloud.BatchRecord, error)
	Refresh(ctx context.Context, key string) (cloud.BatchRecord, error)
	Results(ctx context.Context, key string) ([]cloud.BatchResult, error)
	Cancel(ctx context.Context, key string) error
	Discard(key string) error
}

var _ Batcher = (*cloud.Batcher)(nil)

// batchHandle は順番待ちの枠を使わずに、一括処理の完了を待つ仕事。
type batchHandle struct {
	id     string
	cancel context.CancelCauseFunc
	done   chan struct{}
	res    sched.Result
	err    error
}

func (h *batchHandle) ID() string { return h.id }
func (h *batchHandle) Cancel()    { h.cancel(core.ErrCancelled) }
func (h *batchHandle) Wait(ctx context.Context) (sched.Result, error) {
	select {
	case <-h.done:
		return h.res, h.err
	case <-ctx.Done():
		return sched.Result{}, ctx.Err()
	}
}

func (g *Gateway) batchable(app string, p orcaParams) bool {
	pol := g.policy(app, p.Key)
	return g.opts.Batcher != nil && g.remote(p.Model) && pol.Batch && pol.AllowExternal &&
		p.Class != nil && *p.Class == sched.Background
}

// startBatch は一括処理で実行する。回せないと断られた場合は normal で順番待ちに積む。
func (g *Gateway) startBatch(id, engineID, app string, p orcaParams, body []byte,
	deliver func([]byte), normal func() (core.Handle, error)) core.Handle {
	ctx, cancel := context.WithCancelCause(g.root)
	h := &batchHandle{id: engineID, cancel: cancel, done: make(chan struct{})}
	g.orca.wg.Add(1)
	go func() {
		defer g.orca.wg.Done()
		defer close(h.done)
		defer cancel(nil)
		h.res, h.err = g.runBatch(ctx, id, app, p, body, deliver)
		if errors.Is(h.err, cloud.ErrNotAllowed) {
			inner, err := normal()
			if err != nil {
				h.res, h.err = sched.Result{State: sched.Failed, Err: err.Error()}, err
				return
			}
			stop := context.AfterFunc(ctx, func() {
				if context.Cause(ctx) == core.ErrCancelled {
					inner.Cancel()
				}
			})
			defer stop()
			h.res, h.err = inner.Wait(context.Background())
		}
	}()
	return h
}

func (g *Gateway) runBatch(ctx context.Context, id, app string, p orcaParams, body []byte, deliver func([]byte)) (sched.Result, error) {
	b := g.opts.Batcher
	fail := func(err error) (sched.Result, error) {
		switch cause := context.Cause(ctx); {
		case cause != nil:
			return sched.Result{State: sched.Cancelled}, cause
		}
		return sched.Result{State: sched.Failed, Err: err.Error()}, err
	}
	if err := g.orca.st.Start(id); err != nil {
		return fail(errors.New("実行の開始を保存できません: " + err.Error()))
	}
	// 仕事の番号を Key にする。送ったか分からない記録が残る場合は、再実行しても送り直さない。
	key := id
	pol := g.policy(app, p.Key)
	rec, err := b.Submit(ctx, cloud.BatchJob{Key: key, App: app, Bundle: p.Key, Model: p.Model, Background: true,
		AllowExternal: pol.AllowExternal && pol.Batch, Requests: []cloud.BatchRequest{{ID: key, Body: body}}})
	if err != nil {
		return fail(err)
	}
	t := time.NewTicker(g.opts.BatchPoll)
	defer t.Stop()
	for rec.State != cloud.BatchEnded && rec.State != cloud.BatchFetched {
		select {
		case <-ctx.Done():
			if context.Cause(ctx) == core.ErrCancelled {
				c, stop := context.WithTimeout(context.Background(), 30*time.Second)
				defer stop()
				b.Cancel(c, rec.Key)
			}
			return fail(ctx.Err())
		case <-t.C:
		}
		// 一時的な失敗は次の回で確かめ直す。
		if next, err := b.Refresh(ctx, rec.Key); err == nil {
			rec = next
		}
	}
	list, err := b.Results(ctx, rec.Key)
	if err != nil {
		return fail(err)
	}
	if len(list) != 1 || list[0].Status != "succeeded" || list[0].Body == nil {
		b.Discard(rec.Key)
		return fail(errors.New("一括処理の仕事が成功しませんでした"))
	}
	deliver(list[0].Body)
	b.Discard(rec.Key)
	return sched.Result{State: sched.Done}, nil
}
