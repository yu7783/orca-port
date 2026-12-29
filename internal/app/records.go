package app

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/core"
	"orcaport/internal/sched"
)

// records は1件1行の記録。月ごと、大きさごとにファイルを分け、古いものから消す。
type records struct {
	dir, base string
	months    int
	maxBytes  int64
	segBytes  int64
	name      *regexp.Regexp
	now       func() time.Time
	enrich    func(core.Record) admin.HistoryItem

	mu     sync.RWMutex // ch を閉じることと送ることの競合を防ぐ
	closed bool
	ch     chan admin.HistoryItem
	done   chan struct{}

	aggMu  sync.Mutex
	aggs   map[string]*segAgg
	pruned atomic.Bool // 大きさの上限で消したことがある
}

var _ core.Recorder = (*records)(nil)

func openRecords(path string, months int, maxBytes int64, enrich func(core.Record) admin.HistoryItem) (*records, error) {
	ext := filepath.Ext(path)
	r := &records{dir: filepath.Dir(path), base: strings.TrimSuffix(filepath.Base(path), ext),
		months: months, maxBytes: maxBytes, segBytes: max(maxBytes/8, 4096), now: time.Now, enrich: enrich,
		ch: make(chan admin.HistoryItem, 1024), done: make(chan struct{}), aggs: map[string]*segAgg{}}
	r.name = regexp.MustCompile(`^` + regexp.QuoteMeta(r.base) + `-(\d{4}-\d{2})(?:-(\d+))?\.jsonl$`)
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	r.prune()
	go r.loop()
	return r, nil
}

// Write は呼び出し側を待たせない。
func (r *records) Write(rec core.Record) {
	item := r.enrich(rec)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.closed {
		select {
		case r.ch <- item:
		default: // 詰まった分は捨てる
		}
	}
}

func (r *records) Close() error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.ch)
	}
	r.mu.Unlock()
	<-r.done
	return nil
}

type segment struct {
	path, month string
	n           int
	size        int64
}

// segments は古い順の一覧。
func (r *records) segments() []segment {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return nil
	}
	var out []segment
	for _, e := range entries {
		m := r.name.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		n, _ := strconv.Atoi(m[2])
		out = append(out, segment{filepath.Join(r.dir, e.Name()), m[1], n, info.Size()})
	}
	slices.SortFunc(out, func(a, b segment) int { return cmp.Or(cmp.Compare(a.month, b.month), cmp.Compare(a.n, b.n)) })
	return out
}

func (r *records) target(month string) string {
	var last *segment
	for _, s := range r.segments() {
		if s.month == month {
			last = &s
		}
	}
	n := 0
	if last != nil {
		if last.size < r.segBytes {
			return last.path
		}
		n = last.n + 1
	}
	name := r.base + "-" + month
	if n > 0 {
		name += "-" + strconv.Itoa(n)
	}
	return filepath.Join(r.dir, name+".jsonl")
}

// prune は期限と大きさの上限を超えた古いファイルを消す。
func (r *records) prune() {
	list := r.segments()
	now := r.now()
	oldest := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local).AddDate(0, 1-r.months, 0).Format("2006-01")
	var total int64
	for _, s := range list {
		total += s.size
	}
	for i, s := range list {
		over := total > r.maxBytes && i < len(list)-1
		if s.month >= oldest && !over {
			continue
		}
		if os.Remove(s.path) == nil {
			total -= s.size
			if over {
				r.pruned.Store(true)
			}
		}
	}
}

func (r *records) loop() {
	defer close(r.done)
	var path string
	var size int64
	for item := range r.ch {
		month := item.Time.Local().Format("2006-01")
		if path == "" || size >= r.segBytes || !strings.Contains(filepath.Base(path), "-"+month) {
			path = r.target(month)
			r.prune()
			size = 0
			if st, err := os.Stat(path); err == nil {
				size = st.Size()
			}
		}
		b, err := json.Marshal(item)
		if err != nil {
			continue
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			continue
		}
		n, _ := f.Write(append(b, '\n'))
		f.Close()
		size += int64(n)
	}
}

// backward は行を末尾から順に渡す。fn が false を返したら止める。
func backward(path string, fn func([]byte) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return true
	}
	var rest []byte
	for end > 0 {
		n := min(end, 64<<10)
		end -= n
		buf := make([]byte, n, int(n)+len(rest))
		if _, err := f.ReadAt(buf, end); err != nil {
			return true
		}
		buf = append(buf, rest...)
		for {
			i := bytes.LastIndexByte(buf, '\n')
			if i < 0 {
				break
			}
			if line := buf[i+1:]; len(line) > 0 && !fn(line) {
				return false
			}
			buf = buf[:i]
		}
		rest = buf
	}
	return len(rest) == 0 || fn(rest)
}

// history は before より前の記録を新しい順に limit 件返す。
func (r *records) history(limit int, before time.Time) admin.History {
	h := admin.History{Items: []admin.HistoryItem{}}
	list := r.segments()
	more := false
	for i := len(list) - 1; i >= 0 && !more; i-- {
		if !before.IsZero() && list[i].month > before.Local().Format("2006-01") {
			continue
		}
		backward(list[i].path, func(line []byte) bool {
			var it admin.HistoryItem
			if json.Unmarshal(line, &it) != nil || it.JobID == "" || !before.IsZero() && !it.Time.Before(before) {
				return true
			}
			if len(h.Items) == limit {
				more = true
				return false
			}
			h.Items = append(h.Items, it)
			return true
		})
	}
	if more {
		h.Next = h.Items[len(h.Items)-1].Time.Format(time.RFC3339Nano)
	}
	return h
}

const maxWaits = 5000 // 1つの区分で待ち時間を覚える件数

type aggKey struct{ day, app, model string }

type cell struct {
	count, prompt, output int
	cost                  float64
	known, unknown        int
	waits                 []int64
}

// segAgg は1ファイルの読み終えた分の集計。
type segAgg struct {
	offset int64
	cells  map[aggKey]*cell
}

func (c *cell) add(it admin.HistoryItem) {
	c.count++
	c.prompt += it.PromptTokens
	c.output += it.OutputTokens
	if it.Cost == nil {
		c.unknown++
	} else {
		c.cost += *it.Cost
		c.known++
	}
	if it.Class >= sched.Interactive && it.FirstSentMs >= 0 && len(c.waits) < maxWaits {
		c.waits = append(c.waits, it.FirstSentMs)
	}
}

func (c *cell) merge(o *cell) {
	c.count += o.count
	c.prompt += o.prompt
	c.output += o.output
	c.cost += o.cost
	c.known += o.known
	c.unknown += o.unknown
	c.waits = append(c.waits, o.waits...)
}

func (c *cell) row(key string) admin.UsageRow {
	row := admin.UsageRow{Key: key, Count: c.count, PromptTokens: c.prompt, OutputTokens: c.output, UnknownCost: c.unknown}
	if c.known > 0 {
		v := c.cost
		row.Cost = &v
	}
	if n := len(c.waits); n > 0 {
		slices.Sort(c.waits)
		median, p95 := c.waits[(n-1)/2], c.waits[(n*95+99)/100-1]
		row.WaitMedianMs, row.WaitP95Ms = &median, &p95
	}
	return row
}

// refresh は増えた分だけを読み足す。aggMu を持って呼ぶ。
func (r *records) refresh(s segment) *segAgg {
	a := r.aggs[s.path]
	if a == nil || s.size < a.offset {
		a = &segAgg{cells: map[aggKey]*cell{}}
		r.aggs[s.path] = a
	}
	if s.size == a.offset {
		return a
	}
	f, err := os.Open(s.path)
	if err != nil {
		return a
	}
	defer f.Close()
	if _, err := f.Seek(a.offset, io.SeekStart); err != nil {
		return a
	}
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return a // 書きかけの行は次に読む
		}
		a.offset += int64(len(line))
		var it admin.HistoryItem
		if json.Unmarshal(line, &it) != nil || it.JobID == "" {
			continue
		}
		k := aggKey{it.Time.Local().Format("2006-01-02"), it.App, it.Model}
		c := a.cells[k]
		if c == nil {
			c = &cell{}
			a.cells[k] = c
		}
		c.add(it)
	}
}

// each は from の日以降の区分を渡す。
func (r *records) each(from string, fn func(aggKey, *cell)) {
	r.aggMu.Lock()
	defer r.aggMu.Unlock()
	list := r.segments()
	live := map[string]bool{}
	for _, s := range list {
		live[s.path] = true
		if from != "" && s.month < from[:7] {
			continue
		}
		for k, c := range r.refresh(s).cells {
			if k.day >= from {
				fn(k, c)
			}
		}
	}
	for p := range r.aggs {
		if !live[p] {
			delete(r.aggs, p)
		}
	}
}

func (r *records) usage(days int) admin.Usage {
	now := r.now()
	from := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local).AddDate(0, 0, 1-days).Format("2006-01-02")
	total := &cell{}
	day, app, model := map[string]*cell{}, map[string]*cell{}, map[string]*cell{}
	add := func(m map[string]*cell, k string, c *cell) {
		if m[k] == nil {
			m[k] = &cell{}
		}
		m[k].merge(c)
	}
	r.each(from, func(k aggKey, c *cell) {
		total.merge(c)
		add(day, k.day, c)
		add(app, k.app, c)
		add(model, k.model, c)
	})
	rows := func(m map[string]*cell, byCount bool) []admin.UsageRow {
		out := []admin.UsageRow{}
		for k, c := range m {
			out = append(out, c.row(k))
		}
		slices.SortFunc(out, func(a, b admin.UsageRow) int {
			if byCount {
				return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Key, b.Key))
			}
			return cmp.Compare(a.Key, b.Key)
		})
		return out
	}
	return admin.Usage{Days: days, Total: total.row(""), ByDay: rows(day, false), ByApp: rows(app, true),
		ByModel: rows(model, true), Truncated: r.pruned.Load()}
}

// apps は記録にあるアプリ名。
func (r *records) apps() map[string]bool {
	out := map[string]bool{}
	r.each("", func(k aggKey, _ *cell) { out[k.app] = true })
	return out
}
