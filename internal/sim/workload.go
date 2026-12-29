package sim

import (
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"time"

	"orcaport/internal/sched"
)

// contextMB は枠を1つ増やすごとに要る文脈用メモリ。モデルの VRAMMB は1枠分を含む。
// KVキャッシュ(f16)は 2×層数×文脈長×KVヘッド数×ヘッド次元×2バイト。
var contextMB = map[string]int{
	"chat-7b":   500,  // Qwen2系7B(28層、KV4ヘッド×128)で文脈8192なら約450MB。作業領域を足す
	"code-7b":   500,  // 同上
	"writer-8b": 1000, // Llama3系8B(32層、KV8ヘッド×128)で文脈8192なら約1GB
	"embed":     50,   // 小さいモデルで、生成の履歴を持たない
}

// With は枠数を n にした並びを返す。全規則に同じ枠数を与える。
func (sc Scenario) With(n int) Scenario {
	sc.MaxParallel = n
	sc.Models = slices.Clone(sc.Models)
	for i := range sc.Models {
		m := &sc.Models[i]
		m.VRAMMB += (n - 1) * sc.CtxMB[m.Name]
		m.Slots = n
	}
	return sc
}

// Range は一様分布の下限と上限。
type Range struct{ Min, Max float64 }

func (r Range) draw(g *rand.Rand) float64 { return r.Min + g.Float64()*(r.Max-r.Min) }

// App は閉ループのアプリ1つ。返事を受け取ってから Gap だけ待って次を送る。
type App struct {
	Name   string
	Model  string
	Class  sched.Class // 正しい優先度。Explicit のときだけ sched に渡す
	Stream bool
	Chat   bool // 最初の1文字までの時間を測る対象
	Batch  bool // 全体時間を測る対象
	// Count は全件数。0は継続して使うアプリで、件数のあるアプリが
	// すべて終わったら新しい送信をやめる(「一括処理中」だけを測るため)。
	Count       int
	Concurrency int // 同時に出しておく件数
	Start       Range
	Gap         Range // 返事を受けてから次を送るまで(秒)
	Prompt      Range // 入力トークン
	Out         Range // 出力トークン
	MaxTokens   int   // アプリが指定する出力上限。0は指定なし
}

// Scenario は仕事の並びと、それを動かすPC。
type Scenario struct {
	Name        string
	Title       string
	VRAMMB      int
	MaxParallel int
	Models      []sched.ModelSpec // sched に渡す見積もり(1枠)。実際の速度はここからずれる
	CtxMB       map[string]int    // 枠を1つ増やすごとに要るVRAM(MB)
	Apps        []App
}

// 基準は GTX 1660 SUPER 6GB と約5GB(7B級の4bit量子化)のモデル。
// 生成は20〜30トークン/秒、入力処理はその十数倍、読み込みはSSDから数秒〜十秒とする。
// 出力の初期見込み400は、特定の並びに合わせない汎用の値。
func model(name string, vram int, load time.Duration, prefill, gen float64) sched.ModelSpec {
	return sched.ModelSpec{Name: name, VRAMMB: vram, Slots: 1, LoadTime: load,
		PrefillTPS: prefill, GenerateTPS: gen, DefaultOutTk: 400}
}

func small6GB() []sched.ModelSpec {
	return []sched.ModelSpec{model("chat-7b", 5000, 8*time.Second, 350, 25)}
}

func chatApp(gap Range) App {
	// 入力は会話の履歴込み、返事は数行〜画面1枚分。考える時間は返事を読んでから。
	return App{Name: "chat", Model: "chat-7b", Class: sched.Interactive, Stream: true, Chat: true,
		Concurrency: 1, Start: Range{20, 90}, Gap: gap, Prompt: Range{200, 2000}, Out: Range{80, 500}}
}

func summaryApp(model string, count, conc int) App {
	// 文書の要約。数ページの入力に数百字の出力。次の送信は受信直後(50〜300ms)。
	return App{Name: "summary", Model: model, Class: sched.Background, Batch: true,
		Count: count, Concurrency: conc, Gap: Range{0.05, 0.3},
		Prompt: Range{1000, 2500}, Out: Range{120, 300}, MaxTokens: 512}
}

// Scenarios は比較に使う7種。
func Scenarios() []Scenario {
	list := []Scenario{
		{
			// 要約120件(約25分)と数分おきのチャット。
			Name: "batch-chat", Title: "要約120件+数分おきのチャット (6GB)",
			VRAMMB: 6144, MaxParallel: 1, Models: small6GB(),
			Apps: []App{summaryApp("chat-7b", 120, 1), chatApp(Range{60, 240})},
		},
		{
			// 1件2〜5分(3500〜7000トークン)の長文生成。出力上限は大きく指定する。
			Name: "long-gen", Title: "長い生成を続けるアプリ+チャット (6GB)",
			VRAMMB: 6144, MaxParallel: 1, Models: small6GB(),
			Apps: []App{
				{Name: "writer", Model: "chat-7b", Class: sched.Background, Batch: true, Count: 8,
					Concurrency: 1, Gap: Range{0.1, 1}, Prompt: Range{500, 2000},
					Out: Range{3500, 7000}, MaxTokens: 8192},
				chatApp(Range{60, 180}),
			},
		},
		{
			// 通常の2つは人が時々使う道具(翻訳、コードの説明)。まとめて返す。
			Name: "mixed", Title: "チャット+一括(同時3件)+通常2つ (6GB)",
			VRAMMB: 6144, MaxParallel: 1, Models: small6GB(),
			Apps: []App{
				summaryApp("chat-7b", 60, 3),
				chatApp(Range{30, 150}),
				{Name: "translate", Model: "chat-7b", Class: sched.Normal, Concurrency: 1,
					Start: Range{5, 120}, Gap: Range{30, 180}, Prompt: Range{300, 1500}, Out: Range{150, 600}},
				{Name: "explain", Model: "chat-7b", Class: sched.Normal, Concurrency: 1,
					Start: Range{10, 200}, Gap: Range{60, 300}, Prompt: Range{800, 3000}, Out: Range{200, 800}},
			},
		},
		{
			// 1枠なら12GBに chat+code+embed が同居できる(2枠では入らない)。writer と chat は同居できない。
			// 埋め込みは出力がないので出力1トークンとする。
			Name: "model-swap", Title: "モデルの異なる4アプリ (12GB)",
			VRAMMB: 12288, MaxParallel: 1,
			Models: []sched.ModelSpec{
				model("chat-7b", 5000, 6*time.Second, 500, 35),
				model("writer-8b", 6500, 9*time.Second, 420, 28),
				model("code-7b", 4500, 6*time.Second, 500, 35),
				model("embed", 600, 2*time.Second, 2000, 50),
			},
			Apps: []App{
				chatApp(Range{30, 150}),
				summaryApp("writer-8b", 60, 1),
				{Name: "code", Model: "code-7b", Class: sched.Normal, Concurrency: 1,
					Start: Range{5, 60}, Gap: Range{15, 90}, Prompt: Range{500, 2500}, Out: Range{100, 500}},
				{Name: "indexer", Model: "embed", Class: sched.Background, Batch: true, Count: 300,
					Concurrency: 2, Gap: Range{0.05, 0.3}, Prompt: Range{200, 600}, Out: Range{1, 1}},
			},
		},
		{
			// 裏方だけ。割り込みや入れ替えが起きないことを確かめる。
			Name: "background-only", Title: "裏方だけ (6GB)",
			VRAMMB: 6144, MaxParallel: 1, Models: small6GB(),
			Apps: []App{
				summaryApp("chat-7b", 60, 1),
				{Name: "tagger", Model: "chat-7b", Class: sched.Background, Batch: true, Count: 100,
					Concurrency: 4, Gap: Range{0.05, 0.3}, Prompt: Range{300, 800}, Out: Range{30, 80},
					MaxTokens: 128},
			},
		},
		{
			// 別々の一括処理が重なり、2枠でも全枠が裏方で埋まる状況。
			// 1件ずつ送るアプリ2つ(議事録の要約、写真説明の清書)と、同時4件の仕分け。
			Name: "multi-batch", Title: "一括処理3つ(1件ずつ2+同時4件)+チャット (6GB)",
			VRAMMB: 6144, MaxParallel: 1, Models: small6GB(),
			Apps: []App{
				summaryApp("chat-7b", 50, 1),
				{Name: "captions", Model: "chat-7b", Class: sched.Background, Batch: true, Count: 60,
					Concurrency: 1, Gap: Range{0.05, 0.3}, Prompt: Range{400, 1200}, Out: Range{100, 250},
					MaxTokens: 512},
				{Name: "tagger", Model: "chat-7b", Class: sched.Background, Batch: true, Count: 100,
					Concurrency: 4, Gap: Range{0.05, 0.3}, Prompt: Range{300, 800}, Out: Range{30, 80},
					MaxTokens: 128},
				chatApp(Range{60, 180}),
			},
		},
		{
			// 長めの返答を読んでいる最中に、長い入力(数ページの資料)の裏方が始まる状況。
			// 入力処理が生成を止める影響を見る。
			Name: "long-input", Title: "長い返答のチャット+長い入力の裏方 (6GB)",
			VRAMMB: 6144, MaxParallel: 1, Models: small6GB(),
			Apps: []App{
				{Name: "digest", Model: "chat-7b", Class: sched.Background, Batch: true, Count: 60,
					Concurrency: 1, Gap: Range{0.05, 0.3}, Prompt: Range{1500, 4000},
					Out: Range{120, 300}, MaxTokens: 512},
				{Name: "chat", Model: "chat-7b", Class: sched.Interactive, Stream: true, Chat: true,
					Concurrency: 1, Start: Range{20, 90}, Gap: Range{30, 90}, Prompt: Range{200, 2000},
					Out: Range{500, 1200}},
			},
		},
	}
	for i := range list {
		list[i].CtxMB = contextMB
	}
	return list
}

// item は仕事1件の内容。アプリごとの乱数列から順に作るので、
// n件目の内容は規則に関係なく同じになる。
type item struct {
	gap               time.Duration
	prompt, out       int
	noiseIn, noiseOut float64       // 実行速度のぶれ
	estNoise          float64       // 入力トークン概算の誤差
	cleanup           time.Duration // 割り込み後の後始末
}

func newRand(seed uint64, key string) *rand.Rand {
	h := fnv.New64a()
	h.Write([]byte(key))
	return rand.New(rand.NewPCG(seed, h.Sum64()))
}

func (a *App) draw(g *rand.Rand, first bool) item {
	gap := a.Gap
	if first {
		gap = a.Start
	}
	return item{
		gap:      seconds(gap.draw(g)),
		prompt:   int(a.Prompt.draw(g) + 0.5),
		out:      max(1, int(a.Out.draw(g)+0.5)),
		noiseIn:  Range{0.85, 1.15}.draw(g),
		noiseOut: Range{0.9, 1.1}.draw(g),
		estNoise: Range{0.9, 1.1}.draw(g),
		cleanup:  seconds(Range{0.2, 0.5}.draw(g)),
	}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// truth は sched に教えないモデルの実際の速度。
type truth struct {
	prefill, gen float64
	load         time.Duration
}

func modelTruth(seed uint64, m sched.ModelSpec) truth {
	g := newRand(seed, "model:"+m.Name)
	// 見積もりより遅い側に広めに取る(実機は他のアプリや発熱で遅くなりやすい)。
	return truth{
		prefill: m.PrefillTPS * Range{0.75, 1.2}.draw(g),
		gen:     m.GenerateTPS * Range{0.8, 1.15}.draw(g),
		load:    time.Duration(float64(m.LoadTime) * Range{0.8, 1.5}.draw(g)),
	}
}
