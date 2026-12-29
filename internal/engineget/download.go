package engineget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// Download は url を dest に保存する。大きさと SHA-256 の両方が合う場合だけ
// dest ができる。progress は nil でよい。
func Download(ctx context.Context, client *http.Client, url, dest string, size int64, sum string, progress func(int64)) error {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "orcaport")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("取得できません: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("取得できません: %s", res.Status)
	}
	part := dest + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	defer os.Remove(part) // 成功した後は無いので何もしない
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h, &counter{f: progress}), io.LimitReader(res.Body, size+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("取得が途中で切れました: %w", err)
	}
	if n != size {
		return fmt.Errorf("大きさが合いません(期待 %d バイト、実際 %d バイト)", size, n)
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, sum) {
		return fmt.Errorf("SHA-256 が合いません。取得した内容は使いません(期待 %s、実際 %s)", sum, got)
	}
	return os.Rename(part, dest)
}

type counter struct {
	n int64
	f func(int64)
}

func (c *counter) Write(b []byte) (int, error) {
	c.n += int64(len(b))
	if c.f != nil {
		c.f(c.n)
	}
	return len(b), nil
}
