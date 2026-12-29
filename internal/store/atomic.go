package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ErrCorrupt は保存した内容が壊れているか、差し替えられていることを示す。
var ErrCorrupt = errors.New("保存された内容が壊れています")

// WriteFileAtomic は一時ファイルへ書き、ディスクへ同期してから置き換える。
// 途中で電源が切れても、path には古い内容か新しい内容のどちらかが残る。
func WriteFileAtomic(path string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return replaceRetry(tmp, path)
}

// replaceRetry は置き換え先を他が開いている間の一時的な失敗をやり直す。
func replaceRetry(from, to string) (err error) {
	for i := range 20 {
		if err = replaceFile(from, to); err == nil {
			return nil
		}
		time.Sleep(time.Duration(i+1) * time.Millisecond)
	}
	return err
}

type envelope struct {
	SHA256 string          `json:"sha256"`
	Data   json.RawMessage `json:"data"`
}

// SaveJSON は設定や状態を検査値つきで壊れにくく保存する。暗号化はしないので、
// 会話の本文や鍵は入れないこと。
func SaveJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	out, err := json.Marshal(envelope{hex.EncodeToString(sum[:]), data})
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, out)
}

// LoadJSON は SaveJSON の内容を読む。ファイルがなければ fs.ErrNotExist。
// 壊れていれば、消さずに別名へ退避して ErrCorrupt を返す。
func LoadJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var e envelope
	if json.Unmarshal(raw, &e) == nil {
		sum := sha256.Sum256(e.Data)
		if hex.EncodeToString(sum[:]) == e.SHA256 {
			return json.Unmarshal(e.Data, v)
		}
	}
	aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixNano())
	if err := os.Rename(path, aside); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w(退避にも失敗: %v)", ErrCorrupt, err)
	}
	return fmt.Errorf("%w: %s へ退避しました", ErrCorrupt, aside)
}
