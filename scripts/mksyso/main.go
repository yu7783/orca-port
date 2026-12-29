// Command mksyso は実行ファイルに付けるアイコン・版情報・マニフェストの
// .syso(COFF)を、標準ライブラリだけで作る。
//
//	go run ./scripts/mksyso -version 1.2.3 -file orcaport.exe -icon app.png -out x.syso [-ico x.ico]
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf16"
)

const (
	rtIcon      = 3
	rtGroupIcon = 14
	rtVersion   = 16
	rtManifest  = 24
	langEnUS    = 0x0409
)

var sizes = []int{16, 20, 24, 32, 40, 48, 64, 256}

const manifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges>
    <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
  </requestedPrivileges></security></trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1"><application>
    <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
  </application></compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3"><windowsSettings>
    <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness>
  </windowsSettings></application>
</assembly>
`

type resource struct {
	typ, id int
	data    []byte
}

func main() {
	version := flag.String("version", "", "版(x.y.z)")
	file := flag.String("file", "", "実行ファイル名")
	icon := flag.String("icon", "", "正方形の PNG")
	out := flag.String("out", "", "出力する .syso")
	ico := flag.String("ico", "", ".ico も書く場合の出力先")
	flag.Parse()
	if err := run(*version, *file, *icon, *out, *ico); err != nil {
		fmt.Fprintln(os.Stderr, "mksyso:", err)
		os.Exit(1)
	}
}

func run(version, file, icon, out, ico string) error {
	if file == "" || icon == "" || out == "" {
		return errors.New("-version, -file, -icon, -out を指定してください")
	}
	f, err := os.Open(icon)
	if err != nil {
		return err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return err
	}
	images, err := scale(src)
	if err != nil {
		return err
	}
	res, err := resources(version, file, images)
	if err != nil {
		return err
	}
	if ico != "" {
		if err := os.WriteFile(ico, icoFile(images), 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(out, coff(res), 0o644)
}

func scale(src image.Image) ([][]byte, error) {
	sb := src.Bounds()
	var out [][]byte
	for _, size := range sizes {
		dst := image.NewRGBA(image.Rect(0, 0, size, size))
		for y := range size {
			for x := range size {
				x0, y0 := sb.Min.X+x*sb.Dx()/size, sb.Min.Y+y*sb.Dy()/size
				x1, y1 := max(x0+1, sb.Min.X+(x+1)*sb.Dx()/size), max(y0+1, sb.Min.Y+(y+1)*sb.Dy()/size)
				var r, g, b, a, n uint32
				for sy := y0; sy < y1; sy++ {
					for sx := x0; sx < x1; sx++ {
						cr, cg, cb, ca := src.At(sx, sy).RGBA()
						r, g, b, a, n = r+cr>>8, g+cg>>8, b+cb>>8, a+ca>>8, n+1
					}
				}
				dst.SetRGBA(x, y, color.RGBA{uint8(r / n), uint8(g / n), uint8(b / n), uint8(a / n)})
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, dst); err != nil {
			return nil, err
		}
		out = append(out, buf.Bytes())
	}
	return out, nil
}

var le = binary.LittleEndian

func put(b *bytes.Buffer, v ...any) {
	for _, x := range v {
		binary.Write(b, le, x)
	}
}

// iconDir は .ico と RT_GROUP_ICON の共通部分。last は各項目の末尾(位置か番号)を書く。
func iconDir(images [][]byte, last func(*bytes.Buffer, int)) []byte {
	var b bytes.Buffer
	put(&b, uint16(0), uint16(1), uint16(len(images)))
	for i, img := range images {
		s := uint8(sizes[i]) // 256 は 0
		put(&b, s, s, uint8(0), uint8(0), uint16(1), uint16(32), uint32(len(img)))
		last(&b, i)
	}
	return b.Bytes()
}

func icoFile(images [][]byte) []byte {
	offset := 6 + 16*len(images)
	out := iconDir(images, func(b *bytes.Buffer, i int) {
		put(b, uint32(offset))
		offset += len(images[i])
	})
	for _, img := range images {
		out = append(out, img...)
	}
	return out
}

func resources(version, file string, images [][]byte) ([]resource, error) {
	info, err := versionInfo(version, file)
	if err != nil {
		return nil, err
	}
	var res []resource
	for i, img := range images {
		res = append(res, resource{rtIcon, i + 1, img})
	}
	group := iconDir(images, func(b *bytes.Buffer, i int) { put(b, uint16(i+1)) })
	return append(res,
		resource{rtGroupIcon, 1, group},
		resource{rtVersion, 1, info},
		resource{rtManifest, 1, []byte(manifest)}), nil
}

func wide(s string) []byte {
	var b bytes.Buffer
	put(&b, utf16.Encode([]rune(s)), uint16(0))
	return b.Bytes()
}

func pad(b []byte, n int) []byte {
	for len(b)%n != 0 {
		b = append(b, 0)
	}
	return b
}

// block は版情報の1区画(長さ, 値の長さ, 種類, 名前, 値, 子)。
func block(key string, text bool, value []byte, children ...[]byte) []byte {
	b := make([]byte, 6)
	b = pad(append(b, wide(key)...), 4)
	n := len(value)
	if text {
		n /= 2
		le.PutUint16(b[4:], 1)
	}
	b = append(b, value...)
	for _, c := range children {
		b = append(pad(b, 4), c...)
	}
	le.PutUint16(b, uint16(len(b)))
	le.PutUint16(b[2:], uint16(n))
	return b
}

var versionForm = regexp.MustCompile(`^(\d{1,5})\.(\d{1,5})\.(\d{1,5})$`)

func versionInfo(version, file string) ([]byte, error) {
	m := versionForm.FindStringSubmatch(version)
	if m == nil {
		return nil, fmt.Errorf("版は x.y.z で指定してください: %q", version)
	}
	var n [3]uint32
	for i := range n {
		v, err := strconv.ParseUint(m[i+1], 10, 16)
		if err != nil {
			return nil, err
		}
		n[i] = uint32(v)
	}
	ms, ls := n[0]<<16|n[1], n[2]<<16
	var fixed bytes.Buffer
	put(&fixed, []uint32{0xFEEF04BD, 0x00010000, ms, ls, ms, ls, 0x3f, 0, 0x00040004, 1, 0, 0, 0})
	var strs [][]byte
	for _, kv := range [][2]string{
		{"CompanyName", "Orca Series Project"}, {"FileDescription", "Orca Port"},
		{"FileVersion", version}, {"OriginalFilename", file},
		{"ProductName", "Orca Port"}, {"ProductVersion", version},
	} {
		strs = append(strs, block(kv[0], true, wide(kv[1])))
	}
	var translation bytes.Buffer
	put(&translation, uint16(langEnUS), uint16(1200))
	return block("VS_VERSION_INFO", false, fixed.Bytes(),
		block("StringFileInfo", true, nil, block("040904b0", true, nil, strs...)),
		block("VarFileInfo", true, nil, block("Translation", false, translation.Bytes()))), nil
}

// coff は .rsrc 1つだけを持つ amd64 のオブジェクトを作る。
// 木は 種類 → 番号 → 言語 の3段。データの位置はリンカーに直してもらう。
func coff(res []resource) []byte {
	slices.SortFunc(res, func(a, b resource) int {
		if a.typ != b.typ {
			return a.typ - b.typ
		}
		return a.id - b.id
	})
	var types []int
	byType := map[int][]resource{}
	for _, r := range res {
		if byType[r.typ] == nil {
			types = append(types, r.typ)
		}
		byType[r.typ] = append(byType[r.typ], r)
	}
	const dir, ent, leaf = 16, 8, 16
	typeAt := dir + ent*len(types)
	nameAt := typeAt
	for _, t := range types {
		nameAt += dir + ent*len(byType[t])
	}
	entryAt := nameAt + (dir+ent)*len(res)
	dataAt := entryAt + leaf*len(res)

	var b bytes.Buffer
	header := func(n int) { put(&b, uint32(0), uint32(0), uint32(0), uint16(0), uint16(n)) }
	const sub = uint32(1 << 31)
	header(len(types))
	at := typeAt
	for _, t := range types {
		put(&b, uint32(t), uint32(at)|sub)
		at += dir + ent*len(byType[t])
	}
	i := 0
	for _, t := range types {
		header(len(byType[t]))
		for _, r := range byType[t] {
			put(&b, uint32(r.id), uint32(nameAt+(dir+ent)*i)|sub)
			i++
		}
	}
	for i := range res {
		header(1)
		put(&b, uint32(langEnUS), uint32(entryAt+leaf*i))
	}
	var data []byte
	var relocs bytes.Buffer
	for _, r := range res {
		put(&relocs, uint32(b.Len()), uint32(0), uint16(3)) // IMAGE_REL_AMD64_ADDR32NB
		put(&b, uint32(dataAt+len(data)), uint32(len(r.data)), uint32(0), uint32(0))
		data = pad(append(data, r.data...), 8)
	}
	b.Write(data)
	section := b.Bytes()

	const rawAt = 20 + 40
	relocAt := rawAt + len(section)
	var o bytes.Buffer
	put(&o, uint16(0x8664), uint16(1), uint32(0), uint32(relocAt+relocs.Len()), uint32(1), uint16(0), uint16(0))
	name := [8]byte{'.', 'r', 's', 'r', 'c'}
	put(&o, name, uint32(0), uint32(0), uint32(len(section)), uint32(rawAt), uint32(relocAt), uint32(0),
		uint16(len(res)), uint16(0), uint32(0x40000040))
	o.Write(section)
	o.Write(relocs.Bytes())
	put(&o, name, uint32(0), uint16(1), uint16(0), uint8(3), uint8(0)) // 節を指す記号
	put(&o, uint32(4))                                                 // 空の文字列表
	return o.Bytes()
}
