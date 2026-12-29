package main

import (
	"errors"
	"syscall"
	"unsafe"
)

var (
	advapi32           = syscall.NewLazyDLL("advapi32.dll")
	procRegCreateKeyEx = advapi32.NewProc("RegCreateKeyExW")
	procRegSetValueEx  = advapi32.NewProc("RegSetValueExW")
	procRegDeleteValue = advapi32.NewProc("RegDeleteValueW")
)

const (
	runSubkey   = `Software\Microsoft\Windows\CurrentVersion\Run`
	themeSubkey = `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`
)

// hkcu は HKEY_CURRENT_USER の下の1つのキー。
type hkcu string

func (k hkcu) open(access uint32) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(string(k))
	if err != nil {
		return 0, err
	}
	var h syscall.Handle
	err = syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, p, 0, access, &h)
	return h, err
}

func (k hkcu) read(name string) (typ uint32, data []byte, ok bool, err error) {
	h, err := k.open(syscall.KEY_QUERY_VALUE)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	defer syscall.RegCloseKey(h)
	n, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, nil, false, err
	}
	buf := make([]byte, 4096)
	size := uint32(len(buf))
	err = syscall.RegQueryValueEx(h, n, nil, &typ, &buf[0], &size)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	return typ, buf[:size], true, nil
}

func (k hkcu) Get(name string) (string, bool, error) {
	_, b, ok, err := k.read(name)
	if !ok || len(b) < 2 {
		return "", ok, err
	}
	u := unsafe.Slice((*uint16)(unsafe.Pointer(&b[0])), len(b)/2)
	return syscall.UTF16ToString(u), true, nil
}

func (k hkcu) Set(name, value string) error {
	p, err := syscall.UTF16PtrFromString(string(k))
	if err != nil {
		return err
	}
	n, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	v, err := syscall.UTF16FromString(value)
	if err != nil {
		return err
	}
	var h syscall.Handle
	if r, _, _ := procRegCreateKeyEx.Call(uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(p)), 0, 0, 0,
		uintptr(syscall.KEY_SET_VALUE), 0, uintptr(unsafe.Pointer(&h)), 0); r != 0 {
		return syscall.Errno(r)
	}
	defer syscall.RegCloseKey(h)
	if r, _, _ := procRegSetValueEx.Call(uintptr(h), uintptr(unsafe.Pointer(n)), 0, syscall.REG_SZ,
		uintptr(unsafe.Pointer(&v[0])), uintptr(len(v)*2)); r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

func (k hkcu) Delete(name string) error {
	h, err := k.open(syscall.KEY_SET_VALUE)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	defer syscall.RegCloseKey(h)
	n, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	if r, _, _ := procRegDeleteValue.Call(uintptr(h), uintptr(unsafe.Pointer(n))); r != 0 && syscall.Errno(r) != syscall.ERROR_FILE_NOT_FOUND {
		return syscall.Errno(r)
	}
	return nil
}

// lightTaskbar はタスクバーが明るい配色かを返す。
func lightTaskbar() bool {
	_, b, ok, _ := hkcu(themeSubkey).read("SystemUsesLightTheme")
	return ok && len(b) >= 4 && b[0] != 0
}
