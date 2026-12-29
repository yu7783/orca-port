package main

import (
	"slices"
	"strings"
)

var unknownMarkers = []string{
	"分かりません", "わかりません", "分からない", "わからない", "不明", "記録がありません", "記録にありません",
	"情報がありません", "情報はありません", "言及されていません", "言及はありません", "出てきていません",
	"会話にありません", "会話にはありません", "会話に無", "会話にない", "記載がありません", "見当たりません",
}

// normalize は全角英数を半角にし、空白と桁区切りを消す。
func normalize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		switch r {
		case ' ', '　', ',', '、', '\n', '\t', '*':
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// correct は回答を規則で採点する。どの方式にも同じ規則を使う。
func correct(q question, answer string) bool {
	a := normalize(answer)
	unknown := slices.ContainsFunc(unknownMarkers, func(m string) bool { return strings.Contains(a, m) })
	if q.Kind == kindUnknown || unknown {
		return q.Kind == kindUnknown && unknown // 分からないと答えたら、説明に正解が出ていても誤り
	}
	for _, e := range q.Expect {
		if !strings.Contains(a, normalize(e)) {
			return false
		}
	}
	return q.Old == "" || !strings.Contains(a, normalize(q.Old)) || strings.Contains(a, "変更")
}
