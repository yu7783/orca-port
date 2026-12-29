//go:build !windows

package backend

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

type cmdProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func startProcess(path string, args, env []string, out *os.File) (process, error) {
	cmd := exec.Command(path, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, out, out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &cmdProc{cmd: cmd, done: make(chan struct{})}, nil
}

func (p *cmdProc) Pid() int { return p.cmd.Process.Pid }

func (p *cmdProc) Kill() {
	p.cmd.Process.Signal(syscall.SIGTERM)
	go func() {
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			p.cmd.Process.Kill()
		}
	}()
}

func (p *cmdProc) Wait() string {
	err := p.cmd.Wait()
	close(p.done)
	if err != nil {
		return err.Error()
	}
	return "終了コード 0"
}

func (p *cmdProc) Release() {}

func portOwners(int) ([]int, bool) { return nil, false }
