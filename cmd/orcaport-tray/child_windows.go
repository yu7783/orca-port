package main

import (
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procCreateJobObject          = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32.NewProc("TerminateJobObject")
	procAttachConsole            = kernel32.NewProc("AttachConsole")
	procFreeConsole              = kernel32.NewProc("FreeConsole")
	procGenerateConsoleCtrlEvent = kernel32.NewProc("GenerateConsoleCtrlEvent")
)

const (
	createNoWindow  = 0x08000000
	jobKillOnClose  = 0x2000
	ctrlBreak       = 1
	processSetQuota = 0x0100
)

type jobLimits struct {
	PerProcessUserTime, PerJobUserTime int64
	LimitFlags                         uint32
	MinWorkingSet, MaxWorkingSet       uintptr
	ActiveProcessLimit                 uint32
	Affinity                           uintptr
	PriorityClass, SchedulingClass     uint32
	IO                                 [6]uint64
	ProcessMemory, JobMemory           uintptr
	PeakProcessMemory, PeakJobMemory   uintptr
}

type coreProc struct {
	cmd         *exec.Cmd
	job         uintptr
	done        chan struct{}
	out         *tail
	stopTimeout time.Duration
}

// startCore は本体を窓なしで起動する。見張り役が落ちた場合に本体や
// llama-server が残らないよう、Job に入れる。
func startCore(path string, args, env []string, log io.Writer) (*coreProc, error) {
	p := &coreProc{done: make(chan struct{}), out: &tail{}, stopTimeout: 30 * time.Second}
	cmd := exec.Command(path, args...)
	cmd.Env = env
	w := io.MultiWriter(log, p.out)
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = 5 * time.Second
	// 別のプロセスグループにして、そこだけに終了の合図を送れるようにする
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow | syscall.CREATE_NEW_PROCESS_GROUP}
	job, _, err := procCreateJobObject.Call(0, 0)
	if job == 0 {
		return nil, fmt.Errorf("Job Object を作れません: %w", err)
	}
	info := jobLimits{LimitFlags: jobKillOnClose}
	if r, _, err := procSetInformationJobObject.Call(job, 9, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)); r == 0 {
		syscall.CloseHandle(syscall.Handle(job))
		return nil, fmt.Errorf("Job Object を設定できません: %w", err)
	}
	if err := cmd.Start(); err != nil {
		syscall.CloseHandle(syscall.Handle(job))
		return nil, fmt.Errorf("%s を起動できません: %w", path, err)
	}
	h, err := syscall.OpenProcess(processSetQuota|syscall.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		procAssignProcessToJobObject.Call(job, uintptr(h))
		syscall.CloseHandle(h)
	}
	p.cmd, p.job = cmd, job
	return p, nil
}

func (p *coreProc) Wait() string {
	err := p.cmd.Wait()
	// 残った子があれば、Job を閉じることで止まる
	syscall.CloseHandle(syscall.Handle(p.job))
	p.job = 0
	close(p.done)
	if r := p.out.reason(); r != "" {
		return r
	}
	if err != nil {
		return err.Error()
	}
	return "本体が終了しました"
}

// Stop は CTRL_BREAK(本体には os.Interrupt として届く)で終了を頼む。
// 見張り役は窓を持たないので、本体のコンソールに一時的に接続して送る。
func (p *coreProc) Stop() {
	job := p.job
	procFreeConsole.Call()
	if r, _, _ := procAttachConsole.Call(uintptr(p.cmd.Process.Pid)); r != 0 {
		procGenerateConsoleCtrlEvent.Call(ctrlBreak, uintptr(p.cmd.Process.Pid))
		procFreeConsole.Call()
	}
	select {
	case <-p.done:
	case <-time.After(p.stopTimeout):
		procTerminateJobObject.Call(job, 1)
		<-p.done
	}
}
