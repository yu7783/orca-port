package main

import (
	"bytes"
	"embed"
	"image"
	"image/color"
	"image/png"
)

// 図柄は web/icon.svg に合わせている。差し替えるには icons/ の PNG を置き換える
// (tray-on-dark/light は正方形の透過PNG、app は実行ファイル用で web/icon-512.png の写し)。
//
//go:embed icons/tray-on-dark.png icons/tray-on-light.png
var icons embed.FS

// iconPNG は指定の大きさに縮めたアイコンを PNG で返す。
func iconPNG(light bool, size int) ([]byte, error) {
	name := "icons/tray-on-dark.png"
	if light {
		name = "icons/tray-on-light.png"
	}
	b, err := icons.ReadFile(name)
	if err != nil {
		return nil, err
	}
	src, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = png.Encode(&out, shrink(src, size))
	return out.Bytes(), err
}

// shrink は面積の平均で縮める。
func shrink(src image.Image, size int) image.Image {
	sb := src.Bounds()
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
	return dst
}
