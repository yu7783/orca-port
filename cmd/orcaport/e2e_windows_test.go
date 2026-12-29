package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

const createNoWindow = 0x08000000

// ownGroup は見張り役と同じく、窓なしの別のプロセスグループで起動する。
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow | syscall.CREATE_NEW_PROCESS_GROUP}
}

// interrupt は相手のコンソールに接続して CTRL_BREAK を送る。
// 接続の切り替えが試験の実行に影響しないよう、別のプロセスで行う。
func interrupt(p *os.Process) error {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "ORCAPORT_TEST_BREAK="+strconv.Itoa(p.Pid))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w %s", err, out)
	}
	return nil
}

func interruptHelper() {
	pid, err := strconv.Atoi(os.Getenv("ORCAPORT_TEST_BREAK"))
	if err != nil {
		return
	}
	k := syscall.NewLazyDLL("kernel32.dll")
	k.NewProc("FreeConsole").Call()
	if r, _, err := k.NewProc("AttachConsole").Call(uintptr(pid)); r == 0 {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if r, _, err := k.NewProc("GenerateConsoleCtrlEvent").Call(syscall.CTRL_BREAK_EVENT, uintptr(pid)); r == 0 {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
