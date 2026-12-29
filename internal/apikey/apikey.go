// Package apikey はクラウドの API キーを internal/secret に保存し、cloud.KeySource にする。
//
// 登録は利用者が自分の端末で行う。コマンドライン引数では受け取らない。
// 管理画面や遠隔の入口には Viewer だけを渡す(値を読むことも書くこともできない)。
package apikey

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"

	"orcaport/internal/cloud"
	"orcaport/internal/secret"
)

const prefix = "apikey."

var providerName = regexp.MustCompile(`^[a-z0-9_-]{1,48}$`)

// Info は画面に出してよい情報。値そのものは含まない。
type Info struct {
	Provider   string `json:"provider"`
	Registered bool   `json:"registered"`
	Last4      string `json:"last4,omitempty"`
	Source     string `json:"source,omitempty"` // "store" か "env"
}

// Manager はキーの登録と取り出し。
type Manager struct {
	store secret.Store
	env   map[string]string // 接続先 → 環境変数名。設定で明示したものだけ
}

var _ cloud.KeySource = (*Manager)(nil)

// New は Manager を作る。env は設定に書かれた対応だけを渡す(nil なら環境変数は見ない)。
func New(store secret.Store, env map[string]string) *Manager {
	return &Manager{store, env}
}

func check(provider string) error {
	if !providerName.MatchString(provider) {
		return errors.New("接続先の名前は英小文字・数字・_ - にしてください")
	}
	return nil
}

func (m *Manager) lookup(provider string) (value []byte, source string, err error) {
	if err := check(provider); err != nil {
		return nil, "", err
	}
	if name := m.env[provider]; name != "" {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return []byte(v), "env", nil
		}
	}
	v, err := m.store.Get(prefix + provider)
	if err != nil {
		return nil, "", err
	}
	return v.Reveal(), "store", nil
}

// Key は cloud.KeySource の実装。
func (m *Manager) Key(provider string) (string, error) {
	v, _, err := m.lookup(provider)
	if errors.Is(err, secret.ErrNotFound) {
		return "", fmt.Errorf("接続先 %q のキーは登録されていません", provider)
	}
	return string(v), err
}

// Register は in から1行読んで保存する。in が端末なら入力を画面に出さない。
// 案内は prompt に書く。
func (m *Manager) Register(provider string, in io.Reader, prompt io.Writer) error {
	if err := check(provider); err != nil {
		return err
	}
	if f, ok := in.(*os.File); ok {
		restore, err := hideInput(f)
		if err != nil {
			return err
		}
		defer func() {
			restore()
			fmt.Fprintln(prompt)
		}()
	}
	fmt.Fprintf(prompt, "%s の API キーを貼り付けて Enter: ", provider)
	line, err := readLine(in)
	defer clear(line)
	if err != nil {
		return err
	}
	key := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("\ufeff")))
	if len(key) < 8 || bytes.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return errors.New("キーの形ではありません(8文字以上の半角英数字・記号)")
	}
	return m.store.Set(prefix+provider, secret.NewValue(key))
}

// readLine は改行まで読む。余分に読み込まないよう1バイトずつ読む。
func readLine(r io.Reader) ([]byte, error) {
	line := make([]byte, 0, 512)
	var b [1]byte
	for len(line) <= 4096 {
		n, err := r.Read(b[:])
		if n == 1 {
			if b[0] == '\n' {
				return line, nil
			}
			line = append(line, b[0])
		}
		if err == io.EOF {
			return line, nil
		}
		if err != nil {
			return line, errors.New("入力を読めません")
		}
	}
	return line, errors.New("入力が長すぎます")
}

// Remove は保存したキーを消す。環境変数は消せない。
func (m *Manager) Remove(provider string) error {
	if err := check(provider); err != nil {
		return err
	}
	return m.store.Delete(prefix + provider)
}

// Status は有無と末尾4文字を返す。
func (m *Manager) Status(provider string) (Info, error) {
	v, source, err := m.lookup(provider)
	defer clear(v)
	if errors.Is(err, secret.ErrNotFound) {
		return Info{Provider: provider}, nil
	}
	if err != nil {
		return Info{}, err
	}
	i := Info{Provider: provider, Registered: true, Source: source}
	if len(v) >= 12 { // 短い値は末尾も出さない
		i.Last4 = string(v[len(v)-4:])
	}
	return i, nil
}

// Verify は料金のかからない参照でキーを確かめる。利用者が明示的に実行したときだけ呼ぶ。
func (m *Manager) Verify(ctx context.Context, p cloud.Provider, transport http.RoundTripper) error {
	return cloud.Verify(ctx, p, m, transport)
}

// Viewer は状態を見るだけの口。型変換しても Manager には戻せない。
type Viewer struct{ m *Manager }

// Viewer は管理画面や API に渡す口を返す。
func (m *Manager) Viewer() Viewer { return Viewer{m} }

// Status は Manager.Status と同じ。
func (v Viewer) Status(provider string) (Info, error) { return v.m.Status(provider) }
