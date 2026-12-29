package auth

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// testdata は別の実装(python-qrcode)が作った行列。型番とマスクを固定して全モジュールを照合する。
func TestQRGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/qr_golden.txt")
	if err != nil {
		t.Fatal(err)
	}
	alpha := "https://pc.tail1234.ts.net/ui/#pair=AbCdEfGhIjKlMnOpQrStUv_-"
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(b), "\r", "")), "\n")[1:]
	cases := 0
	for len(lines) > 0 {
		f := strings.Fields(lines[0])
		v, _ := strconv.Atoi(f[0])
		mask, _ := strconv.Atoi(f[1])
		n, _ := strconv.Atoi(f[2])
		text := []byte(strings.Repeat(alpha, 8)[:n])
		m := qrBuild(text, v, mask)
		for y, want := range lines[1 : 1+m.n] {
			for x := range m.n {
				if m.dark[y*m.n+x] != (want[x] == '#') {
					t.Fatalf("型番%d マスク%d: (%d,%d) が違う", v, mask, x, y)
				}
			}
		}
		if auto, err := qrEncode(text); err != nil || auto.n != m.n {
			t.Fatalf("型番%dの自動選択: %v", v, err)
		}
		lines = lines[1+m.n:]
		cases++
	}
	if cases != 17 {
		t.Fatal(cases)
	}
}

func TestReedSolomonKnown(t *testing.T) {
	// "HELLO WORLD" 1-M の広く知られた例
	got := reedSolomon([]byte{32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17}, 10)
	want := []byte{196, 35, 39, 119, 235, 215, 231, 226, 93, 23}
	if string(got) != string(want) {
		t.Fatal(got)
	}
}

func TestQRSVG(t *testing.T) {
	s, err := QRSVG("https://pc.example/ui/#pair=x")
	if err != nil || !strings.HasPrefix(s, "<svg") || !strings.Contains(s, "viewBox") {
		t.Fatal(err)
	}
	if _, err := QRSVG(strings.Repeat("a", 214)); err == nil {
		t.Fatal("長すぎるのに通った")
	}
}
