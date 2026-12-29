package multi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

type fake struct {
	name   string
	events chan core.Event
	err    error
	closed bool
}

func (f *fake) Models() []core.ModelInfo {
	return []core.ModelInfo{{Spec: sched.ModelSpec{Name: f.name}}}
}
func (f *fake) Load(context.Context, string) (time.Duration, error) { return 0, f.err }
func (f *fake) Unload(context.Context, string) error                { return f.err }
func (f *fake) Do(_ context.Context, model, _ string, _ http.Header, _ []byte) (*http.Response, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{Status: f.name}, nil
}
func (f *fake) Events() <-chan core.Event { return f.events }
func (f *fake) Close() error {
	f.closed = true
	close(f.events)
	return f.err
}

func TestMulti(t *testing.T) {
	bad := &fake{name: "a", events: make(chan core.Event), err: errors.New("壊れた")}
	good := &fake{name: "b", events: make(chan core.Event)}
	if _, err := New(good, &fake{name: "b"}); err == nil {
		t.Fatal("重複")
	}
	m, err := New(bad, nil, good)
	if err != nil || len(m.Models()) != 2 {
		t.Fatal(err)
	}
	ctx := context.Background()
	if r, err := m.Do(ctx, "b", "/", nil, nil); err != nil || r.Status != "b" {
		t.Fatal(err)
	}
	var ee *core.EngineError
	if _, err := m.Do(ctx, "x", "/", nil, nil); !errors.As(err, &ee) {
		t.Fatal(err)
	}
	go func() { good.events <- core.Event{Model: "b"} }()
	if e := <-m.Events(); e.Model != "b" {
		t.Fatal(e)
	}
	// 誰も受け取らなくても Close は終わる。
	for range 20 {
		good.events <- core.Event{}
		if len(m.Events()) == cap(m.Events()) {
			break
		}
	}
	if err := m.Close(); err == nil || !bad.closed || !good.closed || m.Close() == nil {
		t.Fatal(err)
	}
	for range m.Events() {
	}
}
