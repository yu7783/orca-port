// Package engineget は llama-server を公式の配布元から取得して導入する。
//
// フォルダの構成(Root の下):
//
//	current/   使っている版。設定の serverPath はここを指す
//	previous/  1つ前の版
//	staging/   取得と展開の作業場所
package engineget

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed LICENSE-llama.cpp.txt
var license []byte

const serverName = "llama-server.exe"

// ErrDeclined は利用者が取得を断ったことを表す。
var ErrDeclined = errors.New("取得をやめました")

// Plan は取得する内容。利用者に見せて確認する。
type Plan struct {
	Tag   string
	Kind  Kind
	Base  string
	Files []File
}

// URL はファイルの出所。
func (p Plan) URL(f File) string { return p.Base + p.Tag + "/" + f.Name }

// Total は取得する合計の大きさ。
func (p Plan) Total() (n int64) {
	for _, f := range p.Files {
		n += f.Size
	}
	return n
}

// Describe は確認の画面に出す文章。
func (p Plan) Describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "llama.cpp %s(%s 版)を次の場所から取得します。\n\n", p.Tag, p.Kind)
	for _, f := range p.Files {
		fmt.Fprintf(&b, "・%s(%.1f MB)\n  %s\n", f.Name, float64(f.Size)/1e6, p.URL(f))
	}
	fmt.Fprintf(&b, "\n合計 %.1f MB\nllama.cpp は MIT ライセンスです。", float64(p.Total())/1e6)
	if p.Kind == CUDA13 || p.Kind == CUDA12 {
		b.WriteString("\nCUDA の実行時DLLには NVIDIA の利用条件(CUDA Toolkit EULA)が適用されます。")
	}
	return b.String()
}

// NewPlan は固定した版の取得内容を返す。
func NewPlan(kind Kind) (Plan, error) {
	files, ok := pins[kind]
	if !ok {
		return Plan{}, fmt.Errorf("知らない種類です: %q", kind)
	}
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		return Plan{}, errors.New("自動の導入は Windows(x64)だけに対応しています")
	}
	return Plan{Tag: Tag, Kind: kind, Base: baseURL, Files: files}, nil
}

// Installer は Root の下へ導入する。
type Installer struct {
	Root     string
	Client   *http.Client
	Progress func(done, total int64)
	// Probe は実行ファイルが動くか調べる。nil なら --version を実行する。
	Probe func(ctx context.Context, exe string) error
	// Switch は版を入れ替える間だけ呼び出し側のエンジンを止める。
	// 返した関数は入れ替えの後(失敗した時も)呼ぶ。nil でよい。
	Switch func() (resume func())
}

// ServerPath は設定に書く llama-server の場所。版を入れ替えても変わらない。
func (in *Installer) ServerPath() string { return filepath.Join(in.Root, "current", serverName) }

// Install は confirm が true を返した場合だけ取得し、動作を確かめてから切り替える。
// 失敗した場合、使っている版は変わらない。
func (in *Installer) Install(ctx context.Context, p Plan, confirm func(Plan) bool) error {
	if confirm == nil || !confirm(p) {
		return ErrDeclined
	}
	staging := filepath.Join(in.Root, "staging")
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	next := filepath.Join(staging, "new")
	if err := os.MkdirAll(next, 0o755); err != nil {
		return err
	}
	var done int64
	for _, f := range p.Files {
		if f.Name != filepath.Base(f.Name) {
			return fmt.Errorf("ファイル名が不正です: %q", f.Name)
		}
		zipPath := filepath.Join(staging, f.Name)
		var progress func(int64)
		if in.Progress != nil {
			base := done
			progress = func(n int64) { in.Progress(base+n, p.Total()) }
		}
		if err := Download(ctx, in.Client, p.URL(f), zipPath, f.Size, f.SHA256, progress); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		if err := Unzip(zipPath, next, Limits{}); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		done += f.Size
		os.Remove(zipPath)
	}
	if _, err := os.Stat(filepath.Join(next, serverName)); err != nil {
		return fmt.Errorf("書庫に %s がありません", serverName)
	}
	if err := os.WriteFile(filepath.Join(next, "LICENSE-llama.cpp.txt"), license, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(next, "version.txt"), []byte(p.Tag+" "+string(p.Kind)+"\n"), 0o644); err != nil {
		return err
	}
	if err := in.probe(ctx, filepath.Join(next, serverName)); err != nil {
		return fmt.Errorf("取得した llama-server が動きません。今の版を使い続けます: %w", err)
	}
	return in.switchTo(ctx, next)
}

func (in *Installer) switchTo(ctx context.Context, next string) error {
	if in.Switch != nil {
		defer in.Switch()()
	}
	current := filepath.Join(in.Root, "current")
	previous := filepath.Join(in.Root, "previous")
	// 前回、入れ替えの途中で止まっていた場合は戻す
	if !exists(current) && exists(previous) {
		if err := os.Rename(previous, current); err != nil {
			return err
		}
	}
	had := exists(current)
	if had {
		if err := os.RemoveAll(previous); err != nil {
			return fmt.Errorf("前の版を片付けられません: %w", err)
		}
		if err := os.Rename(current, previous); err != nil {
			return fmt.Errorf("今の版を動かせません。llama-server が動いていないか確かめてください: %w", err)
		}
	}
	err := os.Rename(next, current)
	if err == nil {
		if err = in.probe(ctx, in.ServerPath()); err == nil {
			return nil
		}
		if rerr := os.RemoveAll(current); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	if had {
		if rerr := os.Rename(previous, current); rerr != nil {
			return errors.Join(err, fmt.Errorf("前の版へ戻せません(%s にあります): %w", previous, rerr))
		}
	}
	return fmt.Errorf("切り替えに失敗したため、元に戻しました: %w", err)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (in *Installer) probe(ctx context.Context, exe string) error {
	if in.Probe != nil {
		return in.Probe(ctx, exe)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	hide(cmd)
	cmd.WaitDelay = 2 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out[:min(len(out), 500)])))
	}
	return nil
}
