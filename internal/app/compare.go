package app

import (
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/cloud"
	"orcaport/internal/gateway"
)

const maxCompares = 20

type compareState struct {
	view     admin.Compare // 変わらない項目
	trial    *gateway.Trial
	approved bool
	choice   string
}

type compares struct {
	mu   sync.Mutex
	list []*compareState
}

func (c *compares) find(id string) *compareState {
	i := slices.IndexFunc(c.list, func(s *compareState) bool { return s.view.ID == id })
	if i < 0 {
		return nil
	}
	return c.list[i]
}

var errNoCompare = admin.NewError(404, "not_found", "比較が見つかりません")

func compareError(err error) error {
	var limit *cloud.LimitError
	switch {
	case errors.As(err, &limit):
		return admin.NewError(409, "budget_exceeded", limit.Reason)
	case errors.Is(err, gateway.ErrNoSamples):
		return admin.NewError(409, "no_samples", err.Error())
	case errors.Is(err, gateway.ErrNoExternal):
		return admin.NewError(403, "external_not_allowed", err.Error())
	case errors.Is(err, gateway.ErrNotCloudModel):
		return admin.NewError(400, "invalid", err.Error())
	}
	return admin.NewError(409, "conflict", err.Error())
}

func side(s cloud.Side) admin.CompareSide {
	v := admin.CompareSide{Done: s.Done, Content: strings.TrimSpace(s.Content + "\n" + s.ToolCalls), Error: s.Err, Ms: s.Elapsed.Milliseconds()}
	if s.Cost != nil {
		v.Cost = moneyPtr(money(*s.Cost))
	}
	return v
}

func span(r *cloud.Range, scale float64) *admin.Span {
	if r == nil {
		return nil
	}
	return &admin.Span{Min: float64(r.Min) / scale, Max: float64(r.Max) / scale}
}

// show は今の進み具合を画面の形にする。
func (c *compareState) show() admin.Compare {
	v := c.view
	r := c.trial.Report()
	v.Items = []admin.CompareItem{}
	for _, it := range r.Items {
		v.Items = append(v.Items, admin.CompareItem{ID: it.ID, Local: side(it.Local), Cloud: side(it.Cloud)})
	}
	v.Remaining, v.Choice = r.Remaining, c.choice
	v.LocalMs, v.CloudMs = span(r.LocalTime, float64(time.Millisecond)), span(r.CloudTime, float64(time.Millisecond))
	v.CloudCost = span(r.CloudCost, 1e6)
	v.State = "draft"
	if c.approved {
		v.State = "running"
		select {
		case <-c.trial.Done():
			v.State = "done"
		default:
		}
	}
	if r.Expired {
		v.State = "expired"
	}
	return v
}

func (x api) CreateCompare(q admin.CompareRequest) (admin.Compare, error) {
	a := x.a
	if a.cloud == nil || !a.cloudEnabled() {
		return admin.Compare{}, admin.NewError(409, "cloud_disabled", "クラウドは無効です。設定で有効にしてください")
	}
	local := ""
	for _, b := range a.engine.Snapshot().Bundles {
		if b.ID == q.BundleID {
			local = b.Model
		}
	}
	if local == "" {
		return admin.Compare{}, admin.NewError(404, "not_found", "束が見つかりません")
	}
	t, err := a.gw.NewTrial(q.BundleID, q.CloudModel, min(max(q.Samples, 0), 5))
	if err != nil {
		return admin.Compare{}, compareError(err)
	}
	s := &compareState{trial: t, view: admin.Compare{ID: "c-" + rand.Text(), BundleID: q.BundleID, LocalModel: local,
		CloudModel: q.CloudModel, Currency: a.ledger.Currency()}}
	if v, ok := t.Estimate(); ok {
		s.view.Estimate = moneyPtr(money(v))
	}
	c := &a.compare
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, s)
	if len(c.list) > maxCompares {
		c.list = c.list[1:]
	}
	return s.show(), nil
}

func (x api) withCompare(id string, f func(*compareState) error) (admin.Compare, error) {
	c := &x.a.compare
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.find(id)
	if s == nil {
		return admin.Compare{}, errNoCompare
	}
	if err := f(s); err != nil {
		return admin.Compare{}, err
	}
	return s.show(), nil
}

func (x api) ApproveCompare(id string) (admin.Compare, error) {
	return x.withCompare(id, func(s *compareState) error {
		if err := s.trial.Approve(); err != nil {
			return compareError(err)
		}
		s.approved = true
		return nil
	})
}

func (x api) Compare(id string) (admin.Compare, error) {
	return x.withCompare(id, func(*compareState) error { return nil })
}

func (x api) ChooseCompare(id, where string) (admin.Compare, error) {
	return x.withCompare(id, func(s *compareState) error {
		if where != "local" && where != "cloud" {
			return admin.NewError(400, "invalid", "where は local か cloud です")
		}
		if _, err := s.trial.Choose(where == "cloud"); err != nil {
			return compareError(err)
		}
		s.choice = where
		return nil
	})
}
