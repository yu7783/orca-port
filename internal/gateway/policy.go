package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"orcaport/internal/cloud"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// AppPolicy はアプリごとの方針。ゼロ値は何も許可せず、何も有効にしない。
type AppPolicy struct {
	AllowExternal bool         // クラウドへ本文を送ってよい
	AutoRoute     bool         // モデル名を指定していても、実行先を自動で選んでよい
	RPAC          bool         // 長い会話を圧縮する
	Batch         bool         // 裏方の受付番号方式の仕事を割引の一括処理に回してよい
	Class         *sched.Class // 依頼に指定がないときの優先度。nil は指定なし
	BudgetLeft    *int64       // いま使える費用(通貨の100万分の1)。nil は上限なし
	Prefer        cloud.Policy // 別名 auto の選び方。空は節約
}

// Policy は方針の問い合わせ先。実行中に変わりうるので毎回問い合わせる。並行に呼ばれる。
type Policy interface {
	App(app, bundle string) AppPolicy
}

// UnkeyedSuffix は、鍵を発行した名前を鍵なしで名乗った依頼に付ける印。
const UnkeyedSuffix = " (鍵なし)"

// Apps はアプリの鍵の照合先。並行に呼ばれる。
type Apps interface {
	// IdentifyApp の ours は Orca Port の鍵の形をしているか。ok は有効な鍵か。
	IdentifyApp(key string) (id string, ours, ok bool)
	// AppState の issued は、その名前に鍵を発行したことがあるか。
	AppState(id string) (issued, active bool)
}

var errAppKey = errors.New("アプリの鍵が正しくないか、失効しています。Orca Port の設定で発行し直してください")

// identify は依頼元の名前を決める。
//
// 許可(外部送信など)はすべて名前で判定する。そこで、鍵を発行した名前は鍵を持つ依頼だけに
// 使わせ、鍵なしで名乗ったものには印を付けて別の名前にする。名前は仕事と一緒に保存され、
// 要約・比較・一括処理にも引き継がれるので、どの経路でも同じ判定になる。
func (g *Gateway) identify(r *http.Request, claimed string) (string, error) {
	if g.opts.Apps == nil {
		return claimed, nil
	}
	keys := []string{r.Header.Get("X-Orca-Key")}
	if scheme, v, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "Bearer") {
		keys = append(keys, strings.TrimSpace(v))
	}
	for _, key := range keys {
		if id, ours, ok := g.opts.Apps.IdentifyApp(key); ok {
			return id, nil
		} else if ours {
			return "", errAppKey
		}
	}
	if issued, _ := g.opts.Apps.AppState(claimed); issued {
		return claimed + UnkeyedSuffix, nil
	}
	return claimed, nil
}

func (g *Gateway) policy(app, bundle string) AppPolicy {
	if g.opts.Policy == nil {
		return AppPolicy{}
	}
	return g.opts.Policy.App(app, bundle)
}

// applyClass は依頼に優先度の指定がなければ、アプリの設定を使う。
func (g *Gateway) applyClass(req *sched.Request) {
	if req.Class == nil {
		if c := g.policy(req.App, req.BundleKey).Class; c != nil {
			v := *c
			req.Class = &v
		}
	}
}

func deniedMessage(app, model string) string {
	return fmt.Sprintf("アプリ %q には外部送信が許可されていないため、クラウドのモデル %q は使えません。"+
		"Orca Port の管理画面の設定で、このアプリの「外部への送信を許可」をオンにし、発行した鍵をアプリの APIキー の欄に入れるか、"+
		"このPCのモデルを指定してください", app, model)
}

func denied(app, model string) *upstreamError {
	h := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	return &upstreamError{captured{http.StatusForbidden, h, errorBody(styleOpenAI, http.StatusForbidden, deniedMessage(app, model))}}
}

// remote はモデルがクラウドか。
func (g *Gateway) remote(model string) bool {
	m, ok := find(g.models(), model)
	return ok && m.Spec.Remote
}

// guard は実行の直前に許可を確かめ直し、依頼元を ctx に載せる。
// 順番待ちの間に許可が取り消されることがあるため、受付時の判断は使わない。
func (g *Gateway) guard(app, bundle, model string, exec core.Exec) core.Exec {
	remote := g.remote(model)
	return func(ctx context.Context, attempt int, be core.Backend, ctl core.Control) (sched.Result, error) {
		allow := g.policy(app, bundle).AllowExternal
		if remote && !allow {
			return failed(ctx, sched.Result{}, denied(app, model))
		}
		ctx = cloud.WithCaller(ctx, cloud.Caller{App: app, Bundle: bundle, AllowExternal: allow})
		return exec(ctx, attempt, be, ctl)
	}
}
