//go:build !windows

package apikey

import (
	"errors"
	"os"
)

// hideInput は端末の入力を隠す方法がないので、端末からは読まない。
func hideInput(f *os.File) (func(), error) {
	if s, err := f.Stat(); err != nil || s.Mode()&os.ModeCharDevice != 0 {
		return nil, errors.New("このOSでは入力を隠せません。パイプで渡してください")
	}
	return func() {}, nil
}
