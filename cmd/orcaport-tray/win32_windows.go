package main

import (
	"syscall"
	"unsafe"
)

var (
	user32  = syscall.NewLazyDLL("user32.dll")
	shell32 = syscall.NewLazyDLL("shell32.dll")

	procRegisterClassEx        = user32.NewProc("RegisterClassExW")
	procCreateWindowEx         = user32.NewProc("CreateWindowExW")
	procDefWindowProc          = user32.NewProc("DefWindowProcW")
	procGetMessage             = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessage        = user32.NewProc("DispatchMessageW")
	procPostMessage            = user32.NewProc("PostMessageW")
	procPostQuitMessage        = user32.NewProc("PostQuitMessage")
	procFindWindow             = user32.NewProc("FindWindowW")
	procRegisterWindowMessage  = user32.NewProc("RegisterWindowMessageW")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procAppendMenu             = user32.NewProc("AppendMenuW")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procSetMenuDefaultItem     = user32.NewProc("SetMenuDefaultItem")
	procTrackPopupMenuEx       = user32.NewProc("TrackPopupMenuEx")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procMessageBox             = user32.NewProc("MessageBoxW")
	procCreateIconFromResource = user32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon            = user32.NewProc("DestroyIcon")
	procSetDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procGetDpiForSystem        = user32.NewProc("GetDpiForSystem")
	procShellNotifyIcon        = shell32.NewProc("Shell_NotifyIconW")
	procShellExecute           = shell32.NewProc("ShellExecuteW")
	procCreateMutex            = kernel32.NewProc("CreateMutexW")
	procOpenMutex              = kernel32.NewProc("OpenMutexW")
)

const (
	wmNull          = 0x0000
	wmClose         = 0x0010
	wmQueryEnd      = 0x0011
	wmEndSession    = 0x0016
	wmSettingChange = 0x001A
	wmDisplayChange = 0x007E
	wmContextMenu   = 0x007B
	wmLButtonDbl    = 0x0203
	wmTray          = 0x8001 // 通知領域からの知らせ
	wmOpen          = 0x8002 // 2つ目の起動からの「画面を開いて」
	wmRefresh       = 0x8003

	nimAdd, nimModify, nimDelete, nimSetVersion = 0, 1, 2, 4
	nifMessage, nifIcon, nifTip, nifInfo        = 1, 2, 4, 0x10
	nifShowTip                                  = 0x80

	mfString, mfGrayed, mfChecked, mfSeparator = 0, 1, 8, 0x800
	tpmRightButton, tpmReturnCmd               = 2, 0x100

	mbOK, mbYesNo                      = 0, 4
	mbError, mbQuestion, mbInformation = 0x10, 0x20, 0x40
	mbDefButton2, mbForeground         = 0x100, 0x10000
	idYes                              = 6
)

type wndClassEx struct {
	Size, Style                        uint32
	WndProc                            uintptr
	ClsExtra, WndExtra                 int32
	Instance, Icon, Cursor, Background uintptr
	MenuName, ClassName                *uint16
	IconSm                             uintptr
}

type msg struct {
	Hwnd           uintptr
	Message        uint32
	WParam, LParam uintptr
	Time           uint32
	X, Y           int32
	_              uint32
}

type notifyIconData struct {
	Size             uint32
	Hwnd             uintptr
	ID, Flags        uint32
	CallbackMessage  uint32
	Icon             uintptr
	Tip              [128]uint16
	State, StateMask uint32
	Info             [256]uint16
	Version          uint32
	InfoTitle        [64]uint16
	InfoFlags        uint32
	GUID             [16]byte
	BalloonIcon      uintptr
}

func utf16(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil { // NUL を含む場合だけ
		p, _ = syscall.UTF16PtrFromString("?")
	}
	return p
}

// fill は固定長の欄に、収まる分だけ NUL 終端で写す。
func fill(dst []uint16, s string) {
	u, _ := syscall.UTF16FromString(s)
	n := copy(dst, u)
	if n == len(dst) {
		n--
		if n > 0 && u[n-1] >= 0xD800 && u[n-1] < 0xDC00 { // 対の片方だけを残さない
			dst[n-1] = 0
		}
		dst[n] = 0
	}
}

func messageBox(text string, flags uintptr) uintptr {
	r, _, _ := procMessageBox.Call(0, uintptr(unsafe.Pointer(utf16(text))), uintptr(unsafe.Pointer(utf16("Orca Port"))), flags|mbForeground)
	return r
}

func ask(text string) bool { return messageBox(text, mbYesNo|mbQuestion|mbDefButton2) == idYes }

func shellOpen(target string) {
	procShellExecute.Call(0, uintptr(unsafe.Pointer(utf16("open"))), uintptr(unsafe.Pointer(utf16(target))), 0, 0, 1)
}
