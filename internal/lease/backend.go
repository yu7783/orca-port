// Package lease は、画像の拡大処理などLLM以外でGPUを使うアプリを順番待ちに参加させる。
//
// GPU全体を使う疑似モデル "@gpu" の仕事として core に積み、順番が来ている間を「許可」とする。
// VRAMを全量扱いにするので、sched の「単独なら他を全部降ろして許す」規則により、
// llama-server がすべて止まってから許可が出る。
package lease

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// Model は疑似モデルの名前。
const Model = "@gpu"

// Hidden はモデル一覧や通常のAPIに出さないモデルか。
func Hidden(name string) bool { return name == Model }

// Spec は sched に登録する疑似モデル。totalVRAMMB は sched に渡すVRAMの総量。
func Spec(totalVRAMMB int) sched.ModelSpec {
	return sched.ModelSpec{Name: Model, VRAMMB: max(totalVRAMMB, 1), Slots: 1}
}

type backend struct{ core.Backend }

// Wrap は be に疑似モデルを加える。
func Wrap(be core.Backend) core.Backend { return backend{be} }

func (b backend) Models() []core.ModelInfo {
	// 総量を知らないので最大値にする。sched の設定には Spec を使う
	return append(slices.Clone(b.Backend.Models()), core.ModelInfo{Spec: Spec(math.MaxInt32), State: core.ModelIdle})
}

func (b backend) Load(ctx context.Context, model string) (time.Duration, error) {
	if model == Model {
		return 0, ctx.Err()
	}
	return b.Backend.Load(ctx, model)
}

func (b backend) Unload(ctx context.Context, model string) error {
	if model == Model {
		return nil
	}
	return b.Backend.Unload(ctx, model)
}

func (b backend) Do(ctx context.Context, model, path string, header http.Header, body []byte) (*http.Response, error) {
	if model == Model {
		return nil, errors.New("@gpu は推論に使えません")
	}
	return b.Backend.Do(ctx, model, path, header, body)
}

type hidden struct{ core.Engine }

// Hide は通常の受け口向けの Engine を返す。疑似モデルは一覧に出ず、指定もできない。
func Hide(e core.Engine) core.Engine { return hidden{e} }

func (h hidden) Models() []core.ModelInfo {
	return slices.DeleteFunc(slices.Clone(h.Engine.Models()), func(m core.ModelInfo) bool { return Hidden(m.Spec.Name) })
}

func (h hidden) Submit(r sched.Request, run core.Exec) (core.Handle, error) {
	if Hidden(r.Model) {
		return nil, fmt.Errorf("%w: %q", sched.ErrModel, r.Model)
	}
	return h.Engine.Submit(r, run)
}
