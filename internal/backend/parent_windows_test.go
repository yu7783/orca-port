package backend

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestChildDiesWithParent(t *testing.T) {
	cfg := testConfig(t)
	m := cfg.Models[0]
	models, err := json.Marshal([]map[string]any{{"name": m.Name, "path": m.Path, "ctxSize": 10, "slots": 1}})
	if err != nil {
		t.Fatal(err)
	}
	parent := exec.Command(cfg.ServerPath)
	parent.Env = append(os.Environ(), "ORCA_TEST_PARENT="+string(models), "ORCA_TEST_LOGS="+cfg.LogDir)
	parent.Stderr = os.Stderr
	out, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	defer parent.Wait()
	defer parent.Process.Kill()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(line)
	pid, _ := strconv.Atoi(f[0])
	port, _ := strconv.Atoi(f[1])
	const synchronize = 0x00100000
	child, err := syscall.OpenProcess(synchronize, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(child)
	if !alive(port) {
		t.Fatal("子が動いていない")
	}

	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if ev, err := syscall.WaitForSingleObject(child, 10000); err != nil || ev != syscall.WAIT_OBJECT_0 {
		t.Fatal("子が残った", ev, err)
	}
}
