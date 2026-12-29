package apikey

import (
	"errors"
	"os"
	"syscall"
)

var setConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")

const enableEchoInput = 0x0004

// hideInput は f がコンソールなら入力の表示を止める。
func hideInput(f *os.File) (func(), error) {
	h := syscall.Handle(f.Fd())
	var mode uint32
	if syscall.GetConsoleMode(h, &mode) != nil {
		// パイプやファイルは表示を制御する必要がない。
		// コンソールでない端末の装置は、隠せないので断る。
		if s, err := f.Stat(); err == nil && s.Mode()&os.ModeCharDevice != 0 && s.Name() != "NUL" {
			return nil, errors.New("この端末では入力を隠せません。PowerShell かコマンドプロンプトで実行してください")
		}
		return func() {}, nil
	}
	if r, _, _ := setConsoleMode.Call(uintptr(h), uintptr(mode&^enableEchoInput)); r == 0 {
		return nil, errors.New("入力を隠せないため、読み込みません")
	}
	return func() { setConsoleMode.Call(uintptr(h), uintptr(mode)) }, nil
}
