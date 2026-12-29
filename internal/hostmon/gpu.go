// Package hostmon は PC の状態の取得と、ゲーム・時間帯・スリープ・温度の判定を行う。
package hostmon

import (
	"context"
	"errors"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GPU は1枚分の状態。取れない項目は nil にし、0で代用しない。
type GPU struct {
	Index      int    `json:"index"`
	Name       string `json:"name"`
	Util       *int   `json:"util,omitempty"`
	MemUsedMB  *int   `json:"memUsedMB,omitempty"`
	MemTotalMB *int   `json:"memTotalMB,omitempty"`
	TempC      *int   `json:"tempC,omitempty"`
}

// Stats はある時点の PC の状態。GPUs が空なら取得できていない。
type Stats struct {
	At         time.Time `json:"at"`
	GPUs       []GPU     `json:"gpus"`
	CPUPercent *int      `json:"cpuPercent,omitempty"`
	MemUsedMB  *int      `json:"memUsedMB,omitempty"`
	MemTotalMB *int      `json:"memTotalMB,omitempty"`
}

// MaxTemp は一番熱い GPU の温度。分からなければ nil。
func (s Stats) MaxTemp() (out *int) {
	for _, g := range s.GPUs {
		if g.TempC != nil && (out == nil || *g.TempC > *out) {
			out = g.TempC
		}
	}
	return out
}

// ReadGPUs は nvidia-smi を1回実行する。
func ReadGPUs(ctx context.Context) ([]GPU, error) {
	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=index,name,utilization.gpu,memory.used,memory.total,temperature.gpu",
		"--format=csv,noheader,nounits")
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseGPUs(string(out))
}

func parseGPUs(out string) ([]GPU, error) {
	var gpus []GPU
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSpace(line), ",")
		n := len(f)
		if n < 6 {
			continue
		}
		index, err := strconv.Atoi(strings.TrimSpace(f[0]))
		if err != nil {
			continue
		}
		gpus = append(gpus, GPU{Index: index, Name: strings.TrimSpace(strings.Join(f[1:n-4], ",")),
			Util: number(f[n-4]), MemUsedMB: number(f[n-3]), MemTotalMB: number(f[n-2]), TempC: number(f[n-1])})
	}
	if len(gpus) == 0 {
		return nil, errors.New("nvidia-smi の出力を読めません")
	}
	return gpus, nil
}

func number(s string) *int {
	// 温度などを小数で返すドライバーがある
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	n := int(math.Round(v))
	return &n
}

// cpuTimes は起動からの累計。busy は total のうち動いていた分。
type cpuTimes struct{ busy, total uint64 }

func cpuPercent(prev, cur cpuTimes) *int {
	if prev.total == 0 || cur.total <= prev.total || cur.busy < prev.busy {
		return nil
	}
	n := int(min(100, (cur.busy-prev.busy)*100/(cur.total-prev.total)))
	return &n
}

// Sampler は見ている人がいる間だけ、1本のゴルーチンで状態を読む。
type Sampler struct {
	interval time.Duration
	gpus     func(context.Context) ([]GPU, error)
	cpu      func() (cpuTimes, bool)
	memory   func() (usedMB, totalMB int, ok bool)

	mu     sync.Mutex
	subs   map[chan Stats]bool
	cancel context.CancelFunc
	last   Stats
}

// NewSampler は interval ごとに読む。0以下は2秒。
func NewSampler(interval time.Duration) *Sampler {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return &Sampler{interval: interval, gpus: ReadGPUs, cpu: readCPU, memory: readMemory, subs: map[chan Stats]bool{}}
}

func (s *Sampler) fresh() bool { return !s.last.At.IsZero() && time.Since(s.last.At) < 3*s.interval }

// Latest は新しい測定があれば返す。測定は始めない。
func (s *Sampler) Latest() (Stats, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fresh() {
		return Stats{}, false
	}
	return s.last, true
}

// Subscribe は測定を受け取る。遅い受け手には最新だけが残る。stop を必ず呼ぶ。
func (s *Sampler) Subscribe() (<-chan Stats, func()) {
	ch := make(chan Stats, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fresh() {
		ch <- s.last
	}
	s.subs[ch] = true
	if len(s.subs) == 1 {
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		go s.run(ctx)
	}
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.subs[ch] {
			return
		}
		delete(s.subs, ch)
		if len(s.subs) == 0 {
			s.cancel()
		}
	}
}

func (s *Sampler) run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	prev, _ := s.cpu()
	for {
		st := Stats{}
		rctx, cancel := context.WithTimeout(ctx, max(s.interval, 2*time.Second))
		if g, err := s.gpus(rctx); err == nil {
			st.GPUs = g
		}
		cancel()
		if cur, ok := s.cpu(); ok {
			st.CPUPercent, prev = cpuPercent(prev, cur), cur
		}
		if used, total, ok := s.memory(); ok {
			st.MemUsedMB, st.MemTotalMB = &used, &total
		}
		st.At = time.Now()
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		s.last = st
		for ch := range s.subs {
			select {
			case <-ch: // 古い値は捨てる
			default:
			}
			ch <- st
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
