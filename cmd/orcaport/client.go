package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/sched"
)

type state struct {
	Snapshot sched.Snapshot `json:"snapshot"`
	Models   []struct {
		Name      string `json:"name"`
		State     string `json:"state"`
		LastError string `json:"lastError"`
	} `json:"models"`
	GPU *admin.GPU `json:"gpu"`
}

var classNames = []string{"background", "normal", "interactive", "urgent"}
var classLabels = []string{"裏方", "通常", "対話", "最優先"}

func className(c sched.Class) string {
	if c < 0 || int(c) >= len(classLabels) {
		return "?"
	}
	return classLabels[c]
}

type client struct{ base string }

func (c client) call(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// このPCとの通信はプロキシを通さない
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("Orca Port に接続できません。起動しているか確かめてください: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		var e struct {
			Error json.RawMessage `json:"error"`
		}
		json.NewDecoder(res.Body).Decode(&e)
		var v struct {
			Message string            `json:"message"`
			Fields  map[string]string `json:"fields"`
		}
		msg := ""
		if json.Unmarshal(e.Error, &v) != nil {
			json.Unmarshal(e.Error, &msg) // auth などは文字列
		} else {
			msg = v.Message
			for _, k := range slices.Sorted(maps.Keys(v.Fields)) {
				msg += "\n  " + k + ": " + v.Fields[k]
			}
		}
		if msg == "" {
			msg = res.Status
		}
		return errors.New(msg)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (c client) state() (s state, err error) {
	err = c.call(http.MethodGet, "/admin/api/state", nil, &s)
	return s, err
}

func (c client) status(w io.Writer) error {
	s, err := c.state()
	if err != nil {
		return err
	}
	running, waiting := 0, 0
	for _, j := range s.Snapshot.Jobs {
		if j.State == sched.Running {
			running++
		} else {
			waiting++
		}
	}
	paused := ""
	if s.Snapshot.Paused {
		paused = "（一時停止中）"
	}
	fmt.Fprintf(w, "動作中%s 規則=%s 実行中=%d 待機=%d\n", paused, s.Snapshot.Policy, running, waiting)
	if g := s.Snapshot.Gate; g.LocalStopped || g.BackgroundStopped {
		fmt.Fprintln(w, "停止条件: "+g.Detail)
	}
	if len(s.Snapshot.Loaded) > 0 {
		fmt.Fprintf(w, "読み込み済み: %s\n", strings.Join(s.Snapshot.Loaded, ", "))
	}
	for _, m := range s.Models {
		fmt.Fprintf(w, "モデル %s: %s %s\n", m.Name, m.State, m.LastError)
	}
	if g := s.GPU; g != nil && g.MemUsedMB != nil && g.MemTotalMB != nil {
		fmt.Fprintf(w, "VRAM: %d / %d MB\n", *g.MemUsedMB, *g.MemTotalMB)
	}
	return nil
}

var bundleID = regexp.MustCompile(`^b[0-9]+$`)

const queueUsage = `使い方:
  orcaport queue [list]
  orcaport queue move <束ID> top|last|<この束の前に置く>
  orcaport queue priority <束ID> background|normal|interactive|urgent
  orcaport queue hold|resume <束ID>
  orcaport queue cancel <束IDか仕事ID>
  orcaport queue pause|unpause`

func (c client) queue(w io.Writer, args []string) error {
	op := "list"
	if len(args) > 0 {
		op, args = args[0], args[1:]
	}
	need := map[string]int{"list": 0, "pause": 0, "unpause": 0, "hold": 1, "resume": 1, "cancel": 1, "move": 2, "priority": 2}
	if n, ok := need[op]; !ok || len(args) != n {
		return errors.New(queueUsage)
	}
	if op == "pause" || op == "unpause" {
		return c.call(http.MethodPost, "/admin/api/pause", map[string]any{"paused": op == "pause"}, nil)
	}
	if op == "cancel" && !bundleID.MatchString(args[0]) {
		return c.call(http.MethodPost, "/admin/api/jobs/"+args[0]+"/cancel", map[string]any{}, nil)
	}
	s, err := c.state()
	if err != nil {
		return err
	}
	if op == "list" {
		printQueue(w, s.Snapshot)
		return nil
	}
	if !bundleID.MatchString(args[0]) {
		return fmt.Errorf("束IDが不正です: %q(queue list で確かめてください)", args[0])
	}
	body := map[string]any{"version": s.Snapshot.Version}
	path := op
	switch op {
	case "move":
		switch args[1] {
		case "top":
			body["top"] = true
		case "last":
		default:
			body["before"] = args[1]
		}
	case "priority":
		i := 0
		for i < len(classNames) && classNames[i] != args[1] {
			i++
		}
		if i == len(classNames) {
			return errors.New(queueUsage)
		}
		body["class"] = i
	case "hold", "resume":
		path, body["held"] = "hold", op == "hold"
	}
	return c.call(http.MethodPost, "/admin/api/bundles/"+args[0]+"/"+path, body, nil)
}

func printQueue(w io.Writer, s sched.Snapshot) {
	if s.Paused {
		fmt.Fprintln(w, "一時停止中")
	}
	if s.Gate.LocalStopped || s.Gate.BackgroundStopped {
		fmt.Fprintln(w, "停止条件あり: "+s.Gate.Detail)
	}
	if len(s.Bundles) == 0 {
		fmt.Fprintln(w, "束はありません")
	}
	for _, b := range s.Bundles {
		note := ""
		if b.Held {
			note = " 保留"
		}
		if b.Reason != nil {
			note += " " + b.Reason.Detail
		}
		fmt.Fprintf(w, "%s [%s] %s (%s) 実行%d 待ち%d 完了%d 失敗%d%s\n",
			b.ID, className(b.Class), b.Label, b.Model, b.Running, b.Waiting, b.Done, b.Failed, note)
	}
	for _, j := range s.Jobs {
		fmt.Fprintf(w, "  %s %s %s %s\n", j.ID, j.BundleID, j.State, j.Model)
	}
}
