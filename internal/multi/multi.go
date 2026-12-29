// Package multi は複数の core.Backend を1つに見せる。モデル名で行き先を決める。
package multi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"orcaport/internal/core"
)

type backend struct {
	parts  []core.Backend
	route  map[string]core.Backend
	events chan core.Event
	done   chan struct{}
	wg     sync.WaitGroup
	once   sync.Once
	err    error
}

// New はまとめた Backend を返す。モデル名が重複していれば失敗する。nil は無視する。
func New(parts ...core.Backend) (core.Backend, error) {
	m := &backend{route: map[string]core.Backend{}, events: make(chan core.Event, 16), done: make(chan struct{})}
	for _, p := range parts {
		if p == nil {
			continue
		}
		for _, info := range p.Models() {
			name := info.Spec.Name
			if _, dup := m.route[name]; dup || name == "" {
				return nil, fmt.Errorf("モデル名が空か重複しています: %q", name)
			}
			m.route[name] = p
		}
		m.parts = append(m.parts, p)
	}
	// 送り元ごとに1つずつ中継する。片方が黙っても他方は止まらない。
	for _, p := range m.parts {
		src := p.Events()
		m.wg.Go(func() {
			for {
				select {
				case e, ok := <-src:
					if !ok {
						return
					}
					select {
					case m.events <- e:
					case <-m.done:
						return
					}
				case <-m.done:
					return
				}
			}
		})
	}
	return m, nil
}

func (m *backend) Models() []core.ModelInfo {
	var out []core.ModelInfo
	for _, p := range m.parts {
		out = append(out, p.Models()...)
	}
	return out
}

func (m *backend) pick(model string) (core.Backend, error) {
	if p, ok := m.route[model]; ok {
		return p, nil
	}
	return nil, &core.EngineError{Model: model, Reason: fmt.Sprintf("モデル %q は登録されていません", model)}
}

func (m *backend) Load(ctx context.Context, model string) (time.Duration, error) {
	p, err := m.pick(model)
	if err != nil {
		return 0, err
	}
	return p.Load(ctx, model)
}

func (m *backend) Unload(ctx context.Context, model string) error {
	p, err := m.pick(model)
	if err != nil {
		return err
	}
	return p.Unload(ctx, model)
}

func (m *backend) Do(ctx context.Context, model, path string, header http.Header, body []byte) (*http.Response, error) {
	p, err := m.pick(model)
	if err != nil {
		return nil, err
	}
	return p.Do(ctx, model, path, header, body)
}

func (m *backend) Events() <-chan core.Event { return m.events }

// Close はすべてを並行して閉じ、エラーをまとめて返す。
func (m *backend) Close() error {
	m.once.Do(func() {
		errs := make([]error, len(m.parts))
		var wg sync.WaitGroup
		for i, p := range m.parts {
			wg.Go(func() { errs[i] = p.Close() })
		}
		wg.Wait()
		close(m.done)
		m.wg.Wait()
		close(m.events)
		m.err = errors.Join(errs...)
	})
	return m.err
}
