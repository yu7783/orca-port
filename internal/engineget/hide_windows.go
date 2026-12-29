package engineget

import (
	"os/exec"
	"syscall"
)

// 常駐ソフトから呼ぶので、黒い窓を出さない。
func hide(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} }
