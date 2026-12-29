package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// settings は見張り役の設定(tray.json)。本体の config.json とは別に持つ。
type settings struct {
	CheckUpdates bool   `json:"checkUpdates"`
	UpdateRepo   string `json:"updateRepo,omitempty"`
}

func loadSettings(path string) settings {
	s := settings{CheckUpdates: true}
	if b, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(b, &s) != nil {
			s = settings{} // 読めない時は、勝手に通信しない
		}
	}
	return s
}

func (s settings) save(path string) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// runKey は「PC起動時に開始」を書く場所(HKCU の Run)。
type runKey interface {
	Get(name string) (string, bool, error)
	Set(name, value string) error
	Delete(name string) error
}

const runName = "OrcaPort"

type autostart struct {
	key runKey
	exe string
}

func (a autostart) command() string { return `"` + a.exe + `" -autostart` }

func (a autostart) enabled() bool {
	_, ok, err := a.key.Get(runName)
	return ok && err == nil
}

func (a autostart) set(on bool) error {
	if on {
		return a.key.Set(runName, a.command())
	}
	return a.key.Delete(runName)
}
