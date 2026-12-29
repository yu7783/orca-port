package hostmon

import (
	"slices"
	"time"
)

// Window は1つの時間帯。Start と End は0時からの分で、End は含まない。
// End が Start 以下なら翌日まで(等しければ24時間)。
type Window struct {
	Start int            `json:"start"`
	End   int            `json:"end"`
	Days  []time.Weekday `json:"days,omitempty"` // 開始する曜日。空は毎日
}

// Schedule は時間帯の集まり。
type Schedule struct {
	Windows  []Window
	Location *time.Location // nil は time.Local
}

// scanDays 先まで切れ目がなければ「変わらない」とする。
const scanDays = 15

// State は now が時間帯の中かと、次に変わる時刻を返す。変わらないなら next はゼロ。
//
// 時刻は壁時計で解釈する。夏時間で存在しない時刻は切り替わった直後、
// 2回ある時刻は早い方とする。
func (s Schedule) State(now time.Time) (active bool, next time.Time) {
	loc := s.Location
	if loc == nil {
		loc = time.Local
	}
	y, mo, d := now.In(loc).Date()
	type span struct{ from, to time.Time }
	var spans []span
	for off := -2; off <= scanDays; off++ {
		day := time.Date(y, mo, d+off, 12, 0, 0, 0, time.UTC)
		for _, w := range s.Windows {
			if len(w.Days) > 0 && !slices.Contains(w.Days, day.Weekday()) {
				continue
			}
			end := w.End
			if end <= w.Start {
				end += 24 * 60
			}
			yy, mm, dd := day.Date()
			sp := span{wallTime(yy, mm, dd, w.Start, loc), wallTime(yy, mm, dd, end, loc)}
			if sp.to.After(sp.from) && sp.to.After(now) {
				spans = append(spans, sp)
			}
		}
	}
	if len(spans) == 0 {
		return false, time.Time{}
	}
	slices.SortFunc(spans, func(a, b span) int { return a.from.Compare(b.from) })
	cur := spans[0]
	for _, sp := range spans[1:] {
		if sp.from.After(cur.to) {
			break
		}
		if sp.to.After(cur.to) {
			cur.to = sp.to
		}
	}
	if cur.from.After(now) {
		return false, cur.from
	}
	if cur.to.Sub(now) > (scanDays-2)*24*time.Hour {
		return true, time.Time{}
	}
	return true, cur.to
}

// wallTime は壁時計が指定の時刻以上になる最初の瞬間を返す。
func wallTime(y int, m time.Month, d, minutes int, loc *time.Location) time.Time {
	want := time.Date(y, m, d, 0, minutes, 0, 0, time.UTC)
	wall := func(t time.Time) time.Time {
		t = t.In(loc)
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	}
	// 前後の日の時差を両方試す。
	var lo, hi, best time.Time
	for _, probe := range []time.Duration{-36 * time.Hour, 36 * time.Hour} {
		_, off := want.Add(probe).In(loc).Zone()
		c := want.Add(-time.Duration(off) * time.Second)
		if wall(c).Equal(want) && (best.IsZero() || c.Before(best)) {
			best = c
		}
		if lo.IsZero() || c.Before(lo) {
			lo = c
		}
		if c.After(hi) {
			hi = c
		}
	}
	if !best.IsZero() {
		return best.In(loc)
	}
	// 存在しない時刻。切り替わりの瞬間を二分探索する。
	a, b := lo.Unix()-1, hi.Unix()
	for a+1 < b {
		mid := a + (b-a)/2
		if wall(time.Unix(mid, 0)).Before(want) {
			a = mid
		} else {
			b = mid
		}
	}
	return time.Unix(b, 0).In(loc)
}
