package sched

import (
	"strconv"
	"time"
)

type bundle struct {
	id, key, app, label, model string

	class     Class
	source    ClassSource
	reqClass  *Class // 最後にリクエストで指定された優先度
	held      bool
	pinned    bool
	pinSeq    int64 // 大きいほど前
	rank      int   // 手動の順番。0は指定なし
	rankClass Class

	waiting, running, done, failed, total int

	last   time.Time // 最後の到着か完了
	served int64     // 最後に開始した順番(束の間のラウンドロビン)

	ran, lost time.Duration // 累計の計算時間と、割り込みで失った分

	outEMA    float64
	promptEMA float64
	samples   int
}

func (s *scheduler) ended(now time.Time, b *bundle) bool {
	return b.waiting == 0 && b.running == 0 && now.Sub(b.last) > s.cfg.BundleIdle
}

func bundleKey(r Request) string {
	if r.BundleKey != "" {
		return "k\x00" + r.App + "\x00" + r.BundleKey
	}
	return "a\x00" + r.App + "\x00" + r.Model + "\x00" + strconv.FormatBool(r.Stream)
}

// bundleFor は tick の後に呼ぶ。終了した束は既に取り除かれている。
func (s *scheduler) bundleFor(r Request) *bundle {
	key := bundleKey(r)
	b := s.keys[key]
	if b == nil {
		s.bunSeq++
		label := r.App
		if label == "" {
			label = "不明なアプリ"
		}
		b = &bundle{id: "b" + strconv.FormatInt(s.bunSeq, 10), key: key, app: r.App, label: label, source: ByInference, class: Normal}
		s.keys[key] = b
		s.bundles = append(s.bundles, b)
	}
	if r.BundleLabel != "" {
		b.label = r.BundleLabel
	}
	b.model = r.Model
	if r.BundleTotal > 0 {
		b.total = r.BundleTotal
	}
	return b
}

func (s *scheduler) findBundle(id string) *bundle {
	for _, b := range s.bundles {
		if b.id == id {
			return b
		}
	}
	return nil
}

func (s *scheduler) setClass(b *bundle, c Class, src ClassSource) {
	if b.class != c {
		b.rank = 0
		if c != Background {
			for _, j := range s.active {
				if j.bundle == b {
					j.aged = false
				}
			}
		}
	}
	b.class, b.source = c, src
}
