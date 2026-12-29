package hostmon

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
)

// Process は起動中のプロセス。
type Process struct {
	PID  uint32
	Name string // 実行ファイル名
}

// GameConfig はゲームの監視の設定。
type GameConfig struct {
	Names    []string      // 実行ファイル名。大文字小文字は区別しない
	Grace    time.Duration // すべて終わってから終了とみなすまで。0は30秒、負は猶予なし
	Interval time.Duration // 確認の間隔。0は3秒
	List     func() ([]Process, error)
	// 呼び出しは Run のゴルーチンから順番に行う。
	OnGameStart func(name string)
	OnGameEnd   func()
}

// GameMonitor は指定した実行ファイルの起動と終了を見る。
type GameMonitor struct {
	cfg GameConfig

	mu     sync.Mutex
	names  []string
	active bool
	gone   time.Time // いなくなった時刻。ゼロなら起動中
}

// NewGameMonitor は監視を作る。Run で始める。
func NewGameMonitor(c GameConfig) *GameMonitor {
	if c.Grace == 0 {
		c.Grace = 30 * time.Second
	}
	if c.Interval <= 0 {
		c.Interval = 3 * time.Second
	}
	if c.List == nil {
		c.List = ListProcesses
	}
	m := &GameMonitor{cfg: c}
	m.SetNames(c.Names)
	return m
}

// SetNames は監視する名前を入れ替える。
func (m *GameMonitor) SetNames(names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.names = slices.Clone(names)
}

// Poll はすぐ1回確かめる。起動時に使う。Run を始める前に呼ぶ。
func (m *GameMonitor) Poll() { m.check(time.Now()) }

// SetGrace は終了とみなすまでの猶予を変える。0は30秒、負は猶予なし。
func (m *GameMonitor) SetGrace(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d == 0 {
		d = 30 * time.Second
	}
	m.cfg.Grace = d
}

// Active はゲーム中(猶予を含む)かを返す。
func (m *GameMonitor) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// Run は ctx が終わるまで監視する。名前がなく、ゲーム中でもなければ一覧を取らない。
func (m *GameMonitor) Run(ctx context.Context) {
	t := time.NewTicker(m.cfg.Interval)
	defer t.Stop()
	for {
		m.check(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *GameMonitor) check(now time.Time) {
	m.mu.Lock()
	names, active, grace := m.names, m.active, m.cfg.Grace
	m.mu.Unlock()
	if len(names) == 0 && !active {
		return
	}
	found := ""
	if len(names) > 0 {
		procs, err := m.cfg.List()
		if err != nil {
			return // 分からないときは状態を変えない
		}
		for _, p := range procs {
			if slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, p.Name) }) {
				found = p.Name
				break
			}
		}
	}
	var start, end bool
	m.mu.Lock()
	switch {
	case found != "":
		start, m.active, m.gone = !m.active, true, time.Time{}
	case m.active:
		if m.gone.IsZero() {
			m.gone = now
		}
		if now.Sub(m.gone) >= grace {
			end, m.active, m.gone = true, false, time.Time{}
		}
	}
	m.mu.Unlock()
	if start && m.cfg.OnGameStart != nil {
		m.cfg.OnGameStart(found)
	}
	if end && m.cfg.OnGameEnd != nil {
		m.cfg.OnGameEnd()
	}
}

// 全画面になっても、ゲームの候補にしないもの。
var notGames = []string{
	"explorer.exe", "chrome.exe", "msedge.exe", "firefox.exe", "brave.exe", "opera.exe", "vivaldi.exe",
	"vlc.exe", "mpc-hc64.exe", "mpv.exe", "wmplayer.exe", "microsoft.media.player.exe",
	"powerpnt.exe", "acrord32.exe", "acrobat.exe", "windowsterminal.exe", "code.exe",
	"applicationframehost.exe", "mstsc.exe", "zoom.exe", "ms-teams.exe",
	"lockapp.exe", "searchhost.exe", "startmenuexperiencehost.exe", "shellexperiencehost.exe",
}

func notGame(name string) bool { return slices.Contains(notGames, strings.ToLower(name)) }

// Suggester は全画面が続いたアプリを、一度だけゲームの候補として示す。
// 何かを止めるのは利用者が登録した後にする。
type Suggester struct {
	After time.Duration // 続く時間。0は2分

	name     string
	since    time.Time
	proposed map[string]bool
}

// Observe は FullscreenApp の結果を定期的に渡す。並行には呼ばない。
func (s *Suggester) Observe(now time.Time, name string, fullscreen bool) (string, bool) {
	name = strings.ToLower(name)
	if !fullscreen || notGame(name) {
		s.name = ""
		return "", false
	}
	if name != s.name {
		s.name, s.since = name, now
	}
	after := s.After
	if after <= 0 {
		after = 2 * time.Minute
	}
	if now.Sub(s.since) < after || s.proposed[name] {
		return "", false
	}
	if s.proposed == nil {
		s.proposed = map[string]bool{}
	}
	s.proposed[name] = true
	return name, true
}
