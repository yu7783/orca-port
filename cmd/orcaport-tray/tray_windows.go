package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"orcaport/internal/engineget"
	"orcaport/internal/update"
)

type app struct {
	appDir, dataDir string
	welcome         welcome
	sup             *supervisor
	auto            autostart

	hwnd, icon     uintptr
	taskbarCreated uint32

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	settings settings
	status   coreStatus
	apiErr   error
	release  *update.Release
	busy     string // 取得などの作業中の表示
	balloon  string // 次に出す知らせ
	quitting bool
}

func (a *app) api() coreAPI { return coreAPI{coreBase(a.dataDir)} }

func (a *app) openUI() { shellOpen(a.api().base + "/ui/") }

func (a *app) settingsPath() string { return filepath.Join(a.dataDir, "tray.json") }

func (a *app) post(message uintptr) { procPostMessage.Call(a.hwnd, message, 0, 0) }

// notify は吹き出しで知らせる。
func (a *app) notify(text string) {
	a.mu.Lock()
	a.balloon = text
	a.mu.Unlock()
	a.post(wmRefresh)
}

func (a *app) setBusy(s string) {
	a.mu.Lock()
	a.busy = s
	a.mu.Unlock()
	a.post(wmRefresh)
}

// begin は取得などの作業を1つずつにする。
func (a *app) begin(label string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.busy != "" || a.quitting {
		return false
	}
	a.busy = label
	return true
}

func (a *app) lines() []string {
	state, reason := a.sup.State()
	a.mu.Lock()
	defer a.mu.Unlock()
	lines := summary(state, reason, a.status, a.apiErr)
	if a.busy != "" {
		lines = append(lines, a.busy)
	}
	return lines
}

func (a *app) notifyData() notifyIconData {
	d := notifyIconData{Hwnd: a.hwnd, ID: 1}
	d.Size = uint32(unsafe.Sizeof(d))
	return d
}

func (a *app) shell(op uintptr, d *notifyIconData) bool {
	r, _, _ := procShellNotifyIcon.Call(op, uintptr(unsafe.Pointer(d)))
	return r != 0
}

func (a *app) loadIcon() {
	dpi, _, _ := procGetDpiForSystem.Call()
	size := int(16 * max(dpi, 96) / 96)
	b, err := iconPNG(lightTaskbar(), size)
	if err != nil {
		return
	}
	h, _, _ := procCreateIconFromResource.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 1, 0x00030000, uintptr(size), uintptr(size), 0)
	if h != 0 {
		if a.icon != 0 {
			procDestroyIcon.Call(a.icon)
		}
		a.icon = h
	}
}

// show は通知領域のアイコンを足すか、書き直す。
func (a *app) show(op uintptr) {
	d := a.notifyData()
	d.Flags = nifMessage | nifIcon | nifTip | nifShowTip
	d.CallbackMessage, d.Icon = wmTray, a.icon
	fill(d.Tip[:], "Orca Port\n"+strings.Join(a.lines(), "\n"))
	a.mu.Lock()
	if a.balloon != "" {
		d.Flags |= nifInfo
		fill(d.Info[:], a.balloon)
		fill(d.InfoTitle[:], "Orca Port")
		a.balloon = ""
	}
	a.mu.Unlock()
	a.shell(op, &d)
	if op == nimAdd {
		d.Version = 4
		a.shell(nimSetVersion, &d)
	}
}

const (
	cmdOpen = iota + 1
	cmdPause
	cmdRestart
	cmdLogs
	cmdEngine
	cmdAutostart
	cmdCheckNow
	cmdAutoCheck
	cmdInstall
	cmdQuit
)

func (a *app) menu(x, y int32) {
	lines := a.lines()
	state, _ := a.sup.State()
	a.mu.Lock()
	paused, ready, rel := a.status.Paused, a.apiErr == nil && state == running, a.release
	auto, busy := a.settings.CheckUpdates, a.busy != ""
	a.mu.Unlock()

	menu, _, _ := procCreatePopupMenu.Call()
	defer procDestroyMenu.Call(menu)
	add := func(id int, text string, flags uintptr) {
		if r := []rune(text); len(r) > 60 {
			text = string(r[:60]) + "…"
		}
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\n", " "), "&", "&&")
		procAppendMenu.Call(menu, flags, uintptr(id), uintptr(unsafe.Pointer(utf16(text))))
	}
	sep := func() { procAppendMenu.Call(menu, mfSeparator, 0, 0) }
	gray := func(b bool) uintptr {
		if b {
			return mfGrayed
		}
		return mfString
	}
	check := func(b bool) uintptr {
		if b {
			return mfChecked
		}
		return mfString
	}
	add(cmdOpen, "画面を開く", gray(!ready))
	sep()
	for _, l := range lines {
		add(0, l, mfGrayed)
	}
	pause := "一時停止"
	if paused {
		pause = "再開"
	}
	add(cmdPause, pause, gray(!ready))
	if state == failed {
		add(cmdRestart, "本体を起動し直す", mfString)
	}
	sep()
	add(cmdLogs, "ログの場所を開く", mfString)
	add(cmdEngine, "llama-server を導入・更新…", gray(busy))
	add(cmdAutostart, "PC起動時に開始", check(a.auto.enabled()))
	sep()
	if rel != nil {
		add(cmdInstall, "新しい版 "+rel.Version+" を入れる…", gray(busy))
	}
	add(cmdCheckNow, "更新を今すぐ確認", gray(busy))
	add(cmdAutoCheck, "更新を1日1回確認する", check(auto))
	sep()
	add(cmdQuit, "終了", mfString)
	procSetMenuDefaultItem.Call(menu, cmdOpen, 0)

	procSetForegroundWindow.Call(a.hwnd) // しないと、外を押してもメニューが閉じない
	id, _, _ := procTrackPopupMenuEx.Call(menu, tpmReturnCmd|tpmRightButton, uintptr(x), uintptr(y), a.hwnd, 0)
	procPostMessage.Call(a.hwnd, wmNull, 0, 0)
	a.command(int(id), paused, rel)
}

func (a *app) command(id int, paused bool, rel *update.Release) {
	switch id {
	case cmdOpen:
		a.openUI()
	case cmdPause:
		go func() {
			if err := a.api().pause(!paused); err != nil {
				a.notify("操作できませんでした: " + err.Error())
			}
			a.poll()
		}()
	case cmdRestart:
		go func() { a.sup.Stop(); a.resume() }()
	case cmdLogs:
		dir := filepath.Join(a.dataDir, "logs")
		os.MkdirAll(dir, 0o700)
		shellOpen(dir)
	case cmdEngine:
		if a.begin("llama-server の導入を準備中") {
			go a.installEngine()
		}
	case cmdAutostart:
		if err := a.auto.set(!a.auto.enabled()); err != nil {
			a.notify("設定できませんでした: " + err.Error())
		}
	case cmdCheckNow:
		go a.checkUpdate(true)
	case cmdAutoCheck:
		a.mu.Lock()
		a.settings.CheckUpdates = !a.settings.CheckUpdates
		s := a.settings
		a.mu.Unlock()
		if err := s.save(a.settingsPath()); err != nil {
			a.notify("設定を保存できませんでした: " + err.Error())
		}
	case cmdInstall:
		if rel != nil && a.begin("更新を準備中") {
			go a.installUpdate(*rel)
		}
	case cmdQuit:
		a.quit()
	}
}

// resume は本体を起動し直す。終了を始めた後は起動しない。
func (a *app) resume() {
	if a.ctx.Err() == nil {
		a.sup.Start()
	}
}

// quit は本体を正常に終わらせてから、知らせの受け取りを終える。
func (a *app) quit() {
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return
	}
	a.quitting = true
	a.mu.Unlock()
	a.cancel()
	d := a.notifyData()
	a.shell(nimDelete, &d)
	go func() {
		a.sup.Stop()
		a.post(wmClose) // 2回目の wmClose で抜ける
	}()
}

func (a *app) wndProc(hwnd, message, wparam, lparam uintptr) uintptr {
	switch uint32(message) {
	case wmTray:
		switch uint32(lparam & 0xffff) {
		case wmContextMenu:
			a.menu(int32(int16(wparam&0xffff)), int32(int16(wparam>>16&0xffff)))
		case wmLButtonDbl:
			a.openUI()
		}
		return 0
	case wmOpen:
		a.openUI()
		return 0
	case wmRefresh:
		a.mu.Lock()
		quitting := a.quitting
		a.mu.Unlock()
		if !quitting {
			a.show(nimModify)
		}
		return 0
	case wmClose:
		a.mu.Lock()
		quitting := a.quitting
		a.mu.Unlock()
		if !quitting {
			a.quit()
		} else if s, _ := a.sup.State(); s != running {
			procPostQuitMessage.Call(0)
		}
		return 0
	case wmQueryEnd:
		return 1
	case wmEndSession:
		if wparam != 0 {
			a.sup.Stop()
		}
		return 0
	case wmSettingChange, wmDisplayChange:
		a.loadIcon()
		a.show(nimModify)
	case a.taskbarCreated: // explorer が起動し直した
		a.loadIcon()
		a.show(nimAdd)
		return 0
	}
	r, _, _ := procDefWindowProc.Call(hwnd, message, wparam, lparam)
	return r
}

const windowClass = "OrcaPortTray"

func (a *app) createWindow() error {
	class := utf16(windowClass)
	wc := wndClassEx{WndProc: syscall.NewCallback(a.wndProc), ClassName: class}
	wc.Size = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return err
	}
	r, _, _ := procRegisterWindowMessage.Call(uintptr(unsafe.Pointer(utf16("TaskbarCreated"))))
	a.taskbarCreated = uint32(r)
	// 全体への知らせ(TaskbarCreated など)を受けるため、隠した通常の窓にする
	hwnd, _, err := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(class)),
		0, 0, 0, 0, 0, 0, 0, 0, 0)
	if hwnd == 0 {
		return err
	}
	a.hwnd = hwnd
	return nil
}

func (a *app) run() error {
	if err := a.createWindow(); err != nil {
		return err
	}
	a.loadIcon()
	a.show(nimAdd)
	a.sup.Start()
	go a.watch()
	var m msg
	for {
		r, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return nil
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (a *app) poll() {
	s, err := a.api().status()
	if err == nil && a.welcome.due() {
		a.openUI() // 初回は画面で準備してもらう
	}
	a.mu.Lock()
	a.status, a.apiErr = s, err
	a.mu.Unlock()
	a.post(wmRefresh)
}

// watch は状態の取り直しと、更新の確認を続ける。
func (a *app) watch() {
	// 初回は本体が応答したらすぐに画面を開くので、間隔を短くする
	interval := 5 * time.Second
	if a.welcome.pending {
		interval = time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var checked time.Time
	for {
		a.poll()
		a.mu.Lock()
		auto := a.settings.CheckUpdates
		a.mu.Unlock()
		// 通信するのは1日1回まで(update 側で抑える)
		if auto && time.Since(checked) > time.Hour {
			checked = time.Now()
			go a.checkUpdate(false)
		}
		select {
		case <-a.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *app) updater() *update.Updater {
	a.mu.Lock()
	repo := a.settings.UpdateRepo
	a.mu.Unlock()
	return update.New(repo, version, filepath.Join(a.dataDir, "update.json"))
}

func (a *app) checkUpdate(manual bool) {
	r, err := a.updater().Check(a.ctx, manual)
	if err != nil {
		if manual {
			messageBox(err.Error(), mbOK|mbError)
		}
		return
	}
	a.mu.Lock()
	first := r != nil && (a.release == nil || a.release.Version != r.Version)
	a.release = r
	a.mu.Unlock()
	switch {
	case first:
		a.notify("新しい版 " + r.Version + " があります。アイコンのメニューから入れられます。")
	case r == nil && manual:
		messageBox("お使いの版("+version+")より新しい版はありません。", mbOK|mbInformation)
	}
}

func (a *app) installUpdate(r update.Release) {
	defer a.setBusy("")
	u := a.updater()
	if !u.CanInstall() {
		if ask(update.ErrNoKey.Error() + "\n\n配布ページを開きますか?\n" + r.Page) {
			shellOpen(r.Page)
		}
		return
	}
	if !ask("版 " + r.Version + " を取得して入れますか?\n出所: " + r.Page + "\n入れる間、処理中の仕事は中断します。") {
		return
	}
	a.setBusy("更新を取得中")
	dir := filepath.Join(a.dataDir, "update")
	defer os.RemoveAll(dir)
	newDir, err := u.Fetch(a.ctx, r, dir)
	if err != nil {
		messageBox(err.Error(), mbOK|mbError)
		return
	}
	a.setBusy("更新を適用中")
	a.sup.Stop()
	err = update.Apply(a.appDir, newDir, func() error { return verifyInstalled(a.appDir, r.Version) })
	if err == nil {
		next := exec.Command(filepath.Join(a.appDir, "orcaport-tray.exe"), "-restart", "-data", a.dataDir)
		if err = next.Start(); err == nil {
			a.quit()
			return
		}
		err = fmt.Errorf("入れましたが、起動し直せません: %w", err)
	}
	a.resume()
	messageBox(err.Error(), mbOK|mbError)
}

func verifyInstalled(dir, want string) error {
	run := func(name string, arg string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, filepath.Join(dir, name), arg)
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
		out, err := c.Output()
		return strings.TrimSpace(string(out)), err
	}
	got, err := run("orcaport.exe", "version")
	if err != nil || got != want {
		return fmt.Errorf("新しい本体が動きません(版 %q): %v", got, err)
	}
	if _, err := run("orcaport-tray.exe", "-version"); err != nil {
		return fmt.Errorf("新しい見張り役が動きません: %w", err)
	}
	return nil
}

func (a *app) installEngine() {
	defer a.setBusy("")
	in := &engineget.Installer{
		Root: filepath.Join(a.dataDir, "engine"),
		Switch: func() func() {
			a.sup.Stop() // llama-server が動いていると入れ替えられない
			return a.resume
		},
	}
	last := -1
	in.Progress = func(done, total int64) {
		if p := int(done * 100 / max(total, 1)); p != last {
			last = p
			a.setBusy(fmt.Sprintf("llama-server を取得中 %d%%", p))
		}
	}
	kind := engineget.Detect(a.ctx)
	for {
		plan, err := engineget.NewPlan(kind)
		if err == nil {
			err = in.Install(a.ctx, plan, func(p engineget.Plan) bool { return ask(p.Describe() + "\n\n取得しますか?") })
		}
		switch {
		case err == nil:
			messageBox("llama-server を導入しました。\n\nモデルは画面の「モデルの準備」で登録できます。", mbOK|mbInformation)
			a.openUI()
		case errors.Is(err, engineget.ErrDeclined) || a.ctx.Err() != nil:
		case kind != engineget.CPU && kind != engineget.Vulkan:
			if ask(err.Error() + "\n\n代わりに Vulkan 版を試しますか?") {
				kind = engineget.Vulkan
				continue
			}
		default:
			messageBox(err.Error(), mbOK|mbError)
		}
		return
	}
}
