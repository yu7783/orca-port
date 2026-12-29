package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// welcome は設定が無い初回に、画面を1回だけ開くための覚え。
type welcome struct{ pending bool }

func newWelcome(dataDir string) welcome {
	_, err := os.Stat(filepath.Join(dataDir, "config.json"))
	return welcome{pending: errors.Is(err, os.ErrNotExist)}
}

// due は本体が応答した時に呼ぶ。開くべきなら1回だけ true。
func (w *welcome) due() bool {
	due := w.pending
	w.pending = false
	return due
}

// coreBase は本体の受け口。config.json の port(既定18100)に合わせる。
func coreBase(dataDir string) string {
	var c struct {
		Port int `json:"port"`
	}
	if b, err := os.ReadFile(filepath.Join(dataDir, "config.json")); err == nil {
		json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &c)
	}
	if c.Port <= 0 || c.Port > 65535 {
		c.Port = 18100
	}
	return "http://127.0.0.1:" + strconv.Itoa(c.Port)
}

type coreAPI struct{ base string }

var apiClient = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}} // プロキシを通さない

type coreStatus struct {
	Running, Waiting int
	Paused           bool
	Stopped          string // 停止条件(ゲーム中など)の理由
}

func (a coreAPI) status() (coreStatus, error) {
	var s coreStatus
	res, err := apiClient.Get(a.base + "/admin/api/state")
	if err != nil {
		return s, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return s, errors.New(res.Status)
	}
	var v struct {
		Snapshot struct {
			Paused bool `json:"paused"`
			Gate   struct {
				LocalStopped      bool   `json:"localStopped"`
				BackgroundStopped bool   `json:"backgroundStopped"`
				Detail            string `json:"detail"`
			} `json:"gate"`
			Jobs []struct {
				State string `json:"state"`
			} `json:"jobs"`
		} `json:"snapshot"`
	}
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return s, err
	}
	for _, j := range v.Snapshot.Jobs {
		if j.State == "running" {
			s.Running++
		} else {
			s.Waiting++
		}
	}
	s.Paused = v.Snapshot.Paused
	if g := v.Snapshot.Gate; g.LocalStopped || g.BackgroundStopped {
		if s.Stopped = g.Detail; s.Stopped == "" {
			s.Stopped = "停止条件に当たっています"
		}
	}
	return s, nil
}

func (a coreAPI) pause(on bool) error {
	b, _ := json.Marshal(map[string]bool{"paused": on})
	res, err := apiClient.Post(a.base+"/admin/api/pause", "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode >= 300 {
		return errors.New(res.Status)
	}
	return nil
}

// summary はメニューと吹き出しに出す1行ずつの状態。
func summary(state runState, reason string, s coreStatus, apiErr error) []string {
	switch state {
	case failed:
		return []string{"本体を起動できません", reason}
	case restarting:
		return []string{"本体を起動し直しています", reason}
	case stopped:
		return []string{"本体は止まっています"}
	}
	if apiErr != nil {
		return []string{"本体の状態を確認中"}
	}
	lines := []string{fmt.Sprintf("実行中 %d件・待機 %d件", s.Running, s.Waiting)}
	if s.Paused {
		lines = append(lines, "一時停止中")
	}
	if s.Stopped != "" {
		lines = append(lines, "停止中: "+s.Stopped)
	}
	return lines
}
