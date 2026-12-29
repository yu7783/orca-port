package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fake struct {
	tag            string
	zip, sums, sig []byte
	calls          int
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var b []byte
	switch p := r.URL.Path; {
	case p == "/repos/o/r/releases/latest":
		f.calls++
		b = []byte(`{"tag_name":"` + f.tag + `","html_url":"http://evil.example/"}`)
	case strings.HasSuffix(p, "/SHA256SUMS"):
		b = f.sums
	case strings.HasSuffix(p, "/SHA256SUMS.sig"):
		b = f.sig
	case strings.HasSuffix(p, ".zip"):
		b = f.zip
	}
	if b == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Write(b)
}

func pack(names ...string) []byte {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, n := range names {
		f, _ := w.Create(n)
		f.Write([]byte("new " + n))
	}
	w.Close()
	return b.Bytes()
}

func setup(t *testing.T) (*Updater, *fake, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader) // 試験の間だけの鍵
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{tag: "v1.2.0", zip: pack(Files...)}
	f.sums = []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(f.zip), ZipName("1.2.0")))
	f.sig = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, f.sums)))
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	u := &Updater{Repo: "o/r", APIBase: s.URL, WebBase: s.URL, Current: "1.1.9", Key: pub,
		StateFile: filepath.Join(t.TempDir(), "s.json")}
	return u, f, priv
}

func TestCheckOncePerDay(t *testing.T) {
	u, f, _ := setup(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	u.Now = func() time.Time { return now }
	for range 2 {
		r, err := u.Check(context.Background(), false)
		if err != nil || r == nil || r.Version != "1.2.0" || strings.Contains(r.Page, "evil") {
			t.Fatal(r, err)
		}
	}
	if f.calls != 1 {
		t.Fatal(f.calls)
	}
	now = now.Add(25 * time.Hour)
	u.Check(context.Background(), false)
	u.Check(context.Background(), true)
	if f.calls != 3 {
		t.Fatal(f.calls)
	}
	u.Current = "1.2.0"
	if r, err := u.Check(context.Background(), true); r != nil || err != nil {
		t.Fatal(r, err)
	}
	u.Repo = "o/../x"
	if _, err := u.Check(context.Background(), true); err == nil {
		t.Fatal("不正な確認先が通った")
	}
}

func TestNewer(t *testing.T) {
	if !Newer("1.10.0", "1.9.9") || Newer("1.0.0", "1.0.0") || Newer("0.9.0", "1.0.0") || Newer("x", "1.0.0") || Newer("2.0.0-rc1", "1.0.0") {
		t.Fatal("版の比較")
	}
}

func TestFetchRejectsForgery(t *testing.T) {
	rel := Release{Version: "1.2.0"}
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	for name, c := range map[string]struct {
		change func(*Updater, *fake, ed25519.PrivateKey)
		want   string
	}{
		"別の鍵": {func(_ *Updater, f *fake, _ ed25519.PrivateKey) {
			f.sig = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(otherPriv, f.sums)))
		}, "署名"},
		"一覧の改ざん": {func(_ *Updater, f *fake, _ ed25519.PrivateKey) {
			f.zip = pack(append([]string{"x"}, Files...)...)
			f.sums = []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(f.zip), ZipName("1.2.0")))
		}, "署名"},
		"署名なし":  {func(_ *Updater, f *fake, _ ed25519.PrivateKey) { f.sig = nil }, "署名"},
		"署名が壊れ": {func(_ *Updater, f *fake, _ ed25519.PrivateKey) { f.sig = []byte("???") }, "署名"},
		"本体の改ざん": {func(_ *Updater, f *fake, _ ed25519.PrivateKey) {
			f.zip = bytes.Clone(f.zip)
			f.zip[len(f.zip)-1] ^= 1
		}, "SHA-256"},
		"古い版の使い回し": {func(_ *Updater, f *fake, p ed25519.PrivateKey) {
			f.sums = []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(f.zip), ZipName("1.0.0")))
			f.sig = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(p, f.sums)))
		}, "ありません"},
		"公開鍵なし": {func(u *Updater, _ *fake, _ ed25519.PrivateKey) { u.Key = nil }, "公開鍵"},
	} {
		t.Run(name, func(t *testing.T) {
			u, f, p := setup(t)
			c.change(u, f, p)
			_, err := u.Fetch(context.Background(), rel, filepath.Join(t.TempDir(), "d"))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatal(err)
			}
		})
	}
}

func TestFetchApplyAndRollback(t *testing.T) {
	u, _, _ := setup(t)
	newDir, err := u.Fetch(context.Background(), Release{Version: "1.2.0"}, filepath.Join(t.TempDir(), "d"))
	if err != nil {
		t.Fatal(err)
	}
	app := t.TempDir()
	for _, f := range Files {
		os.WriteFile(filepath.Join(app, f), []byte("old "+f), 0o755)
	}
	check := func(prefix string) {
		t.Helper()
		for _, f := range Files {
			if b, _ := os.ReadFile(filepath.Join(app, f)); string(b) != prefix+f {
				t.Fatalf("%s: %q", f, b)
			}
		}
	}
	err = Apply(app, newDir, func() error { return errors.New("動かない") })
	if err == nil || !strings.Contains(err.Error(), "元に戻しました") {
		t.Fatal(err)
	}
	check("old ")
	// 2つ目の入れ替えで失敗しても、1つ目を戻す
	half := t.TempDir()
	os.WriteFile(filepath.Join(half, Files[0]), []byte("new"), 0o755)
	if Apply(app, half, nil) == nil {
		t.Fatal("成功した")
	}
	check("old ")
	if err := Apply(app, newDir, nil); err != nil {
		t.Fatal(err)
	}
	check("new ")
	Cleanup(app)
	if m, _ := filepath.Glob(filepath.Join(app, "*.old")); len(m) != 0 {
		t.Fatal(m)
	}
}

func TestEmbeddedKeyDefaultsOff(t *testing.T) {
	if New("", "1.0.0", "").CanInstall() {
		t.Fatal("公開鍵が未設定なのに導入できる")
	}
}
