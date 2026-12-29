//go:build !windows

package hostmon

import (
	"errors"
	"os/exec"
)

func hideWindow(*exec.Cmd)          {}
func readCPU() (cpuTimes, bool)     { return cpuTimes{}, false }
func readMemory() (int, int, bool)  { return 0, 0, false }
func setExecutionState(bool)        {}
func FullscreenApp() (string, bool) { return "", false }

// ListProcesses は Windows 以外では使えない。
func ListProcesses() ([]Process, error) {
	return nil, errors.New("この OS ではプロセスの一覧を取得できません")
}
