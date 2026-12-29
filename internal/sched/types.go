// Package sched は Orca Port のキューの決め方を実装する。
//
// このパッケージは純粋な状態機械で、時計・ゴルーチン・入出力を持たない。
// 時刻は必ず引数で受け取り、実行は呼び出し側が行う。シミュレーター
// (internal/sim) と本番 (internal/gateway) が同じ実装を使うための約束である。
// 並行呼び出しは想定しない。排他は呼び出し側の責任とする。
package sched

import (
	"errors"
	"time"
)

// Class は優先度。値が大きいほど先に実行する。
type Class int

const (
	Background  Class = iota // 裏方：空いているときだけ
	Normal                   // 通常
	Interactive              // 対話：チャット、補完
	Urgent                   // 最優先：手動でのみ付く
)

// ClassSource は優先度を何が決めたか。上にあるものほど優先する。
type ClassSource int

const (
	ByUser      ClassSource = iota // 利用者が束に付けた
	ByRequest                      // リクエストの指定
	ByApp                          // アプリごとの設定(利用者の過去の修正を含む)
	ByInference                    // 動きからの推定
)

// PolicyKind は決め方の規則。比較のため3種を同じ実装の切替で持つ。
type PolicyKind string

const (
	PolicyFIFO     PolicyKind = "fifo"     // 到着順。優先度・同居・割り込みなし
	PolicyPriority PolicyKind = "priority" // 優先度と到着順だけ。割り込みなし
	PolicyOrca     PolicyKind = "orca"     // 束・待ちすぎ防止・モデル親和・同居・割り込み
)

// Request は新しい仕事の投入内容。
type Request struct {
	JobID        string
	App          string // 依頼元の識別名
	Model        string
	Stream       bool   // 逐次表示を求めているか
	BundleKey    string // アプリが明示した束の名前。空なら自動判定
	BundleLabel  string // 画面に出す束の名前。空ならアプリ名を使う
	BundleTotal  int    // アプリが伝えた全件数。0は不明
	Class        *Class // リクエストでの指定。nilは指定なし
	PromptTokens int    // 概算でよい。0は不明
	MaxTokens    int    // 出力上限。0は不明
}

// JobState は仕事の状態。
type JobState string

const (
	Waiting   JobState = "waiting"
	Running   JobState = "running"
	Done      JobState = "done"
	Failed    JobState = "failed"
	Cancelled JobState = "cancelled"
)

// ActionKind は Next が呼び出し側に求める動作。
type ActionKind string

const (
	ActUnload  ActionKind = "unload"  // Unload のモデルを降ろす。降りたら ModelUnloaded を呼ぶ
	ActStart   ActionKind = "start"   // JobID を実行する。先に Unload のモデルを降ろす
	ActPreempt ActionKind = "preempt" // JobID の実行を止める。仕事は待機に戻り、後で最初からやり直す
	ActWait    ActionKind = "wait"    // 今できることはない
)

// Action は Next の返り値。
//
// ActStart と ActPreempt を返した時点で、内部状態は更新済みとする
// (start なら Running、preempt なら Waiting に戻り Restarts が増える)。
// 呼び出し側は ActWait が返るまで Next を繰り返し呼ぶ。
// ただし preempt の後に枠が実際に空くのは、呼び出し側が Released を
// 呼んだ時である。それまで枠は使用中として数える。
type Action struct {
	Kind   ActionKind
	JobID  string
	Model  string
	Unload []string  // start の前に降ろすモデル
	Load   bool      // Model の読み込みが必要か
	Remote bool      // start: クラウドのモデル。読み込みも降ろしもない
	Gated  bool      // preempt: 外からの停止条件で止めた。やり直し回数に数えない
	WakeAt time.Time // wait のとき、状態が変わらなくても再度 Next を呼ぶべき時刻。ゼロなら不要
}

// ModelSpec はモデルの資源量と速度の初期見積もり。実測があれば上書きされる。
type ModelSpec struct {
	Name         string
	VRAMMB       int
	Slots        int           // 同時に実行できる数。1以上
	LoadTime     time.Duration // 読み込みの見込み
	PrefillTPS   float64       // 入力の処理速度(トークン/秒)
	GenerateTPS  float64       // 生成速度(トークン/秒)
	DefaultOutTk int           // 出力量の初期見込み
	// Remote はクラウドのモデル。VRAM・モデル切替・MaxParallel・予約枠・割り込みの
	// 対象外で、Slots と Config.MaxRemote だけで制限する。
	Remote bool
}

// Config は規則の設定。ゼロ値の項目は DefaultConfig の値を使う。
type Config struct {
	Policy PolicyKind
	Models []ModelSpec

	VRAMMB      int     // 使ってよいVRAMの総量
	VRAMReserve float64 // 安全用の余白の割合
	MaxParallel int     // ローカルの全モデル合計の同時実行数
	MaxRemote   int     // クラウドの全モデル合計の同時実行数

	// IdleUnload の間使われなかったモデルは降ろす。負の値は無効。
	IdleUnload time.Duration

	// ReserveInteractive は Interactive 以上のために空けておく枠の数。orca だけが使う。
	// MaxParallel が2以上のときに効き、最近 ReserveWindow 以内に Interactive 以上の
	// 仕事があった間だけ空ける。それ以外は裏方が全枠を使ってよい(来たら割り込む)。
	// ゼロ値の項目は既定値になるため、無効にするには負の値を指定する
	// (VRAMReserve と PreemptMaxRestarts も同じ)。
	ReserveInteractive int
	ReserveWindow      time.Duration

	BundleIdle time.Duration // この時間届かなければ束を終了とみなす
	AgingAfter time.Duration // 裏方をこの時間待たせたら通常として扱う

	ModelStickMax time.Duration // 読み込み済みモデルを優先し続ける上限

	PreemptMaxRestarts int           // 同じ仕事のやり直し回数の上限
	PreemptMinRemain   time.Duration // 残りがこれ以下の見込みなら割り込まずに待つ
	PreemptMaxProgress float64       // 進み具合がこれ以上なら割り込まない

	// ローカルで Interactive 以上が実行中の間、入力処理の見込みが ChatPrefillMax を
	// 超える低優先の仕事は始めない(orca だけ。負の値は無効)。入力量が不明で束の
	// 実績もない仕事は長いとみなす。ChatDeferMax を超えて待たされた仕事は始めるが、
	// その間隔も ChatDeferMax 以上あける。
	ChatPrefillMax time.Duration
	ChatDeferMax   time.Duration

	AppClass map[string]Class // アプリごとの既定の優先度
}

// DefaultConfig は docs/キュー設計.md の仮の初期値。
func DefaultConfig() Config {
	return Config{
		Policy:             PolicyOrca,
		VRAMReserve:        0.10,
		MaxParallel:        1,
		MaxRemote:          4,
		IdleUnload:         5 * time.Minute,
		ReserveInteractive: 1,
		ReserveWindow:      10 * time.Minute,
		BundleIdle:         60 * time.Second,
		AgingAfter:         30 * time.Minute,
		ModelStickMax:      10 * time.Minute,
		PreemptMaxRestarts: 2,
		PreemptMinRemain:   3 * time.Second,
		PreemptMaxProgress: 0.80,
		ChatPrefillMax:     time.Second,
		ChatDeferMax:       2 * time.Minute,
	}
}

// Result は仕事の終わり方。
type Result struct {
	State        JobState // Done / Failed / Cancelled
	Err          string   // Failed の理由
	PromptTokens int      // 実測。0は不明
	OutputTokens int      // 実測。0は不明
	PrefillTime  time.Duration
	GenerateTime time.Duration
}

// Reason は待っている理由。画面では日本語の1行に直す。
type Reason struct {
	Code   string `json:"code"`   // held, paused, gate, busy, priority, model_switch, vram, restart, stopping, chat_active
	Detail string `json:"detail"` // 日本語の1行。必ず埋める
}

// JobView は画面とAPI向けの読み取り専用の写し。
type JobView struct {
	ID           string     `json:"id"`
	BundleID     string     `json:"bundleId"`
	App          string     `json:"app"`
	Model        string     `json:"model"`
	State        JobState   `json:"state"`
	Class        Class      `json:"class"`
	Arrived      time.Time  `json:"arrived"`
	Started      *time.Time `json:"started,omitempty"`
	OutputTokens int        `json:"outputTokens"`
	Restarts     int        `json:"restarts"`
	Reason       *Reason    `json:"reason,omitempty"` // 待機中だけ
}

// BundleView は束の写し。画面の1行に対応する。
type BundleView struct {
	ID       string      `json:"id"`
	Label    string      `json:"label"` // 空にしない
	App      string      `json:"app"`
	Model    string      `json:"model"`
	Class    Class       `json:"class"`
	Source   ClassSource `json:"classSource"`
	Held     bool        `json:"held"`
	Pinned   bool        `json:"pinned"` // 手動で先頭に置かれた
	Waiting  int         `json:"waiting"`
	Running  int         `json:"running"`
	Done     int         `json:"done"`
	Failed   int         `json:"failed"`
	Total    int         `json:"total"` // アプリが伝えた全件数。0は不明
	LastSeen time.Time   `json:"lastSeen"`
	Reason   *Reason     `json:"reason,omitempty"`
	// 完了予定の幅。実績が足りない、または件数が不明なら nil。
	EtaEarly *time.Time `json:"etaEarly,omitempty"`
	EtaLate  *time.Time `json:"etaLate,omitempty"`
}

// Gate は外からの停止条件(ゲーム中、電源など)。
type Gate struct {
	LocalStopped      bool   `json:"localStopped"`      // ローカルを始めない。未送信の実行は止める
	BackgroundStopped bool   `json:"backgroundStopped"` // 裏方を始めない
	Detail            string `json:"detail"`            // 待っている理由に出す日本語の1行
}

// Snapshot はある時点の全体。Bundles は実行される見込みの順に並ぶ。
type Snapshot struct {
	Version int64        `json:"version"` // 状態が変わるたびに増える。操作の競合検出に使う
	Now     time.Time    `json:"now"`
	Policy  PolicyKind   `json:"policy"`
	Paused  bool         `json:"paused"`
	Gate    Gate         `json:"gate"`
	Loaded  []string     `json:"loaded"`
	Bundles []BundleView `json:"bundles"`
	Jobs    []JobView    `json:"jobs"` // 実行中と待機中だけ
}

// Move は手動の並べ替え。Before はその束の直前、After は直後へ、Top は
// 最優先の扱いで先頭へ置く。3つは排他で、どれも無ければ同じ優先度の最後尾へ。
// 相手の束と優先度が違う場合は、動かした束の優先度を相手に合わせる。
type Move struct {
	BundleID string
	Before   string
	After    string
	Top      bool
}

// Impact は操作をした場合の、束ごとの完了見込みの変化。負は早くなる。
type Impact struct {
	BundleID string        `json:"bundleId"`
	Delta    time.Duration `json:"deltaNs"`
}

var (
	ErrNotFound  = errors.New("対象が見つかりません")
	ErrConflict  = errors.New("画面の表示後に状態が変わりました")
	ErrDuplicate = errors.New("同じIDの仕事がすでにあります")
	ErrModel     = errors.New("登録されていないモデルです")
	ErrInvalid   = errors.New("指定が不正です")
)

// Scheduler はキュー本体。New が実装を返す。
//
// version を取る操作は、0なら競合を確かめず、0以外で現在の Version と
// 違えば ErrConflict を返す。
type Scheduler interface {
	Submit(now time.Time, r Request) (JobView, error)
	// Next は次の動作を1つ決める。
	Next(now time.Time) Action

	// Progress は生成の進み具合を伝える。sent はアプリへ1文字でも返したか。
	// sent になった仕事は、以後割り込みの対象にしない。
	Progress(now time.Time, jobID string, outputTokens int, sent bool)
	// Finish は実行中の仕事の終わりを伝え、枠を空ける。
	Finish(now time.Time, jobID string, r Result) error
	// Released は、割り込みで止めた仕事の後始末が済み、枠が空いたことを伝える。
	Released(now time.Time, jobID string) error
	// ModelLoaded / ModelUnloaded は実際のモデルの状態を伝える。
	// took は読み込みの実測で、以後の見積もりに使う。
	ModelLoaded(now time.Time, model string, took time.Duration)
	ModelUnloaded(now time.Time, model string)

	// CancelJob は待機中なら即座に取り消して running=false を返す。
	// 実行中なら running=true を返し、呼び出し側が止めて Finish を呼ぶ。
	CancelJob(now time.Time, jobID string) (running bool, err error)
	// CancelBundle は待機中をすべて取り消し、実行中の仕事のIDを返す。
	CancelBundle(now time.Time, version int64, bundleID string) (runningJobs []string, err error)

	SetClass(now time.Time, version int64, bundleID string, c Class) error
	// ResetClass は手動の指定を解き、覚えたアプリの既定も除いて自動の判定に戻す。
	ResetClass(now time.Time, version int64, bundleID string) error
	// SetGate は外からの停止条件を置き換える。
	SetGate(now time.Time, g Gate)
	Hold(now time.Time, version int64, bundleID string, held bool) error
	MoveBundle(now time.Time, version int64, m Move) error
	// PreviewMove は状態を変えずに、並べ替えの影響を見積もる。
	PreviewMove(now time.Time, m Move) ([]Impact, error)
	Pause(now time.Time, paused bool)

	Snapshot(now time.Time) Snapshot
}
