package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// DefaultPort は中継専用の入口のポート。
const DefaultPort = 18101

// Tailscale は端末の Tailscale の状態。
type Tailscale struct {
	Installed bool   `json:"installed"`
	LoggedIn  bool   `json:"loggedIn"`
	State     string `json:"state,omitempty"` // Running、NeedsLogin、Stopped など
	Name      string `json:"name,omitempty"`  // pc.example.ts.net
	URL       string `json:"url,omitempty"`   // HTTPS証明書が使える場合だけ
}

// Runner は tailscale コマンドを実行して標準出力を返す。無ければ exec.ErrNotFound。
type Runner func(ctx context.Context, args ...string) ([]byte, error)

func runTailscale(ctx context.Context, args ...string) ([]byte, error) {
	exe, err := exec.LookPath("tailscale")
	if err != nil {
		// PATH に無い場合は既定の導入先を見る。
		exe = filepath.Join(os.Getenv("ProgramFiles"), "Tailscale", "tailscale.exe")
		if os.Getenv("ProgramFiles") == "" {
			return nil, exec.ErrNotFound
		}
		if _, err := os.Stat(exe); err != nil {
			return nil, exec.ErrNotFound
		}
	}
	return exec.CommandContext(ctx, exe, args...).Output()
}

// TailscaleStatus は `tailscale status --json` を読む。設定は変えない。run が nil なら実物を使う。
func TailscaleStatus(ctx context.Context, run Runner) (Tailscale, error) {
	if run == nil {
		run = runTailscale
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := run(ctx, "status", "--json")
	if errors.Is(err, exec.ErrNotFound) {
		return Tailscale{}, nil
	}
	var s struct {
		BackendState string
		Self         *struct{ DNSName string }
		CertDomains  []string
	}
	// 未ログインでは終了コードが0以外でも JSON が出ることがある。
	if json.Unmarshal(out, &s) != nil || s.BackendState == "" {
		return Tailscale{Installed: true}, fmt.Errorf("remote: tailscale の状態を読めません: %w", err)
	}
	res := Tailscale{Installed: true, State: s.BackendState, LoggedIn: s.BackendState == "Running"}
	if res.LoggedIn && s.Self != nil {
		res.Name = strings.TrimSuffix(s.Self.DNSName, ".")
		if slices.Contains(s.CertDomains, res.Name) {
			res.URL = "https://" + res.Name
		}
	}
	return res, nil
}

// ServeCommands は利用者が自分で実行するコマンドを返す。このソフトは実行しない。
func ServeCommands(port int) (on, status, off string) {
	on = fmt.Sprintf("tailscale serve --bg --https=443 localhost:%d", port)
	return on, "tailscale serve status", on + " off"
}
