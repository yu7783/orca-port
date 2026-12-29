package app

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"sync"

	"orcaport/internal/admin"
	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/push"
)

func micro(v float64) int64       { return int64(math.Round(v * 1e6)) }
func money(v int64) float64       { return float64(v) / 1e6 }
func moneyPtr(v float64) *float64 { return &v }

func limits(s admin.Settings) cloud.Limits {
	l := cloud.Limits{Monthly: micro(s.Cloud.MonthlyLimit), AppMonthly: map[string]int64{}}
	for _, a := range s.Apps {
		if a.MonthlyLimit != nil {
			l.AppMonthly[a.App] = max(micro(*a.MonthlyLimit), 1)
		}
	}
	return l
}

// costs は仕事ごとの費用を、記録を書くまで預かる。
type costs struct {
	mu sync.Mutex
	m  map[string]jobCost
}

type jobCost struct {
	v       float64
	unknown bool
}

const maxCosts = 2000

func (c *costs) add(id string, v *int64) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= maxCosts {
		c.m = map[string]jobCost{}
	}
	j := c.m[id]
	if v == nil {
		j.unknown = true
	} else {
		j.v += money(*v)
	}
	c.m[id] = j
}

func (c *costs) take(id string) (jobCost, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	j, ok := c.m[id]
	delete(c.m, id)
	return j, ok
}

// gatedCloud はクラウドの呼び出しに、有効かどうかの確認と費用の集計を足す。
type gatedCloud struct {
	*cloud.Backend
	a *App
}

func (g gatedCloud) Do(ctx context.Context, model, path string, header http.Header, body []byte) (*http.Response, error) {
	if !g.a.cloudEnabled() {
		b := []byte(`{"error":{"message":"クラウドは無効です。Orca Port の設定で有効にしてください","type":"invalid_request_error","code":"cloud_disabled"}}`)
		return &http.Response{StatusCode: 403, Status: "403 Forbidden", Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b))}, nil
	}
	id := core.JobID(ctx)
	ctx = cloud.WithUsageSink(ctx, func(r cloud.UsageReport) {
		g.a.costs.add(id, r.Cost)
		g.a.broadcast()
	})
	res, err := g.Backend.Do(ctx, model, path, header, body)
	if err == nil && res.StatusCode == http.StatusPaymentRequired {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		res.Body.Close()
		res.Body = io.NopCloser(bytes.NewReader(b))
		if bytes.Contains(b, []byte("budget_exceeded")) {
			g.a.notify(push.Budget, "")
		}
	}
	return res, err
}
