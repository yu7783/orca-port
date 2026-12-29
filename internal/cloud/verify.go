package cloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Verify はキーが使えるかを、料金のかからない参照(一覧など)だけで確かめる。
// 自動では呼ばない。利用者が明示的に実行したときに使う。
func Verify(ctx context.Context, p Provider, keys KeySource, transport http.RoundTripper) error {
	b, err := New(Config{Providers: []Provider{p}}, keys, Options{Transport: transport})
	if err != nil {
		return err
	}
	defer b.Close()
	t := b.providers[p.Name]
	base := strings.TrimSuffix(strings.TrimSuffix(t.url, "/chat/completions"), "/messages")
	path := "/models"
	if p.Kind == OpenRouter {
		path = "/key" // models はキーなしでも返るので確認にならない
	}
	status, _, err := b.api(ctx, t, http.MethodGet, base+path, "", nil)
	switch {
	case err != nil:
		return err
	case status == 200:
		return nil
	case status == 401 || status == 403:
		return errors.New("API キーが拒否されました")
	}
	return fmt.Errorf("接続確認に失敗しました(状態 %d)", status)
}

// api は一覧や一括処理の呼び出し。やり直さない。エラー文に応答やキーを入れない。
func (b *Backend) api(ctx context.Context, p target, method, url, contentType string, body []byte) (int, []byte, error) {
	var key string
	if !p.NoKey {
		var err error
		key, err = b.keys.Key(p.Name)
		key = strings.TrimSpace(key)
		if err != nil || key == "" || strings.ContainsAny(key, "\r\n\x00") {
			return 0, nil, errNoKey
		}
	}
	ctx, cancel := context.WithTimeout(ctx, b.opt.HeaderTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, nil, errNoKey
	}
	req.GetBody = nil
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if p.Kind == Anthropic {
		req.Header.Set("anthropic-version", anthropicVersion)
		req.Header.Set("x-api-key", key)
	} else if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := b.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("接続先 %q と通信できません", p.Name)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(io.LimitReader(res.Body, 300<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("接続先 %q の応答が途中で切れました", p.Name)
	}
	return res.StatusCode, out, nil
}

// errNoKey は要求を送る前の失敗。
var errNoKey = errors.New("API キーが使えないため、送っていません")
