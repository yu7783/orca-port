//go:build !windows

package secret

// Open は安全な保存先が無いので常に失敗する。平文では保存しない。
func Open(string) (Store, error) { return nil, ErrUnsupported }
