package engineget

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type entry struct {
	name, body string
	mode       fs.FileMode
}

func makeZip(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		h.SetMode(mode)
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte(e.body))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func fileOf(name string, data []byte) File {
	sum := sha256.Sum256(data)
	return File{name, int64(len(data)), hex.EncodeToString(sum[:])}
}

func serve(t *testing.T, h http.HandlerFunc) Plan {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return Plan{Tag: "t1", Kind: CPU, Base: s.URL + "/"}
}

// probe は中身が "ok" の llama-server だけを動くとみなす。
func probe(_ context.Context, exe string) error {
	b, err := os.ReadFile(exe)
	if err != nil || string(b) != "ok" {
		return errors.New("動かない")
	}
	return nil
}

func installed(t *testing.T) *Installer {
	t.Helper()
	in := &Installer{Root: t.TempDir(), Probe: probe}
	os.MkdirAll(filepath.Join(in.Root, "current"), 0o755)
	os.WriteFile(in.ServerPath(), []byte("ok"), 0o755)
	os.WriteFile(filepath.Join(in.Root, "current", "mark"), []byte("old"), 0o644)
	return in
}

func stillOld(t *testing.T, in *Installer) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(in.Root, "current", "mark")); err != nil || string(b) != "old" {
		t.Fatalf("前の版が残っていない: %v %q", err, b)
	}
	if _, err := os.Stat(filepath.Join(in.Root, "staging")); err == nil {
		t.Fatal("作業フォルダが残っている")
	}
}

func yes(Plan) bool { return true }

func TestInstall(t *testing.T) {
	a := makeZip(t, entry{name: "llama-server.exe", body: "ok"})
	b := makeZip(t, entry{name: "cudart.dll", body: "dll"})
	p := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/t1/a.zip" {
			w.Write(a)
		} else {
			w.Write(b)
		}
	})
	p.Files = []File{fileOf("a.zip", a), fileOf("b.zip", b)}
	in := installed(t)
	stopped, resumed := 0, 0
	in.Switch = func() func() { stopped++; return func() { resumed++ } }
	if err := in.Install(context.Background(), p, yes); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"llama-server.exe", "cudart.dll", "LICENSE-llama.cpp.txt", "version.txt"} {
		if _, err := os.Stat(filepath.Join(in.Root, "current", f)); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(in.Root, "previous", "mark")); err != nil {
		t.Error(err)
	}
	if stopped != 1 || resumed != 1 {
		t.Error(stopped, resumed)
	}
}

func TestDeclinedDownloadsNothing(t *testing.T) {
	p := serve(t, func(http.ResponseWriter, *http.Request) { t.Error("通信した") })
	p.Files = []File{{"a.zip", 1, "00"}}
	in := installed(t)
	if err := in.Install(context.Background(), p, func(Plan) bool { return false }); !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	if err := in.Install(context.Background(), p, nil); !errors.Is(err, ErrDeclined) {
		t.Fatal(err)
	}
	if !strings.Contains(p.Describe(), "a.zip") || !strings.Contains(p.Describe(), p.URL(p.Files[0])) {
		t.Fatal(p.Describe())
	}
}

func TestFailuresKeepOldVersion(t *testing.T) {
	good := makeZip(t, entry{name: "llama-server.exe", body: "ok"})
	broken := makeZip(t, entry{name: "llama-server.exe", body: "crash"})
	empty := makeZip(t, entry{name: "readme", body: "x"})
	cut := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(good)))
		w.Write(good[:len(good)/2])
	}
	send := func(b []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.Write(b) }
	}
	tampered := bytes.Clone(good)
	tampered[len(tampered)-1] ^= 1
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		file File
		want string
	}{
		"途中切れ":   {cut, fileOf("a.zip", good), "切れ"},
		"短い":     {send(good[:10]), fileOf("a.zip", good), "大きさ"},
		"長い":     {send(append(bytes.Clone(good), 'x')), fileOf("a.zip", good), "大きさ"},
		"ハッシュ":   {send(tampered), fileOf("a.zip", good), "SHA-256"},
		"404":    {http.NotFound, fileOf("a.zip", good), "404"},
		"動作しない":  {send(broken), fileOf("a.zip", broken), "動きません"},
		"本体が無い":  {send(empty), fileOf("a.zip", empty), "ありません"},
		"悪意ある書庫": {send(makeZip(t, entry{name: "../evil", body: "x"})), fileOf("a.zip", makeZip(t, entry{name: "../evil", body: "x"})), "不正"},
	} {
		t.Run(name, func(t *testing.T) {
			p := serve(t, c.h)
			p.Files = []File{c.file}
			in := installed(t)
			err := in.Install(context.Background(), p, yes)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatal(err)
			}
			stillOld(t, in)
		})
	}
}

func TestSwitchFailureRestores(t *testing.T) {
	a := makeZip(t, entry{name: "llama-server.exe", body: "ok"})
	p := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.Write(a) })
	p.Files = []File{fileOf("a.zip", a)}
	in := installed(t)
	// 展開先では動くが、切り替えた後は動かない
	in.Probe = func(_ context.Context, exe string) error {
		if exe == in.ServerPath() {
			return errors.New("切り替え先で動かない")
		}
		return nil
	}
	if err := in.Install(context.Background(), p, yes); err == nil || !strings.Contains(err.Error(), "元に戻しました") {
		t.Fatal(err)
	}
	stillOld(t, in)
}

func TestUnzipRejects(t *testing.T) {
	cases := map[string][]entry{
		"親":     {{name: "../x"}},
		"深い親":   {{name: "a/../../x"}},
		"絶対":    {{name: "/x"}},
		"ドライブ":  {{name: "C:/x"}},
		"逆斜線":   {{name: `..\x`}},
		"ADS":   {{name: "a.exe:s"}},
		"予約名":   {{name: "d/NUL.txt"}},
		"予約名2":  {{name: "com1"}},
		"末尾の点":  {{name: "a."}},
		"リンク":   {{name: "l", body: "/etc", mode: fs.ModeSymlink | 0o777}},
		"重複":    {{name: "a"}, {name: "A"}},
		"途中で悪い": {{name: "fine"}, {name: "../x"}},
	}
	for name, es := range cases {
		dir := t.TempDir()
		z := filepath.Join(dir, "z.zip")
		os.WriteFile(z, makeZip(t, es...), 0o644)
		out := filepath.Join(dir, "out")
		if err := Unzip(z, out, Limits{}); err == nil {
			t.Error(name, "が通った")
		}
		if _, err := os.Stat(out); err == nil {
			t.Error(name, "で何か書いた")
		}
	}
	dir := t.TempDir()
	z := filepath.Join(dir, "z.zip")
	os.WriteFile(z, makeZip(t, entry{name: "a", body: "12345"}, entry{name: "b", body: "12345"}), 0o644)
	for _, l := range []Limits{{FileBytes: 4}, {Total: 9}, {Files: 1}} {
		if err := Unzip(z, t.TempDir(), l); err == nil {
			t.Error("上限を超えた", l)
		}
	}
	if err := Unzip(z, t.TempDir(), Limits{FileBytes: 5, Total: 10}); err != nil {
		t.Error(err)
	}
}

func TestChooseAndPins(t *testing.T) {
	for _, c := range []struct {
		smi    string
		vulkan bool
		want   Kind
	}{
		{"591.44, 8.9\n", true, CUDA13},
		{"591.44, 6.1", true, CUDA12},
		{"560.00", true, CUDA12},
		{"472.12, 8.6", true, Vulkan},
		{"", true, Vulkan},
		{"", false, CPU},
	} {
		if got := choose(c.smi, c.vulkan); got != c.want {
			t.Error(c.smi, got, c.want)
		}
	}
	for k, files := range pins {
		for _, f := range files {
			if len(f.SHA256) != 64 || f.Size <= 0 {
				t.Error(k, f.Name)
			}
		}
	}
}
