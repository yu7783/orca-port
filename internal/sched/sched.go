package sched

import (
	"errors"
	"fmt"
	"time"
)

var (
	errNotRunning = errors.New("実行中の仕事ではありません")
)

const (
	recentIDs = 10000          // 終了済みIDを覚えておく数(二重投入の検出用)
	appTTL    = 24 * time.Hour // 利用者の修正がないアプリの記録を捨てるまで
)

type job struct {
	req      Request
	seq      int64
	bundle   *bundle
	model    int
	state    JobState
	arrived  time.Time
	restarts int
	aged     bool // 裏方が待ちすぎて通常扱いになった

	cached    int       // 中断後もキャッシュに残る入力の量
	heldSince time.Time // 対話の返答中のため最初に後回しにした時刻
	overdue   bool      // 後回しの上限に達した
	forced    bool      // 後回しの上限により返答中に始めた
	borrowed  bool      // 予約枠を借りて実行中
	starved   bool      // 後回しが続き、モデル親和を無視する
	weight    float64   // 先送りで何件分を代表するか。0は1件

	started      time.Time
	computeStart time.Time // 読み込みを除いた計算の開始
	loading      bool
	outputTokens int
	sent         bool
}

// stop は割り込んだが後始末が済んでいない枠。
type stop struct {
	id     string
	forJob string // この仕事のために止めた
	model  int
	bundle *bundle
	seq    int64
}

type scheduler struct {
	cfg    Config
	models []*model
	byName map[string]int

	active   []*job // 待機と実行中。到着順
	jobs     map[string]*job
	stopping []stop

	bundles []*bundle // 作成順
	keys    map[string]*bundle
	apps    map[string]*app

	done     map[string]bool
	doneRing []string
	doneNext int

	gate     Gate
	forcedAt time.Time // 後回しの上限で返答中に始めた時刻

	highAt   time.Time // 最後に対話以上の依頼が届いた時刻
	highGap  float64   // その間隔の指数移動平均(秒)
	highGaps int

	lastHigh  time.Time // 対話以上の仕事が最後にあった時刻
	reserving bool      // 対話用の枠を空けている

	paused   bool
	version  int64
	jobSeq   int64
	bunSeq   int64
	startSeq int64
	pinSeq   int64
}

var _ Scheduler = (*scheduler)(nil)

// New は設定を検査してキューを作る。
func New(cfg Config) (Scheduler, error) {
	cfg, err := normalize(cfg)
	if err != nil {
		return nil, err
	}
	s := &scheduler{
		cfg:    cfg,
		byName: map[string]int{},
		jobs:   map[string]*job{},
		keys:   map[string]*bundle{},
		apps:   map[string]*app{},
		done:   map[string]bool{},
	}
	for i, spec := range cfg.Models {
		s.models = append(s.models, newModel(spec))
		s.byName[spec.Name] = i
	}
	return s, nil
}

func normalize(c Config) (Config, error) {
	d := DefaultConfig()
	if c.Policy == "" {
		c.Policy = d.Policy
	}
	if c.VRAMReserve == 0 {
		c.VRAMReserve = d.VRAMReserve
	}
	if c.MaxRemote == 0 {
		c.MaxRemote = d.MaxRemote
	}
	if c.IdleUnload == 0 {
		c.IdleUnload = d.IdleUnload
	}
	if c.MaxParallel == 0 {
		c.MaxParallel = d.MaxParallel
	}
	if c.ReserveInteractive == 0 {
		c.ReserveInteractive = d.ReserveInteractive
	}
	if c.ReserveWindow == 0 {
		c.ReserveWindow = d.ReserveWindow
	}
	if c.ChatPrefillMax == 0 {
		c.ChatPrefillMax = d.ChatPrefillMax
	}
	if c.ChatDeferMax == 0 {
		c.ChatDeferMax = d.ChatDeferMax
	}
	if c.BundleIdle == 0 {
		c.BundleIdle = d.BundleIdle
	}
	if c.AgingAfter == 0 {
		c.AgingAfter = d.AgingAfter
	}
	if c.ModelStickMax == 0 {
		c.ModelStickMax = d.ModelStickMax
	}
	if c.PreemptMaxRestarts == 0 {
		c.PreemptMaxRestarts = d.PreemptMaxRestarts
	}
	if c.PreemptMinRemain == 0 {
		c.PreemptMinRemain = d.PreemptMinRemain
	}
	if c.PreemptMaxProgress == 0 {
		c.PreemptMaxProgress = d.PreemptMaxProgress
	}

	// 負の値は「無効」
	c.VRAMReserve = max(c.VRAMReserve, 0)
	c.ReserveInteractive = max(c.ReserveInteractive, 0)
	c.PreemptMaxRestarts = max(c.PreemptMaxRestarts, 0)

	bad := func(format string, a ...any) (Config, error) {
		return c, fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, a...)...)
	}
	switch c.Policy {
	case PolicyFIFO, PolicyPriority, PolicyOrca:
	default:
		return bad("未知の規則 %q", c.Policy)
	}
	if c.VRAMMB < 0 || !(c.VRAMReserve < 1) {
		return bad("VRAMの指定")
	}
	if c.MaxParallel < 0 || c.MaxRemote < 0 {
		return bad("回数の指定")
	}
	if c.BundleIdle < 0 || c.AgingAfter < 0 || c.ModelStickMax < 0 || c.PreemptMinRemain < 0 || c.ReserveWindow < 0 || c.ChatDeferMax < 0 {
		return bad("時間の指定")
	}
	if !(c.PreemptMaxProgress > 0 && c.PreemptMaxProgress <= 1) {
		return bad("進み具合の指定")
	}

	models := append([]ModelSpec(nil), c.Models...)
	seen := map[string]bool{}
	for i := range models {
		m := &models[i]
		if m.Name == "" || seen[m.Name] {
			return bad("モデル名が空か重複 %q", m.Name)
		}
		seen[m.Name] = true
		if m.Slots == 0 {
			m.Slots = 1
		}
		if m.Slots < 0 || m.VRAMMB < 0 || m.LoadTime < 0 || m.PrefillTPS < 0 || m.GenerateTPS < 0 || m.DefaultOutTk < 0 {
			return bad("モデル %q の値", m.Name)
		}
	}
	c.Models = models

	apps := map[string]Class{}
	for k, v := range c.AppClass {
		if v < Background || v > Urgent {
			return bad("アプリ %q の優先度", k)
		}
		apps[k] = min(v, Interactive) // 最優先は手動でのみ付く
	}
	c.AppClass = apps
	return c, nil
}

func (s *scheduler) remember(id string) {
	if len(s.doneRing) < recentIDs {
		s.doneRing = append(s.doneRing, id)
	} else {
		delete(s.done, s.doneRing[s.doneNext])
		s.doneRing[s.doneNext] = id
		s.doneNext = (s.doneNext + 1) % recentIDs
	}
	s.done[id] = true
}

// tick は時刻の経過だけで起きる変化(待ちすぎ・束の終了)を反映する。
func (s *scheduler) tick(now time.Time) {
	if s.cfg.Policy == PolicyOrca {
		for _, j := range s.active {
			if j.state != Waiting {
				continue
			}
			if !j.aged && j.bundle.class == Background && now.Sub(j.arrived) > s.cfg.AgingAfter {
				j.aged = true
				s.version++
			}
			if v := !j.heldSince.IsZero() && !now.Before(s.overdueAt(j)); v != j.overdue {
				j.overdue = v
				s.version++
			}
			if v := s.starving(now, j); v != j.starved {
				j.starved = v
				s.version++
			}
		}
	}
	keep := s.bundles[:0]
	for _, b := range s.bundles {
		if !s.ended(now, b) {
			keep = append(keep, b)
			continue
		}
		if s.keys[b.key] == b {
			delete(s.keys, b.key)
		}
		s.version++
	}
	clear(s.bundles[len(keep):])
	s.bundles = keep
	for name, a := range s.apps {
		if a.userClass == nil && a.active == 0 && now.Sub(a.lastSeen) > appTTL {
			delete(s.apps, name)
		}
	}
	s.markReserve(now)
}

// markReserve は対話用の枠を空けるかを更新する。
func (s *scheduler) markReserve(now time.Time) {
	if s.cfg.Policy != PolicyOrca || s.cfg.MaxParallel < 2 {
		return
	}
	for _, j := range s.active {
		if !j.bundle.held && !s.remote(j.model) && s.classOf(j) >= Interactive {
			s.lastHigh = now
			break
		}
	}
	if v := !s.lastHigh.IsZero() && now.Sub(s.lastHigh) <= s.cfg.ReserveWindow; v != s.reserving {
		s.reserving = v
		s.version++
	}
}

func (s *scheduler) remote(m int) bool { return s.models[m].spec.Remote }

func (s *scheduler) classOf(j *job) Class {
	if j.aged && j.bundle.class == Background {
		return Normal
	}
	return j.bundle.class
}
