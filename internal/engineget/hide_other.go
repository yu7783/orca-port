//go:build !windows

package engineget

import "os/exec"

func hide(*exec.Cmd) {}
