// Command orcaport-tray は Orca Port 本体を起動して見張り、通知領域から操作できるようにする。
package main

import (
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"orcaport/internal/update"
)

// version はビルド時に -ldflags "-X main.version=…" で差し替えられる。
var version = "0.1.0"

const mutexName = `Local\OrcaPortTray`

func init() { runtime.LockOSThread() } // 窓とメッセージは1つのスレッドで扱う

func main() { os.Exit(realMain(os.Args[1:])) }

func realMain(args []string) int {
	fs := flag.NewFlagSet("orcaport-tray", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	showVersion := fs.Bool("version", false, "版を表示")
	quit := fs.Bool("quit", false, "動いている見張り役を終わらせる")
	auto := fs.Bool("autostart", false, "PC起動時の起動")
	restart := fs.Bool("restart", false, "前の見張り役の終了を待って起動")
	data := fs.String("data", "", "設定と記録の場所")
	core := fs.String("core", "", "本体の実行ファイル")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		os.Stdout.WriteString(version + "\n")
		return 0
	}
	if *quit {
		return quitRunning(45 * time.Second)
	}

	release, ok := singleInstance()
	for deadline := time.Now().Add(45 * time.Second); !ok && *restart && time.Now().Before(deadline); {
		time.Sleep(200 * time.Millisecond)
		release, ok = singleInstance()
	}
	if !ok {
		if h := findTray(); h != 0 && !*auto {
			procPostMessage.Call(h, wmOpen, 0, 0)
		}
		return 0
	}
	defer release()

	exe, err := os.Executable()
	if err != nil {
		messageBox(err.Error(), mbOK|mbError)
		return 1
	}
	a := &app{appDir: filepath.Dir(exe), dataDir: *data,
		auto: autostart{key: hkcu(runSubkey), exe: exe}}
	coreArgs := []string{"serve"}
	if a.dataDir == "" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			messageBox("LOCALAPPDATA が分かりません", mbOK|mbError)
			return 1
		}
		a.dataDir = filepath.Join(base, "OrcaPort")
	} else {
		coreArgs = append(coreArgs, "-config", filepath.Join(a.dataDir, "config.json"))
	}
	if *core == "" {
		*core = filepath.Join(a.appDir, "orcaport.exe")
	}
	a.settings = loadSettings(a.settingsPath())
	a.welcome = newWelcome(a.dataDir)
	a.ctx, a.cancel = context.WithCancel(context.Background())
	update.Cleanup(a.appDir)
	log := &logFile{path: filepath.Join(a.dataDir, "logs", "orcaport.log"), max: 5 << 20}
	a.sup = newSupervisor(func() (child, error) {
		p, err := startCore(*core, coreArgs, os.Environ(), log)
		if err != nil {
			return nil, err
		}
		return p, nil
	}, func(s runState, reason string) {
		if s == failed {
			a.notify("本体を起動できません。\n" + reason)
		} else {
			a.post(wmRefresh)
		}
	})
	// 高DPI: 画面ごとの倍率に合わせる(-4 = per monitor v2)
	if procSetDpiAwarenessContext.Find() == nil {
		procSetDpiAwarenessContext.Call(^uintptr(3))
	}
	if err := a.run(); err != nil {
		messageBox("通知領域を使えません: "+err.Error(), mbOK|mbError)
		a.sup.Stop()
		return 1
	}
	return 0
}

// singleInstance は他に動いていなければ true。
func singleInstance() (release func(), ok bool) {
	h, _, err := procCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(utf16(mutexName))))
	if h == 0 {
		return func() {}, false
	}
	if err == syscall.ERROR_ALREADY_EXISTS {
		syscall.CloseHandle(syscall.Handle(h))
		return func() {}, false
	}
	return func() { syscall.CloseHandle(syscall.Handle(h)) }, true
}

func trayRunning() bool {
	const synchronize = 0x00100000
	h, _, _ := procOpenMutex.Call(synchronize, 0, uintptr(unsafe.Pointer(utf16(mutexName))))
	if h == 0 {
		return false
	}
	syscall.CloseHandle(syscall.Handle(h))
	return true
}

func findTray() uintptr {
	h, _, _ := procFindWindow.Call(uintptr(unsafe.Pointer(utf16(windowClass))), 0)
	return h
}

// quitRunning は動いている見張り役に終了を頼み、終わるまで待つ。
// インストーラーが更新と削除の前に使う。
func quitRunning(timeout time.Duration) int {
	asked := false
	for deadline := time.Now().Add(timeout); trayRunning(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			return 1
		}
		if h := findTray(); h != 0 && !asked {
			procPostMessage.Call(h, wmClose, 0, 0)
			asked = true
		}
	}
	return 0
}
