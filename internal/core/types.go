// Package core は sched の決定を実際に実行する。
//
// 依存の向き: gateway・admin → core → (sched, Backend)。
// core だけが sched.Scheduler に触れ、排他・タイマー・ゴルーチンを受け持つ。
package core

import (
	"context"
	"errors"
	"net/http"
	"time"

	"orcaport/internal/sched"
)

// Backend は推論エンジンの管理。internal/backend が実装する。
// すべてのメソッドは並行に呼んでよい。
type Backend interface {
	Models() []ModelInfo
	// Load はモデルを使える状態にする。読み込み済みなら took=0 で即座に返る。
	Load(ctx context.Context, model string) (took time.Duration, err error)
	// Unload はモデルを降ろし、プロセスの終了を見届けてから返る。
	Unload(ctx context.Context, model string) error
	// Do はモデルの llama-server へリクエストを中継する。path は "/v1/chat/completions" など。
	// ctx を取り消すと接続を切り、生成を止める。応答は加工しない。
	// llama-server に届かない場合は *EngineError を返す。
	Do(ctx context.Context, model, path string, header http.Header, body []byte) (*http.Response, error)
	// Events は予期しない終了などを知らせる。Close で閉じる。
	Events() <-chan Event
	// Close は全プロセスを止め、終了を見届ける。
	Close() error
}

// ModelInfo は設定に登録されたモデル。
type ModelInfo struct {
	Spec      sched.ModelSpec
	Path      string
	SizeBytes int64
	CtxSize   int
	State     ModelState
	LastError string
}

type ModelState string

const (
	ModelIdle    ModelState = "idle"
	ModelLoading ModelState = "loading"
	ModelReady   ModelState = "ready"
	ModelFailed  ModelState = "failed" // 続けて失敗し、再起動をやめた状態
)

// Event はエンジン側で起きたこと。
type Event struct {
	Model string
	Kind  EventKind
	Err   string // 日本語の理由
	Tail  string // llama-server の最後の出力(数行)
}

type EventKind string

const (
	EventCrashed EventKind = "crashed" // 予期せず終了した
	EventFailed  EventKind = "failed"  // 再起動をあきらめた
)

// EngineError は利用者に見せる、エンジンの失敗。偽の応答で隠さない。
type EngineError struct {
	Model  string
	Reason string // 日本語の理由
	Tail   string
	Err    error
}

func (e *EngineError) Error() string { return e.Reason }
func (e *EngineError) Unwrap() error { return e.Err }

var (
	// ErrPreempted は実行の ctx の取り消し原因(context.Cause)。割り込みで止めた。
	ErrPreempted = errors.New("優先度の高い処理のため、いったん止めました")
	// ErrCancelled は取り消された仕事の結果。
	ErrCancelled = errors.New("取り消されました")
	ErrClosed    = errors.New("終了処理中です")
)

// Exec は1回分の実行。core が順番の来た仕事に対して呼ぶ。
//
// attempt は0から始まり、割り込み後のやり直しで1ずつ増える。ctx が取り消されたら
// 速やかに戻ること。Control.Sent を呼んだ後の仕事は割り込まれない。
type Exec func(ctx context.Context, attempt int, be Backend, ctl Control) (sched.Result, error)

// Control は実行中の仕事から進み具合を伝える。
type Control interface {
	// Progress は累計の出力トークン数を伝える。
	Progress(outputTokens int)
	// Sent はアプリへ最初の1バイトを書く直前に必ず呼ぶ。false が返ったら、
	// 割り込みが先に決まっているので、何も書かずに戻ること。
	Sent() bool
}

// Handle は投入した仕事。
type Handle interface {
	ID() string
	// Wait は仕事が最終状態になるまで待つ。失敗・取り消しは err で返る。
	Wait(ctx context.Context) (sched.Result, error)
	// Cancel は待機中でも実行中でも取り消す。何度呼んでもよい。
	Cancel()
}

// Engine は core の本体。New が実装を返す。すべて並行に呼んでよい。
type Engine interface {
	// Submit は仕事を積んですぐ返る。r.JobID が空なら採番する。
	// 実行は Engine の寿命に従う。アプリの切断で止めたい場合は、呼び出し側が
	// 切断を検知して Handle.Cancel を呼ぶ。
	Submit(r sched.Request, run Exec) (Handle, error)

	Snapshot() sched.Snapshot
	Models() []ModelInfo
	Job(id string) (sched.JobView, bool) // 終了後もしばらく引ける

	CancelJob(id string) error
	CancelBundle(version int64, bundleID string) error
	SetClass(version int64, bundleID string, c sched.Class) error
	ResetClass(version int64, bundleID string) error
	SetGate(g sched.Gate) // 現在値は Snapshot().Gate
	Hold(version int64, bundleID string, held bool) error
	Move(version int64, m sched.Move) error
	PreviewMove(m sched.Move) ([]sched.Impact, error)
	Pause(paused bool)

	// Subscribe は状態が変わるたびに合図を送る。合図はまとめられることがある。
	// 受け取った側が Snapshot を取り直す。stop を必ず呼ぶ。
	Subscribe() (changed <-chan struct{}, stop func())

	Close() error
}

// Record は1件ごとの記録。会話の本文は決して含めない。
type Record struct {
	Time         time.Time      `json:"time"`
	JobID        string         `json:"jobId"`
	App          string         `json:"app"`
	Model        string         `json:"model"`
	Policy       string         `json:"policy"`
	Class        sched.Class    `json:"class"`
	State        sched.JobState `json:"state"`
	Stream       bool           `json:"stream"`
	PromptTokens int            `json:"promptTokens"`
	OutputTokens int            `json:"outputTokens"`
	QueueMs      int64          `json:"queueMs"`      // 到着から最後の実行開始まで
	FirstSentMs  int64          `json:"firstSentMs"`  // 到着から最初の1文字まで。未送信は-1
	TotalMs      int64          `json:"totalMs"`      // 到着から終了まで
	Restarts     int            `json:"restarts"`     // やり直し回数
	WaitingAtArr int            `json:"waitingAtArr"` // 到着時に先に待っていた件数
	Err          string         `json:"err,omitempty"`
}

// Recorder は記録の保存先。Write は呼び出し側を待たせないこと。
type Recorder interface {
	Write(Record)
	Close() error
}
