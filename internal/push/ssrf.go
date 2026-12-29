package push

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

var ErrEndpoint = errors.New("push: この送り先は使えません")

// 主要ブラウザーのプッシュ事業者だけを許す。先頭が . のものは下位の名前すべて。
var services = []string{
	"fcm.googleapis.com",         // Chrome、Android、Edge の一部
	".push.services.mozilla.com", // Firefox
	".push.apple.com",            // Safari、iOS
	".notify.windows.com",        // Edge(Windows)
}

func checkEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || len(endpoint) > 2048 || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return nil, ErrEndpoint
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, ErrEndpoint
	}
	host := strings.ToLower(u.Hostname())
	for _, s := range services {
		if s[0] != '.' && host == s || s[0] == '.' && strings.HasSuffix(host, s) && len(host) > len(s) {
			return u, nil
		}
	}
	return nil, ErrEndpoint
}

var blocked = func() (p []netip.Prefix) {
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16",
	} {
		p = append(p, netip.MustParsePrefix(s))
	}
	return p
}()

var global6 = netip.MustParsePrefix("2000::/3")

// publicIP はインターネット上の単一の宛先かを返す。
func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && !global6.Contains(ip) {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// control は名前解決した後、接続する直前の IP を確かめる(DNSの差し替え対策)。
func control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !publicIP(ap.Addr()) {
		return ErrEndpoint
	}
	return nil
}

func newTransport() *http.Transport {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: control}
	// Proxy を使うと接続先の検査が効かないので使わない。
	return &http.Transport{Proxy: nil, DialContext: d.DialContext, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second}
}
