package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// このテスト用の実行ファイルが、偽の本体と、窓もコンソールも持たない見張り役を兼ねる。
func TestMain(m *testing.M) {
	switch os.Getenv("ORCA_TEST_ROLE") {
	case "core":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		os.WriteFile(os.Getenv("ORCA_TEST_DIR")+"/started", []byte("x"), 0o600)
		select {
		case <-ctx.Done():
			os.WriteFile(os.Getenv("ORCA_TEST_DIR")+"/graceful", []byte("x"), 0o600)
		case <-time.After(30 * time.Second):
		}
		os.Exit(0)
	case "crash":
		fmt.Fprintln(os.Stderr, "エラー: 偽の失敗")
		os.Exit(1)
	case "host":
		os.Exit(host(os.Getenv("ORCA_TEST_DIR")))
	}
	os.Exit(m.Run())
}

func host(dir string) int {
	exe, _ := os.Executable()
	var pids []int
	role := "core"
	s := quick(func() (child, error) {
		p, err := startCore(exe, nil, append(os.Environ(), "ORCA_TEST_ROLE="+role), io.Discard)
		if err != nil {
			return nil, err
		}
		p.stopTimeout = 10 * time.Second
		pids = append(pids, p.cmd.Process.Pid)
		return p, nil
	}, nil)
	fail := func(what string) int {
		os.WriteFile(filepath.Join(dir, "error"), []byte(what), 0o600)
		return 1
	}
	wait := func(cond func() bool) bool {
		for deadline := time.Now().Add(15 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				return false
			}
		}
		return true
	}
	started := func() bool { _, err := os.Stat(filepath.Join(dir, "started")); return err == nil }
	s.Start()
	if !wait(started) {
		return fail("起動しない")
	}
	// 外から落とされたら起動し直す
	os.Remove(filepath.Join(dir, "started"))
	p, err := os.FindProcess(pids[0])
	if err != nil || p.Kill() != nil {
		return fail("止められない")
	}
	if !wait(started) {
		return fail("起動し直さない")
	}
	begin := time.Now()
	s.Stop()
	if _, err := os.Stat(filepath.Join(dir, "graceful")); err != nil {
		return fail("正常に終わらせていない")
	}
	if time.Since(begin) > 8*time.Second || len(pids) != 2 {
		return fail(fmt.Sprint("終了が遅いか回数が違う ", time.Since(begin), pids))
	}
	role = "crash"
	s.Start()
	if !wait(func() bool { st, _ := s.State(); return st == failed }) {
		return fail("失敗で止まらない")
	}
	if _, reason := s.State(); !strings.Contains(reason, "偽の失敗") {
		return fail("理由: " + reason)
	}
	return 0
}

func TestRealProcesses(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.Env = append(os.Environ(), "ORCA_TEST_ROLE=host", "ORCA_TEST_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008} // DETACHED_PROCESS
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		b, _ := os.ReadFile(filepath.Join(dir, "error"))
		t.Fatal(err, string(b))
	}
}

func TestNotifyIconDataSize(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 && unsafe.Sizeof(notifyIconData{}) != 976 {
		t.Fatal(unsafe.Sizeof(notifyIconData{}))
	}
}
