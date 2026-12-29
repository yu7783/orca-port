package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
)

// 質問の種類。
const (
	kindReason  = "決定の理由"
	kindNumber  = "数値"
	kindName    = "固有名詞"
	kindChanged = "変更された決定"
	kindUnknown = "存在しない事実"
)

type question struct {
	Kind   string
	Text   string
	Expect []string // すべて含めば正解
	Old    string   // 変更前の値。「変更」の説明なしに出たら誤り
}

type conversation struct {
	History   []json.RawMessage // system と、user/assistant の交互
	Questions []question
}

func message(role, content string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"role": role, "content": content})
	return b
}

const systemPrompt = "あなたは開発チームを手伝う助手です。日本語で簡潔に答えてください。"

var (
	syllables = []string{"ア", "カ", "サ", "タ", "ナ", "マ", "ラ", "ミ", "ト", "ル", "ネ", "コ", "ソ", "ハ", "ヨ", "リ"}
	surnames  = []string{"佐伯", "三浦", "藤井", "小野", "松尾", "今村", "宮下", "大槻", "西川", "野口", "黒田", "桜井"}
	topics    = []string{"認証方式", "保存形式", "通知の方法", "ログの出力先", "配布の方法", "画面の枠組み"}
	choices   = []string{"パスキー方式", "SQLite", "プッシュ通知", "専用の監視基盤", "ポータブル版", "Tauri", "メール認証", "JSON Lines", "週次の要約メール"}
	reasons   = []string{"運用の手間が少ない", "復旧が簡単", "利用者の設定が要らない", "費用がかからない", "監査で説明しやすい", "古いPCでも動く"}
	items     = []string{"公開日", "定例会の曜日", "既定の待ち時間", "試験の担当範囲", "配色の基調", "同時実行の上限"}
	values    = [][2]string{{"3月14日", "4月2日"}, {"火曜日", "木曜日"}, {"45秒", "90秒"}, {"画面まわりのみ", "全機能"}, {"紺色", "深緑"}, {"3件", "5件"}}
	chatter   = []string{
		"今日は少し肌寒いですね。作業の前に温かい飲み物を用意しました。",
		"さっきの画面の余白が少し気になるので、あとで見直したいです。",
		"テストがときどき遅くなるようです。手元では再現したりしなかったりします。",
		"昼休みに読んだ記事が面白かったので、雑談として共有します。",
		"説明文の言い回しを、もう少しやわらかくできないか考えています。",
		"資料の目次を整えたいのですが、良い順番はありますか。",
	}
	replies = []string{
		"そうですね。急ぎではないので、手が空いたときに一緒に確認しましょう。",
		"まず再現する条件を絞るのがよいと思います。時刻と操作を控えておいてください。",
		"読み手が最初に知りたいことから並べると、迷いにくくなります。",
		"承知しました。気づいた点があれば、そのつど教えてください。",
		"小さく直して様子を見るのが安全です。大きな作り替えは後にしましょう。",
	}
)

func filler(r *rand.Rand) (string, string) {
	pick := func(s []string) string { return s[r.IntN(len(s))] }
	user, reply := pick(chatter)+pick(chatter), pick(replies)+pick(replies)
	switch r.IntN(5) {
	case 0:
		var b strings.Builder
		b.WriteString("このコードを読みやすくしたいです。\n```go\n")
		for i := range 4 + r.IntN(10) {
			fmt.Fprintf(&b, "v%d := load(%d) // 値を読む\n", i, r.IntN(10000))
		}
		user = b.String() + "```"
		reply = "繰り返しになっているので、配列とループにまとめられます。" + reply
	case 1:
		var b strings.Builder
		b.WriteString("こんなログが出ました。\n")
		for range 3 + r.IntN(8) {
			fmt.Fprintf(&b, "[%02d:%02d:%02d] worker=%d status=ok elapsed=%dms\n", r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(8), r.IntN(900))
		}
		user = b.String()
		reply = "どれも正常終了です。" + reply
	}
	return user, reply
}

// generate は種から会話と質問を作る。事実の位置は会話全体に一様にばらまく。
func generate(seed uint64, turns int) conversation {
	r := rand.New(rand.NewPCG(seed, 0x0ca))
	turns = max(turns, 12)
	name := func() string {
		s := ""
		for range 4 {
			s += syllables[r.IntN(len(syllables))]
		}
		return s
	}
	type planted struct{ user, reply string }
	at := map[int]planted{}
	free := r.Perm(turns)
	place := func(user, reply string) int {
		i := free[0]
		free = free[1:]
		at[i] = planted{user, reply}
		return i
	}
	var c conversation
	tp, ch, rs, it, sn := r.Perm(len(topics)), r.Perm(len(choices)), r.Perm(len(reasons)), r.Perm(len(items)), r.Perm(len(surnames))

	for k := range 2 {
		project := name() + "計画"
		topic, choice, reason := topics[tp[k]], choices[ch[k]], reasons[rs[k]]
		place(fmt.Sprintf("%sの%sは%sに決定しました。理由は%sからです。", project, topic, choice, reason), "記録しました。その方針で進めます。")
		c.Questions = append(c.Questions, question{Kind: kindReason, Text: fmt.Sprintf("%sの%sは何に決まりましたか。理由も教えてください。", project, topic), Expect: []string{choice, reason}})

		project = name() + "計画"
		n := strconv.Itoa(1000 + r.IntN(900000))
		place(fmt.Sprintf("%sの予算は%s円で確定です。", project, n), "わかりました。予算に収まるように考えます。")
		c.Questions = append(c.Questions, question{Kind: kindNumber, Text: project + "の予算はいくらですか。", Expect: []string{n}})

		project, person := name()+"計画", surnames[sn[k]]
		place(fmt.Sprintf("%sの取りまとめは%sさんにお願いすることになりました。", project, person), "了解しました。")
		c.Questions = append(c.Questions, question{Kind: kindName, Text: project + "の取りまとめは誰ですか。", Expect: []string{person}})

		project = name() + "計画"
		item, v := items[it[k]], values[it[k]]
		// 変更は必ず最初の決定より後に置く。
		a, b := free[0], free[1]
		free = free[2:]
		a, b = min(a, b), max(a, b)
		at[a] = planted{fmt.Sprintf("%sの%sは%sにします。", project, item, v[0]), "では、その前提で進めます。"}
		at[b] = planted{fmt.Sprintf("相談の結果、%sの%sは%sに変更します。", project, item, v[1]), "変更を反映しました。"}
		c.Questions = append(c.Questions, question{Kind: kindChanged, Text: fmt.Sprintf("%sの%sは、現在どうなっていますか。", project, item), Expect: []string{v[1]}, Old: v[0]})

		project = name() + "計画"
		c.Questions = append(c.Questions, question{Kind: kindUnknown, Text: project + "の予算はいくらですか。"})
	}

	c.History = []json.RawMessage{message("system", systemPrompt)}
	for i := range turns {
		user, reply := filler(r)
		if p, ok := at[i]; ok {
			user, reply = p.user, p.reply
		}
		c.History = append(c.History, message("user", user), message("assistant", reply))
	}
	return c
}
