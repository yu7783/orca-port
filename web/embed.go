// Package web は管理画面の静的ファイルを持つ。admin.New の assets に渡す。
package web

import "embed"

//go:embed index.html manifest.json *.js *.css *.svg *.png
var Assets embed.FS
