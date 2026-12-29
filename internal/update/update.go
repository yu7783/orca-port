// Package update は Orca Port 本体の更新を確かめ、利用者の操作で入れる。
//
// リリースには次の3つを置く。
//
//	orcaport-<版>-windows-x64.zip
//	SHA256SUMS
//	SHA256SUMS.sig   SHA256SUMS 全体の Ed25519 署名(base64)
//
// 署名の対象にファイル名(版を含む)があるので、古い版を新しい版と偽れない。
package update

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"orcaport/internal/engineget"
)

// publicKey はビルド時に -ldflags "-X orcaport/internal/update.publicKey=<base64>" で埋める。
// 空の場合は確認と案内だけで、導入はしない。
var publicKey string

const (
	DefaultRepo = "yu7783/orca-port"
	interval    = 24 * time.Hour
)

// Files は更新で入れ替える実行ファイル。
var Files = []string{"orcaport.exe", "orcaport-tray.exe"}

// ErrNoKey は公開鍵が無いため導入できないことを表す。
var ErrNoKey = errors.New("このビルドには更新の署名を確かめる公開鍵がないため、自動では入れられません。配布ページから入手してください")

// ErrSignature は署名が合わないことを表す。
var ErrSignature = errors.New("更新の署名が確かめられません。入れません")

// Updater は更新の確認と導入を行う。
type Updater struct {
	Repo      string // 空なら DefaultRepo
	APIBase   string // 空なら https://api.github.com
	WebBase   string // 空なら https://github.com
	Client    *http.Client
	Current   string // 今の版
	StateFile string // 最後に確認した時刻を書く
	Key       ed25519.PublicKey
	Now       func() time.Time
}

// New はビルドに埋めた公開鍵を使う Updater を返す。
func New(repo, current, stateFile string) *Updater {
	u := &Updater{Repo: repo, Current: current, StateFile: stateFile}
	if k, err := base64.StdEncoding.DecodeString(publicKey); err == nil && len(k) == ed25519.PublicKeySize {
		u.Key = k
	}
	return u
}

// CanInstall は署名を確かめて導入できるかを返す。
func (u *Updater) CanInstall() bool { return len(u.Key) == ed25519.PublicKeySize }

// Release は新しい版。
type Release struct {
	Version string `json:"version"`
	Page    string `json:"page"` // 案内する配布ページ
}

var repoForm = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func (u *Updater) repo() (string, error) {
	r := u.Repo
	if r == "" {
		r = DefaultRepo
	}
	if !repoForm.MatchString(r) || strings.Contains(r, "..") {
		return "", fmt.Errorf("更新の確認先の書き方が不正です: %q", r)
	}
	return r, nil
}

func (u *Updater) web() string {
	if u.WebBase != "" {
		return u.WebBase
	}
	return "https://github.com"
}

type state struct {
	Checked time.Time `json:"checked"`
	Latest  string    `json:"latest"`
}

// Check は新しい版があれば返す。無ければ nil。
// force でない限り、通信は1日1回まで(失敗した回も数える)で、
// それ以外は前回の結果を返す。
func (u *Updater) Check(ctx context.Context, force bool) (*Release, error) {
	repo, err := u.repo()
	if err != nil {
		return nil, err
	}
	now := time.Now
	if u.Now != nil {
		now = u.Now
	}
	var s state
	if b, err := os.ReadFile(u.StateFile); err == nil {
		json.Unmarshal(b, &s)
	}
	since := now().Sub(s.Checked)
	if !force && since >= 0 && since < interval {
		return u.release(repo, s.Latest), nil
	}
	s.Checked = now()
	latest, err := u.latest(ctx, repo)
	if err == nil {
		s.Latest = latest
	}
	if b, merr := json.Marshal(s); merr == nil && u.StateFile != "" {
		os.MkdirAll(filepath.Dir(u.StateFile), 0o700)
		os.WriteFile(u.StateFile, b, 0o600)
	}
	if err != nil {
		return nil, fmt.Errorf("更新を確認できません: %w", err)
	}
	return u.release(repo, latest), nil
}

func (u *Updater) release(repo, version string) *Release {
	if !Newer(version, u.Current) {
		return nil
	}
	// 配布ページは応答の値を使わず、こちらで組み立てる
	return &Release{Version: version, Page: u.web() + "/" + repo + "/releases/tag/v" + version}
}

func (u *Updater) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "orcaport")
	res, err := u.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("応答が大きすぎます")
	}
	return b, nil
}

func (u *Updater) client() *http.Client {
	if u.Client != nil {
		return u.Client
	}
	return &http.Client{Timeout: 30 * time.Minute}
}

func (u *Updater) latest(ctx context.Context, repo string) (string, error) {
	base := u.APIBase
	if base == "" {
		base = "https://api.github.com"
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := u.get(ctx, base+"/repos/"+repo+"/releases/latest", 4<<20)
	if err != nil {
		return "", err
	}
	var r struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "", err
	}
	v := strings.TrimPrefix(r.Tag, "v")
	if _, ok := parse(v); !ok || r.Draft || r.Prerelease {
		return "", fmt.Errorf("版の番号を読めません: %q", r.Tag)
	}
	return v, nil
}

var versionForm = regexp.MustCompile(`^(\d{1,6})\.(\d{1,6})\.(\d{1,6})$`)

func parse(v string) (n [3]int, ok bool) {
	m := versionForm.FindStringSubmatch(v)
	if m == nil {
		return n, false
	}
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1])
	}
	return n, true
}

// Newer は a が b より新しいかを返す。読めない版は新しいとみなさない。
func Newer(a, b string) bool {
	x, ok := parse(a)
	y, ok2 := parse(b)
	if !ok || !ok2 {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// ZipName は版ごとの配布ファイル名。
func ZipName(version string) string { return "orcaport-" + version + "-windows-x64.zip" }

// Fetch は署名を確かめて dir に取得し、展開したフォルダを返す。何も入れ替えない。
func (u *Updater) Fetch(ctx context.Context, r Release, dir string) (string, error) {
	if !u.CanInstall() {
		return "", ErrNoKey
	}
	repo, err := u.repo()
	if err != nil {
		return "", err
	}
	if !Newer(r.Version, u.Current) {
		return "", errors.New("今の版より新しくありません")
	}
	base := u.web() + "/" + repo + "/releases/download/v" + r.Version + "/"
	sums, err := u.get(ctx, base+"SHA256SUMS", 1<<20)
	if err != nil {
		return "", fmt.Errorf("SHA256SUMS を取得できません: %w", err)
	}
	sig, err := u.get(ctx, base+"SHA256SUMS.sig", 1<<10)
	if err != nil {
		return "", fmt.Errorf("%w(署名を取得できません: %v)", ErrSignature, err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || !ed25519.Verify(u.Key, sums, raw) {
		return "", ErrSignature
	}
	name := ZipName(r.Version)
	sum := ""
	for _, line := range strings.Split(string(sums), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			sum = f[0]
		}
	}
	if sum == "" {
		return "", fmt.Errorf("署名された一覧に %s がありません", name)
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	zipPath := filepath.Join(dir, name)
	// 大きさは署名の対象の SHA-256 で足りるので、上限として調べる
	size, err := u.size(ctx, base+name)
	if err != nil {
		return "", err
	}
	if err := engineget.Download(ctx, u.client(), base+name, zipPath, size, sum, nil); err != nil {
		return "", err
	}
	out := filepath.Join(dir, "new")
	if err := engineget.Unzip(zipPath, out, engineget.Limits{Files: 200, FileBytes: 200 << 20, Total: 500 << 20}); err != nil {
		return "", err
	}
	for _, f := range Files {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			return "", fmt.Errorf("配布ファイルに %s がありません", f)
		}
	}
	return out, nil
}

func (u *Updater) size(ctx context.Context, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return 0, err
	}
	res, err := u.client().Do(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength <= 0 || res.ContentLength > 200<<20 {
		return 0, fmt.Errorf("配布ファイルの大きさを確かめられません: %s", res.Status)
	}
	return res.ContentLength, nil
}

// Apply は newDir の実行ファイルを appDir のものと入れ替える。
// 動作中の実行ファイルは消せないが名前は変えられるので、古いものは .old にする。
// verify が失敗した場合は元に戻す。
func Apply(appDir, newDir string, verify func() error) (err error) {
	type swapped struct{ path, old string }
	var done []swapped
	defer func() {
		if err == nil {
			return
		}
		for i := len(done) - 1; i >= 0; i-- {
			s := done[i]
			if rerr := os.Remove(s.path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				err = errors.Join(err, rerr)
			}
			if rerr := os.Rename(s.old, s.path); rerr != nil {
				err = errors.Join(err, fmt.Errorf("元に戻せません(%s に残っています): %w", s.old, rerr))
			}
		}
		err = fmt.Errorf("更新に失敗したため、元に戻しました: %w", err)
	}()
	for _, f := range Files {
		path, old := filepath.Join(appDir, f), filepath.Join(appDir, f+".old")
		os.Remove(old)
		if err = os.Rename(path, old); err != nil {
			return err
		}
		done = append(done, swapped{path, old})
		if err = copyFile(filepath.Join(newDir, f), path); err != nil {
			return err
		}
	}
	if verify != nil {
		return verify()
	}
	return nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// Cleanup は前回の更新で残った古いファイルを消す。
func Cleanup(appDir string) {
	for _, f := range Files {
		os.Remove(filepath.Join(appDir, f+".old"))
	}
}
