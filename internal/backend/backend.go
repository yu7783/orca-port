package backend

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"orcaport/internal/core"
	"orcaport/internal/sched"
)

const (
	maxFailures  = 3
	maxPortTries = 5
	pollEvery    = 50 * time.Millisecond
)

var (
	errPortTaken = errors.New("ポートを他のプロセスが使っています")
	errStopped   = errors.New("読み込み中に停止しました")
)

// process は起動した llama-server。Kill は Wait が返る前にだけ呼ぶ。
type process interface {
	Pid() int
	Kill()
	Wait() string // 終了の仕方
	Release()
}

// instance は1回の起動。
type instance struct {
	port int
	pid  int
	key  string        // この回だけの鍵。ログや状態に出さない
	done chan struct{} // 終了し、出力を読み終えたら閉じる
	exit string        // done の後に読む
	tail tail

	mu     sync.Mutex
	proc   process
	exited bool
}

func (in *instance) kill() {
	in.mu.Lock()
	defer in.mu.Unlock()
	if !in.exited {
		in.proc.Kill()
	}
}

func (in *instance) stop() {
	in.kill()
	<-in.done
}

func (in *instance) dead() bool {
	select {
	case <-in.done:
		return true
	default:
		return false
	}
}

type loadOp struct {
	cancel context.CancelFunc
	done   chan struct{}
	took   time.Duration
	err    error
}

type model struct {
	cfg  ModelConfig
	size int64
	log  *logFile

	// 以下は Backend.mu で守る。
	inst        *instance // ready の間だけ
	loading     *loadOp
	unloading   chan struct{}
	failures    []time.Time
	failedUntil time.Time
	lastErr     string
}

// Backend は core.Backend の実装。
type Backend struct {
	cfg       Config
	ctx       context.Context
	cancel    context.CancelFunc
	transport *http.Transport
	events    chan core.Event
	wg        sync.WaitGroup // 読み込みと出力の監視

	mu     sync.Mutex
	models map[string]*model
	order  []*model
	ports  map[int]bool // 自分の子に割り当て中
	closed bool
	closeW chan struct{}

	afterPick func(port int) // テストでポートの競合を起こす
}

var _ core.Backend = (*Backend)(nil)

// New は設定を検証してエンジンを作る。プロセスは Load まで起動しない。
func New(cfg Config) (core.Backend, error) {
	b, err := newBackend(cfg)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func newBackend(cfg Config) (*Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	def := func(d *Duration, v time.Duration) {
		if *d == 0 {
			*d = Duration(v)
		}
	}
	def(&cfg.StartTimeout, 5*time.Minute)
	def(&cfg.FailWindow, 5*time.Minute)
	def(&cfg.FailCooldown, 5*time.Minute)
	if cfg.LogMaxBytes == 0 {
		cfg.LogMaxBytes = 10 << 20
	}
	var err error
	if cfg.ServerPath, err = filepath.Abs(cfg.ServerPath); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.LogDir, 0o700); err != nil {
		return nil, fmt.Errorf("ログの置き場所を作れません: %w", err)
	}
	b := &Backend{
		cfg:    cfg,
		events: make(chan core.Event, 64),
		models: map[string]*model{},
		ports:  map[int]bool{},
		closeW: make(chan struct{}),
		// Proxy を使わず、全体の時間制限も付けない。
		transport: &http.Transport{
			DialContext:        (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			DisableCompression: true,
			IdleConnTimeout:    30 * time.Second,
		},
	}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	for _, mc := range cfg.Models {
		st, err := os.Stat(mc.Path)
		if err != nil {
			return nil, fmt.Errorf("モデル %q を開けません: %w", mc.Name, err)
		}
		mc.ExtraArgs = slices.Clone(mc.ExtraArgs)
		mc.Spec.Name, mc.Spec.Slots = mc.Name, mc.Slots
		m := &model{cfg: mc, size: st.Size(),
			log: &logFile{path: filepath.Join(cfg.LogDir, logName(mc.Name)), max: cfg.LogMaxBytes}}
		b.models[mc.Name] = m
		b.order = append(b.order, m)
	}
	return b, nil
}

func (b *Backend) Models() []core.ModelInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]core.ModelInfo, 0, len(b.order))
	for _, m := range b.order {
		st := core.ModelIdle
		switch {
		case m.loading != nil:
			st = core.ModelLoading
		case m.inst != nil && !m.inst.dead():
			st = core.ModelReady
		case time.Now().Before(m.failedUntil):
			st = core.ModelFailed
		}
		out = append(out, core.ModelInfo{Spec: m.cfg.Spec, Path: m.cfg.Path, SizeBytes: m.size,
			CtxSize: m.cfg.CtxSize, State: st, LastError: m.lastErr})
	}
	return out
}

func (b *Backend) Events() <-chan core.Event { return b.events }

// emit は mu を持って呼ぶ。受け手が遅ければ古いものから捨てる。
func (b *Backend) emit(e core.Event) {
	if b.closed {
		return
	}
	for {
		select {
		case b.events <- e:
			return
		default:
		}
		select {
		case <-b.events:
		default:
		}
	}
}

func (b *Backend) lookup(name string) (*model, error) {
	if m := b.models[name]; m != nil {
		return m, nil
	}
	return nil, &core.EngineError{Model: name, Reason: fmt.Sprintf("モデル %q は登録されていません", name), Err: sched.ErrModel}
}

// recordFailure は mu を持って呼ぶ。
func (b *Backend) recordFailure(m *model, reason, tail string) {
	now := time.Now()
	m.lastErr = reason
	m.failures = append(m.failures, now)
	m.failures = slices.DeleteFunc(m.failures, func(t time.Time) bool {
		return now.Sub(t) > time.Duration(b.cfg.FailWindow)
	})
	if len(m.failures) >= maxFailures {
		m.failures = nil
		m.failedUntil = now.Add(time.Duration(b.cfg.FailCooldown))
		b.emit(core.Event{Model: m.cfg.Name, Kind: core.EventFailed, Tail: tail,
			Err: fmt.Sprintf("%d回続けて失敗したため、%s の間は再起動しません。%s", maxFailures, time.Duration(b.cfg.FailCooldown), reason)})
	}
}

// reap は落ちた ready の子を片付ける。mu を持って呼ぶ。何度呼んでもよい。
func (b *Backend) reap(m *model) {
	in := m.inst
	if in == nil || !in.dead() {
		return
	}
	m.inst = nil
	reason := "llama-server が予期せず終了しました: " + in.exit
	tail := in.tail.String()
	b.emit(core.Event{Model: m.cfg.Name, Kind: core.EventCrashed, Err: reason, Tail: tail})
	b.recordFailure(m, reason, tail)
}

func (b *Backend) Load(ctx context.Context, name string) (time.Duration, error) {
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return 0, core.ErrClosed
		}
		m, err := b.lookup(name)
		if err != nil {
			b.mu.Unlock()
			return 0, err
		}
		if wait := m.unloading; wait != nil {
			b.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		b.reap(m)
		if m.inst != nil {
			b.mu.Unlock()
			return 0, nil
		}
		op := m.loading
		if op == nil {
			if time.Now().Before(m.failedUntil) {
				err := &core.EngineError{Model: name, Reason: fmt.Sprintf(
					"続けて失敗したため再起動を止めています(あと約%s)。直前の理由: %s",
					time.Until(m.failedUntil).Round(time.Second), m.lastErr)}
				b.mu.Unlock()
				return 0, err
			}
			// 待つ側の1人が取り消しても他の人の読み込みは続けるので、ctx は引き継がない。
			opCtx, cancel := context.WithTimeout(b.ctx, time.Duration(b.cfg.StartTimeout))
			op = &loadOp{cancel: cancel, done: make(chan struct{})}
			m.loading = op
			b.wg.Add(1)
			go b.load(opCtx, m, op)
		}
		b.mu.Unlock()
		select {
		case <-op.done:
			return op.took, op.err
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (b *Backend) load(ctx context.Context, m *model, op *loadOp) {
	defer b.wg.Done()
	defer op.cancel()
	start := time.Now()
	in, err := b.launch(ctx, m)

	// Unload や Close が取り消した場合は失敗に数えない。
	stopped := errors.Is(ctx.Err(), context.Canceled)
	if stopped && in != nil {
		in.stop() // 終了処理が mu を取るので、mu の外で待つ
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if stopped {
		err = &core.EngineError{Model: m.cfg.Name, Reason: errStopped.Error(), Err: errStopped}
	} else if err != nil {
		var ee *core.EngineError
		errors.As(err, &ee)
		b.recordFailure(m, ee.Reason, ee.Tail)
	} else {
		m.inst, m.lastErr, m.failedUntil = in, "", time.Time{}
		op.took = time.Since(start)
	}
	op.err = err
	m.loading = nil
	close(op.done)
}

// launch は起動して /health を待つ。失敗は *core.EngineError。
func (b *Backend) launch(ctx context.Context, m *model) (*instance, error) {
	fail := func(reason, tail string, err error) error {
		return &core.EngineError{Model: m.cfg.Name, Reason: reason, Tail: tail, Err: err}
	}
	tried := map[int]bool{}
	for range maxPortTries {
		port, err := b.pickPort(tried)
		if err != nil {
			return nil, fail(err.Error(), "", err)
		}
		tried[port] = true
		if b.afterPick != nil {
			b.afterPick(port)
		}
		in, err := b.spawn(m, port)
		if err != nil {
			b.releasePort(port)
			return nil, fail("llama-server を起動できません: "+err.Error(), "", err)
		}
		err = b.waitHealthy(ctx, in)
		if err == nil {
			return in, nil
		}
		in.stop()
		switch {
		case errors.Is(err, errPortTaken):
			continue
		case errors.Is(err, context.DeadlineExceeded):
			return nil, fail(fmt.Sprintf("llama-server が %s 以内に使える状態になりませんでした", time.Duration(b.cfg.StartTimeout)), in.tail.String(), err)
		case errors.Is(err, context.Canceled):
			return nil, fail(errStopped.Error(), "", errStopped)
		default:
			return nil, fail(err.Error(), in.tail.String(), err)
		}
	}
	return nil, fail("空いているポートで起動できませんでした: "+errPortTaken.Error(), "", errPortTaken)
}

func (b *Backend) pickPort(tried map[int]bool) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := b.cfg.PortMax - b.cfg.PortMin + 1
	off := rand.IntN(n)
	for i := range n {
		p := b.cfg.PortMin + (off+i)%n
		if b.ports[p] || tried[p] {
			continue
		}
		if owners, ok := portOwners(p); ok && len(owners) > 0 {
			continue
		}
		l, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			continue
		}
		l.Close()
		b.ports[p] = true
		return p, nil
	}
	return 0, fmt.Errorf("ポート %d〜%d に空きがありません", b.cfg.PortMin, b.cfg.PortMax)
}

func (b *Backend) releasePort(p int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.ports, p)
}

func serverArgs(m ModelConfig, port int) []string {
	args := []string{
		"--host", "127.0.0.1", "--port", strconv.Itoa(port), "-m", m.Path,
		// 付けないと、応答の model にこのPCのファイルの場所が入ってアプリに渡る。
		"--alias", m.Name,
		// -c は全スロットの合計。共有KVを切ると各スロットに均等に分かれる。
		"-c", strconv.Itoa(m.CtxSize * m.Slots), "-np", strconv.Itoa(m.Slots), "--no-kv-unified",
		"--no-ui", "--no-slots", "--offline", "--log-colors", "off",
	}
	if m.GPULayers != nil {
		args = append(args, "-ngl", strconv.Itoa(*m.GPULayers))
	}
	return append(args, m.ExtraArgs...)
}

// serverEnv は環境変数でログの詳しさや待受が変わらないように LLAMA_* を除き、鍵を足す。
//
// llama-server は既定で誰からの呼び出しも、どのウェブページからの呼び出しも受け付ける。
// 順番待ちや停止条件を迂回されないよう、本体だけが知る鍵を求めさせる。引数は他の
// プロセスから見えるため環境変数で渡す。知らない環境変数は無視されるので、古い版でも動く。
func serverEnv(key string) []string {
	env := slices.DeleteFunc(os.Environ(), func(e string) bool {
		return strings.HasPrefix(strings.ToUpper(e), "LLAMA_")
	})
	return append(env, "LLAMA_API_KEY="+key, "LLAMA_ARG_CORS_ORIGINS=localhost")
}

func (b *Backend) spawn(m *model, port int) (*instance, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	args := serverArgs(m.cfg, port)
	fmt.Fprintf(m.log, "--- %s 起動 (port %d) ---\n", time.Now().Format(time.RFC3339), port)
	key := crand.Text()
	proc, err := startProcess(b.cfg.ServerPath, args, serverEnv(key), w)
	w.Close()
	if err != nil {
		r.Close()
		return nil, err
	}
	in := &instance{port: port, pid: proc.Pid(), key: key, proc: proc, done: make(chan struct{})}

	copied := make(chan struct{})
	go func() {
		defer close(copied)
		io.Copy(io.MultiWriter(&in.tail, m.log), r)
	}()
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		exit := proc.Wait()
		// 孫プロセスが出力を握ったままでも待ち続けないようにする。
		in.mu.Lock()
		proc.Kill()
		in.exited = true
		in.mu.Unlock()
		select {
		case <-copied:
		case <-time.After(2 * time.Second):
		}
		r.Close()
		<-copied
		proc.Release()
		b.releasePort(port)
		in.exit = exit
		close(in.done)

		b.mu.Lock()
		defer b.mu.Unlock()
		if m.inst == in {
			b.reap(m)
		}
	}()
	return in, nil
}

// foreign は自分の子以外がそのポートで待ち受けているか。
func foreign(port, pid int) bool {
	owners, ok := portOwners(port)
	return ok && slices.ContainsFunc(owners, func(o int) bool { return o != pid })
}

func mine(port, pid int) bool {
	owners, ok := portOwners(port)
	return !ok || slices.Contains(owners, pid)
}

func (b *Backend) waitHealthy(ctx context.Context, in *instance) error {
	url := "http://127.0.0.1:" + strconv.Itoa(in.port) + "/health"
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if foreign(in.port, in.pid) {
			return errPortTaken
		}
		if in.dead() {
			return fmt.Errorf("llama-server が起動中に終了しました: %s", in.exit)
		}
		hctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(hctx, http.MethodGet, url, nil)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", "Bearer "+in.key)
		res, err := b.transport.RoundTrip(req)
		ok := err == nil && res.StatusCode == http.StatusOK
		if err == nil {
			res.Body.Close()
		}
		cancel()
		// 応答したのが自分の子であることを確かめる。
		if ok && !in.dead() && mine(in.port, in.pid) && !foreign(in.port, in.pid) {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-in.done:
		case <-time.After(pollEvery):
		}
	}
}

func (b *Backend) Unload(ctx context.Context, name string) error {
	b.mu.Lock()
	m, err := b.lookup(name)
	if err != nil {
		b.mu.Unlock()
		return err
	}
	var done chan struct{}
	if b.closed {
		done = b.closeW // Close が全部止める
	} else {
		done = b.unload(m)
	}
	b.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unload は mu を持って呼ぶ。返すチャネルは停止を見届けたら閉じる。
func (b *Backend) unload(m *model) chan struct{} {
	if m.unloading != nil {
		return m.unloading
	}
	b.reap(m)
	done := make(chan struct{})
	m.unloading = done
	op := m.loading
	if op != nil {
		op.cancel()
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		if op != nil {
			<-op.done
		}
		b.mu.Lock()
		in := m.inst
		m.inst = nil // 先に外すことで、終了を予期しないものと扱わない
		b.mu.Unlock()
		if in != nil {
			in.stop()
		}
		b.mu.Lock()
		m.unloading = nil
		b.mu.Unlock()
		close(done)
	}()
	return done
}

// 接続ごとの意味しか持たないヘッダーは中継しない。
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length", "Expect", "Host"}

func (b *Backend) Do(ctx context.Context, name, path string, header http.Header, body []byte) (*http.Response, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, core.ErrClosed
	}
	m, err := b.lookup(name)
	if err != nil {
		b.mu.Unlock()
		return nil, err
	}
	b.reap(m)
	in, lastErr := m.inst, m.lastErr
	b.mu.Unlock()
	if in == nil {
		reason := fmt.Sprintf("モデル %q は読み込まれていません", name)
		if lastErr != "" {
			reason += "。直前の理由: " + lastErr
		}
		return nil, &core.EngineError{Model: name, Reason: reason}
	}
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("パスは / で始めてください: %q", path)
	}
	method := http.MethodPost
	var rd io.Reader
	if body == nil {
		method = http.MethodGet
	} else {
		rd = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1:"+strconv.Itoa(in.port)+path, rd)
	if err != nil {
		return nil, err
	}
	if header != nil {
		req.Header = header.Clone()
		for _, h := range hopHeaders {
			req.Header.Del(h)
		}
	}
	// 利用側の鍵は渡さず、必ずこちらの鍵にする
	for _, h := range []string{"X-Api-Key", "Origin", "Cookie"} {
		req.Header.Del(h)
	}
	req.Header.Set("Authorization", "Bearer "+in.key)
	engineErr := func(reason string, err error) error {
		// 接続が切れるのは、子の終了に気づくより早い。すぐ返すと、やり直しが
		// 終わりかけの子に当たって失敗するので、終了を少し待つ。
		select {
		case <-in.done:
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		return &core.EngineError{Model: name, Reason: reason + ": " + err.Error(), Tail: in.tail.String(), Err: err}
	}
	res, err := b.transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, engineErr("llama-server に接続できません", err)
	}
	res.Body = &relayBody{ReadCloser: res.Body, ctx: ctx, wrap: engineErr}
	return res, nil
}

// relayBody は途中で切れた応答を EngineError にする。内容には触れない。
type relayBody struct {
	io.ReadCloser
	ctx  context.Context
	wrap func(string, error) error
}

func (r *relayBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && err != io.EOF && r.ctx.Err() == nil {
		err = r.wrap("llama-server の応答が途中で切れました", err)
	}
	return n, err
}

func (b *Backend) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		<-b.closeW
		return nil
	}
	b.closed = true
	var stops []chan struct{}
	for _, m := range b.order {
		stops = append(stops, b.unload(m))
	}
	b.mu.Unlock()

	b.cancel()
	for _, c := range stops {
		<-c
	}
	b.wg.Wait()
	b.transport.CloseIdleConnections()
	for _, m := range b.order {
		m.log.Close()
	}
	b.mu.Lock()
	close(b.events) // emit は closed を見るので、以後は送らない
	b.mu.Unlock()
	close(b.closeW)
	return nil
}
