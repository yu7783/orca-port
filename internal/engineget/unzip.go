package engineget

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits は展開の上限。ゼロの項目は既定値を使う。
type Limits struct {
	Files     int
	FileBytes int64
	Total     int64
}

func (l Limits) filled() Limits {
	if l.Files == 0 {
		l.Files = 2000
	}
	if l.FileBytes == 0 {
		l.FileBytes = 2 << 30
	}
	if l.Total == 0 {
		l.Total = 4 << 30
	}
	return l
}

// Unzip は archive を dest に展開する。展開先の外へ出る名前、リンク、
// Windows で別の意味になる名前、上限を超える大きさは拒否する。
// dest にすでにあるファイルは書き換えない(複数の書庫を重ねる時は先のものが残る)。
func Unzip(archive, dest string, lim Limits) error {
	lim = lim.filled()
	r, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("書庫を開けません: %w", err)
	}
	defer r.Close()
	if len(r.File) > lim.Files {
		return fmt.Errorf("書庫のファイル数が多すぎます(%d)", len(r.File))
	}
	// 1つでもおかしい名前があれば、何も書かないうちにやめる
	seen := map[string]bool{}
	for _, f := range r.File {
		name, err := safeName(f.Name)
		if err != nil {
			return err
		}
		if t := f.Mode().Type(); t != 0 && t != fs.ModeDir {
			return fmt.Errorf("書庫にリンクや特殊なファイルがあります: %q", f.Name)
		}
		key := strings.ToLower(name)
		if seen[key] {
			return fmt.Errorf("書庫に同じ名前が2つあります: %q", f.Name)
		}
		seen[key] = true
	}
	var total int64
	for _, f := range r.File {
		name, _ := safeName(f.Name)
		to := filepath.Join(dest, filepath.FromSlash(name))
		if f.Mode().IsDir() {
			if err := os.MkdirAll(to, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		n, err := extract(f, to, min(lim.FileBytes, lim.Total-total))
		if err != nil {
			return err
		}
		total += n
	}
	return nil
}

// extract は見出しの大きさを信じず、実際に書いた量で上限を調べる。
func extract(f *zip.File, to string, limit int64) (int64, error) {
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if errors.Is(err, os.ErrExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	in, err := f.Open()
	if err != nil {
		out.Close()
		return 0, err
	}
	defer in.Close()
	n, err := io.Copy(out, io.LimitReader(in, limit+1))
	if err = errors.Join(err, out.Close()); err != nil {
		return n, fmt.Errorf("%q を展開できません: %w", f.Name, err)
	}
	if n > limit {
		return n, fmt.Errorf("展開後の大きさが上限を超えます: %q", f.Name)
	}
	return n, nil
}

var reserved = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true, "conin$": true, "conout$": true}

func safeName(raw string) (string, error) {
	bad := func() (string, error) { return "", fmt.Errorf("書庫の中の名前が不正です: %q", raw) }
	name := strings.TrimSuffix(raw, "/")
	if name == "" || strings.ContainsAny(name, "\\:<>\"|?*") || path.IsAbs(name) || path.Clean(name) != name {
		return bad()
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." || strings.TrimRight(part, ". ") != part {
			return bad()
		}
		stem, _, _ := strings.Cut(strings.ToLower(part), ".")
		stem = strings.TrimRight(stem, " ")
		if reserved[stem] || len(stem) >= 4 && (stem[:3] == "com" || stem[:3] == "lpt") && strings.ContainsAny(stem[3:], "0123456789¹²³") && len([]rune(stem)) == 4 {
			return bad()
		}
		if strings.IndexFunc(part, func(r rune) bool { return r < 0x20 }) >= 0 {
			return bad()
		}
	}
	return name, nil
}
