package hostmon

import (
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")

	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procSetExecutionState    = kernel32.NewProc("SetThreadExecutionState")
	procQueryImageName       = kernel32.NewProc("QueryFullProcessImageNameW")

	procForegroundWindow  = user32.NewProc("GetForegroundWindow")
	procShellWindow       = user32.NewProc("GetShellWindow")
	procDesktopWindow     = user32.NewProc("GetDesktopWindow")
	procWindowRect        = user32.NewProc("GetWindowRect")
	procMonitorFromWindow = user32.NewProc("MonitorFromWindow")
	procMonitorInfo       = user32.NewProc("GetMonitorInfoW")
	procClassName         = user32.NewProc("GetClassNameW")
	procWindowPID         = user32.NewProc("GetWindowThreadProcessId")
)

func hideWindow(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

func readCPU() (cpuTimes, bool) {
	var idle, kernel, user syscall.Filetime
	r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)),
		uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if r == 0 {
		return cpuTimes{}, false
	}
	v := func(f syscall.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	total := v(kernel) + v(user) // kernel は idle を含む
	return cpuTimes{total - v(idle), total}, true
}

func readMemory() (int, int, bool) {
	var m struct {
		length, load                                  uint32
		total, avail, pageT, pageA, virtT, virtA, ext uint64
	}
	m.length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, 0, false
	}
	return int((m.total - m.avail) >> 20), int(m.total >> 20), true
}

// ListProcesses は起動中のプロセスを返す。
func ListProcesses() ([]Process, error) {
	h, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.CloseHandle(h)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []Process
	for err = syscall.Process32First(h, &e); err == nil; err = syscall.Process32Next(h, &e) {
		out = append(out, Process{e.ProcessID, syscall.UTF16ToString(e.ExeFile[:])})
	}
	if err != syscall.ERROR_NO_MORE_FILES {
		return nil, err
	}
	return out, nil
}

func setExecutionState(keep bool) {
	const continuous, systemRequired = 0x80000000, 0x1
	flags := uintptr(continuous)
	if keep {
		flags |= systemRequired
	}
	procSetExecutionState.Call(flags)
}

type rect struct{ left, top, right, bottom int32 }

// FullscreenApp は最前面のウィンドウが画面全体を覆っていれば、その実行ファイル名を返す。
// 動画やプレゼンテーションもあり得るので、結果は提案にだけ使う。
func FullscreenApp() (string, bool) {
	w, _, _ := procForegroundWindow.Call()
	shell, _, _ := procShellWindow.Call()
	desktop, _, _ := procDesktopWindow.Call()
	if w == 0 || w == shell || w == desktop {
		return "", false
	}
	var class [64]uint16
	procClassName.Call(w, uintptr(unsafe.Pointer(&class[0])), uintptr(len(class)))
	switch syscall.UTF16ToString(class[:]) {
	case "Progman", "WorkerW":
		return "", false
	}
	var wr rect
	if r, _, _ := procWindowRect.Call(w, uintptr(unsafe.Pointer(&wr))); r == 0 {
		return "", false
	}
	mon, _, _ := procMonitorFromWindow.Call(w, 2) // 最も近いモニター
	mi := struct {
		size          uint32
		monitor, work rect
		flags         uint32
	}{}
	mi.size = uint32(unsafe.Sizeof(mi))
	if r, _, _ := procMonitorInfo.Call(mon, uintptr(unsafe.Pointer(&mi))); r == 0 {
		return "", false
	}
	m := mi.monitor
	if wr.left > m.left || wr.top > m.top || wr.right < m.right || wr.bottom < m.bottom {
		return "", false
	}
	var pid uint32
	procWindowPID.Call(w, uintptr(unsafe.Pointer(&pid)))
	const queryLimited = 0x1000
	h, err := syscall.OpenProcess(queryLimited, false, pid)
	if err != nil {
		return "", false
	}
	defer syscall.CloseHandle(h)
	var buf [1024]uint16
	n := uint32(len(buf))
	if r, _, _ := procQueryImageName.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r == 0 {
		return "", false
	}
	name := filepath.Base(syscall.UTF16ToString(buf[:n]))
	if notGame(name) {
		return "", false
	}
	return name, true
}
