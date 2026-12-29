package app

import (
	"io"
	"log"
	"net/http"
	"sync"

	"orcaport/internal/remote"
)

// phone はスマホの入口。設定で有効な間だけ開く。
type phone struct {
	a *App

	mu      sync.Mutex
	srv     *http.Server
	problem string
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// serverLog は HTTP サーバーの記録。元の文は要求の内容を含みうるので書かない。
func serverLog(out *log.Logger) *log.Logger {
	return log.New(writerFunc(func(p []byte) (int, error) {
		out.Print("HTTPの処理で問題が起きました")
		return len(p), nil
	}), "", 0)
}

var _ io.Writer = writerFunc(nil)

// set は入口を開閉する。閉じると接続中のものも切る。
func (p *phone) set(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !on {
		p.problem = ""
		if p.srv != nil {
			p.srv.Close()
			p.srv = nil
			p.a.log.Print("スマホの入口を閉じました")
		}
		return
	}
	if p.srv != nil {
		return
	}
	fail := func(msg string) {
		p.problem = msg
		p.a.log.Print(msg)
	}
	if p.a.auth == nil {
		fail("鍵の保存先が使えないため、スマホの入口は開けません")
		return
	}
	o := remote.Options{Auth: p.a.auth, AdminAPI: p.a.admin, UI: p.a.admin}
	if p.a.push != nil {
		o.Push = p.a.push.Handler()
	}
	h, err := remote.New(o)
	if err != nil {
		fail("スマホの入口を作れません: " + err.Error())
		return
	}
	l, err := remote.Listen(p.a.cfg.RemotePort)
	if err != nil {
		fail("スマホの入口のポートを開けません: " + err.Error())
		return
	}
	p.srv, p.problem = remote.Server(h), ""
	p.srv.ErrorLog = serverLog(p.a.log)
	go p.srv.Serve(l)
	p.a.log.Printf("スマホの入口を開きました: http://%s (中継専用)", l.Addr())
}

func (p *phone) status() (listening bool, problem string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.srv != nil, p.problem
}
