// orcasim はキューの規則を仮想時間で比べる。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"orcaport/internal/sched"
	"orcaport/internal/sim"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "エラー:", err)
		os.Exit(1)
	}
}

func run(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("orcasim", flag.ContinueOnError)
	scenario := fs.String("scenario", "all", "並びの名前(カンマ区切り)。all は全部")
	seeds := fs.Int("seeds", 20, "種の数(1から順に使う)")
	policy := fs.String("policy", "all", "fifo, priority, orca(カンマ区切り)")
	explicit := fs.Bool("explicit", false, "正しい優先度をリクエストで与える")
	parallel := fs.String("parallel", "all", "同時実行の枠数 1 か 2。all は両方")
	fixedChats := fs.Bool("fixed-chats", false, "チャットなど継続アプリの件数をそろえた比較も出す")
	profile := fs.String("profile", sim.Measured, "measured(実測) か assumed(実測前の仮定)")
	load := fs.String("load", "quiet", "quiet か busy(measured のみ)")
	batch := fs.Int("batch", 512, "llama-server の -b。512 か 128(measured のみ)")
	asJSON := fs.Bool("json", false, "JSONで出力")
	if err := fs.Parse(args); err != nil {
		return err
	}
	phys, err := sim.Physics{Profile: *profile, Load: *load, Batch: *batch}.Normalize()
	if err != nil {
		return err
	}
	if phys.Batch != 512 && phys.Batch != 128 {
		return fmt.Errorf("-batch は 512 か 128")
	}
	if *seeds < 1 {
		return fmt.Errorf("-seeds は1以上")
	}

	policies := sim.Policies
	if *policy != "all" {
		policies = nil
		for _, p := range strings.Split(*policy, ",") {
			if !slices.Contains(sim.Policies, sched.PolicyKind(p)) {
				return fmt.Errorf("未知の規則 %q", p)
			}
			policies = append(policies, sched.PolicyKind(p))
		}
	}
	scenarios := sim.Scenarios()
	if *scenario != "all" {
		want := strings.Split(*scenario, ",")
		var picked []sim.Scenario
		for _, n := range want {
			i := slices.IndexFunc(scenarios, func(s sim.Scenario) bool { return s.Name == n })
			if i < 0 {
				return fmt.Errorf("未知の並び %q", n)
			}
			picked = append(picked, scenarios[i])
		}
		scenarios = picked
	}

	parallels := []int{1, 2}
	switch *parallel {
	case "all":
	case "1":
		parallels = []int{1}
	case "2":
		parallels = []int{2}
	default:
		return fmt.Errorf("-parallel は 1、2、all のいずれか")
	}
	opt := sim.EvalOptions{Policies: policies, Parallels: parallels, Seeds: *seeds,
		Explicit: *explicit, FixedChats: *fixedChats, Physics: phys}
	if !*asJSON {
		printPhysics(w, phys)
	}

	var all, fixed []sim.Summary
	for _, sc := range scenarios {
		sums, same, err := sim.Evaluate(sc, sched.New, opt)
		if err != nil {
			return err
		}
		all, fixed = append(all, sums...), append(fixed, same...)
		if !*asJSON {
			printScenario(w, sc, sums, *seeds, *explicit)
			if *fixedChats {
				printFixed(w, sc, same)
			}
		}
	}
	gates := []gate{}
	for _, n := range append(slices.Clone(parallels), 0) {
		if n == 0 && len(parallels) < 2 {
			continue
		}
		rows, pass, ok := sim.Gate(all, n)
		gates = append(gates, gate{Parallel: n, Judged: ok, Pass: pass, Rows: rows})
	}
	if *asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", " ")
		return enc.Encode(map[string]any{"seeds": *seeds, "physics": phys, "summaries": all, "fixedChats": fixed, "gateA": gates})
	}
	printGates(w, gates)
	return nil
}

type gate struct {
	Parallel int           `json:"parallel"` // 0は全枠数の最良どうし
	Judged   bool          `json:"judged"`
	Pass     bool          `json:"pass"`
	Rows     []sim.GateRow `json:"rows"`
}

func printPhysics(w io.Writer, p sim.Physics) {
	if p.Profile == sim.Assumed {
		fmt.Fprintln(w, "模型: assumed(実測前の仮定。返答の途中の停止は模型にない)")
		return
	}
	fmt.Fprintf(w, "模型: measured / %s / batch %d (docs/実機特性.md)\n", p.Load, p.Batch)
	fmt.Fprintln(w, "注意: 3件以上の同時実行は未計測で、値の根拠がない(合計処理量は2件の値で頭打ちと仮定)。")
	fmt.Fprintln(w, "chat-7b 以外のモデルも未計測(code/writer は chat-7b の実測値、embed は仮定の値)。")
}

var metrics = []struct {
	key, label, format string
}{
	{"ttftMedian", "最初の1文字 中央値(秒)", "%.1f"},
	{"ttftP95", "最初の1文字 95%値(秒)", "%.1f"},
	{"ttftMax", "最初の1文字 最大(秒)", "%.1f"},
	{"stallMax", "返答中の停止 最大(秒)", "%.1f"},
	{"doneMedian", "完了まで 中央値(秒)", "%.1f"},
	{"doneP95", "完了まで 95%値(秒)", "%.1f"},
	{"idleRatio", "95%値の空PC比(倍)", "%.1f"},
	{"batchTime", "一括処理の全体時間(秒)", "%.0f"},
	{"batchDelta", "全体時間の増減 fifo比(%)", "%+.1f"},
	{"wasted", "捨てた計算(%)", "%.1f"},
	{"loads", "モデル読み込み(回)", "%.0f"},
	{"preempts", "割り込み(回)", "%.0f"},
	{"maxWait", "最長の待ち(秒)", "%.0f"},
	{"accuracy", "見分けの正解率(%)", "%.0f"},
}

// pad は全角を2桁と数えて右を空ける。
func pad(s string, n int) string {
	w := 0
	for _, r := range s {
		w++
		if utf8.RuneLen(r) >= 3 {
			w++
		}
	}
	return s + strings.Repeat(" ", max(0, n-w))
}

func row(w io.Writer, label string, cells []string) {
	line := pad(label, 30)
	for _, c := range cells {
		line += pad(c, 22)
	}
	fmt.Fprintln(w, strings.TrimRight(line, " "))
}

func header(w io.Writer, sums []sim.Summary) {
	var cells []string
	for _, s := range sums {
		cells = append(cells, fmt.Sprintf("%s 枠%d", s.Policy, s.Parallel))
	}
	row(w, "指標", cells)
}

// printFixed は継続アプリの件数をそろえた場合の表。
func printFixed(w io.Writer, sc sim.Scenario, sums []sim.Summary) {
	fmt.Fprintf(w, "\n-- %s: 件数をそろえた補助の比較(チャットなど継続アプリの件数が全列で同じ) --\n", sc.Name)
	header(w, sums)
	line := func(label string, f func(sim.Summary) string) {
		var c []string
		for _, s := range sums {
			c = append(c, f(s))
		}
		row(w, label, c)
	}
	stat := func(key, format string) func(sim.Summary) string {
		return func(s sim.Summary) string {
			st, ok := s.Stats[key]
			if !ok {
				return "-"
			}
			return fmt.Sprintf(format, st.Median)
		}
	}
	if len(sums) > 0 && sums[0].PooledCount > 0 {
		line("チャット件数(全種)", func(s sim.Summary) string { return fmt.Sprint(s.PooledCount) })
		line("最初の1文字 中央値(秒)", func(s sim.Summary) string { return fmt.Sprintf("%.1f", s.PooledMedian) })
		line("最初の1文字 95%値(秒)", func(s sim.Summary) string { return fmt.Sprintf("%.1f", s.PooledP95) })
		line("返答中の停止 最大(秒)", func(s sim.Summary) string { return fmt.Sprintf("%.1f", s.PooledStallMax) })
		line("完了まで 中央値(秒)", func(s sim.Summary) string { return fmt.Sprintf("%.1f", s.PooledDoneMedian) })
		line("完了まで 95%値(秒)", func(s sim.Summary) string { return fmt.Sprintf("%.1f", s.PooledDoneP95) })
	}
	line("一括処理の全体時間(秒)", stat("batchTime", "%.0f"))
	line("全体時間の増減 fifo比(%)", stat("batchDelta", "%+.1f"))
}

func printScenario(w io.Writer, sc sim.Scenario, sums []sim.Summary, seeds int, explicit bool) {
	mode := "自動の見分け"
	if explicit {
		mode = "優先度を指定"
	}
	fmt.Fprintf(w, "\n== %s: %s / 種%d個 / %s ==\n", sc.Name, sc.Title, seeds, mode)
	fmt.Fprintln(w, "値は種ごとの中央値 [最小〜最大]")
	header(w, sums)
	var cells []string
	for _, m := range metrics {
		cells = nil
		found := false
		for _, s := range sums {
			st, ok := s.Stats[m.key]
			// 到着順は優先度を使わないので、見分けは評価しない。
			if !ok || (m.key == "accuracy" && s.Policy == sched.PolicyFIFO) {
				cells = append(cells, "-")
				continue
			}
			found = true
			cells = append(cells, fmt.Sprintf(m.format+" ["+m.format+"〜"+m.format+"]", st.Median, st.Min, st.Max))
		}
		if found {
			row(w, m.label, cells)
		}
	}
	if len(sums) == 0 || sums[0].PooledCount == 0 {
		return
	}
	pooled := func(label string, f func(sim.Summary) string) {
		var c []string
		for _, s := range sums {
			c = append(c, f(s))
		}
		row(w, label, c)
	}
	sec := func(v float64) string { return fmt.Sprintf("%.1f", v) }
	pooled("全種まとめ 件数", func(s sim.Summary) string { return fmt.Sprint(s.PooledCount) })
	pooled("全種まとめ 中央値(秒)", func(s sim.Summary) string { return sec(s.PooledMedian) })
	pooled("全種まとめ 95%値(秒)", func(s sim.Summary) string { return sec(s.PooledP95) })
	pooled("全種まとめ 最大(秒)", func(s sim.Summary) string { return sec(s.PooledMax) })
	pooled("全種まとめ 空PC比(倍)", func(s sim.Summary) string { return sec(s.PooledRatio) })
	pooled("全種まとめ 停止 95%値(秒)", func(s sim.Summary) string { return sec(s.PooledStallP95) })
	pooled("全種まとめ 停止 最大(秒)", func(s sim.Summary) string { return sec(s.PooledStallMax) })
	pooled("全種まとめ 完了 中央値(秒)", func(s sim.Summary) string { return sec(s.PooledDoneMedian) })
	pooled("全種まとめ 完了 95%値(秒)", func(s sim.Summary) string { return sec(s.PooledDoneP95) })
	// 診断: やり直し上限に達した仕事の後ろで待ったチャット。
	pooled("上限後ろの待ち 件数", func(s sim.Summary) string { return fmt.Sprintf("%d/%d", s.Blocked, s.PooledCount) })
	pooled("上限後ろの待ち 合計(秒)", func(s sim.Summary) string {
		return fmt.Sprintf("%.0f (待ちの%.0f%%)", s.BlockedSec, 100*s.BlockedSec/max(s.ChatWaitSec, 1e-9))
	})
	pooled("95%値以上のうち該当", func(s sim.Summary) string { return fmt.Sprintf("%d/%d", s.TailBlocked, s.TailCount) })
}

func printGates(w io.Writer, gates []gate) {
	verdict := func(b bool) string {
		if b {
			return "合格"
		}
		return "不合格"
	}
	fmt.Fprintln(w, "\n== 関門A ==")
	fmt.Fprintln(w, "条件: orcaのチャット95%値(全種まとめ)がfifoとpriorityの両方より短く、一括処理の全体時間の増加(中央値)がfifo比15%以内")
	for _, g := range gates {
		if g.Parallel == 0 {
			fmt.Fprintln(w, "[全枠数の最良どうし] チャットは規則ごとに95%値が最小の枠数、全体時間は最も速いfifoが基準")
		} else {
			fmt.Fprintf(w, "[枠%d]\n", g.Parallel)
		}
		if !g.Judged {
			fmt.Fprintln(w, "判定できません(batch-chat と long-gen を3規則すべてで実行してください)")
			continue
		}
		for _, r := range g.Rows {
			fmt.Fprintf(w, "%s: 95%%値 fifo %.1f秒(枠%d) / priority %.1f秒(枠%d) / orca %.1f秒(枠%d)、全体時間 %+.1f%%(fifo枠%d比) → %s\n",
				r.Scenario, r.FIFOP95, r.FIFOParallel, r.PrioP95, r.PrioParallel, r.OrcaP95, r.OrcaParallel,
				r.BatchDelta, r.FIFOBatchSlot, verdict(r.Pass))
		}
		fmt.Fprintln(w, "総合:", verdict(g.Pass))
	}
}
