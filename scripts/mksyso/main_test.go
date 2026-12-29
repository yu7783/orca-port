package main

import (
	"bytes"
	"debug/pe"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestSyso(t *testing.T) {
	d := t.TempDir()
	icon := filepath.Join(d, "i.png")
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 256, 256)))
	os.WriteFile(icon, b.Bytes(), 0o600)
	out := filepath.Join(d, "r.syso")
	if err := run("1.2.3", "a.exe", icon, out, filepath.Join(d, "a.ico")); err != nil {
		t.Fatal(err)
	}
	f, err := pe.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := f.Section(".rsrc")
	if s == nil || len(s.Relocs) != len(sizes)+3 {
		t.Fatal(s)
	}
	for _, v := range []string{"1.2", "v1.2.3", "1.2.99999"} {
		if run(v, "a.exe", icon, out, "") == nil {
			t.Error(v, "が通った")
		}
	}
}
