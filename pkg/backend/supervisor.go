package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"go.uber.org/zap"
)

// Tunable restart timing. The defaults are production-friendly; tests in this
// package may override them (or use NewProxyBackendWithConfig) to keep the
// generation transitions fast and deterministic.
var (
	// ProxyRestartInitialBackoff is the delay before the first relaunch after
	// a generation's process exits.
	ProxyRestartInitialBackoff = 100 * time.Millisecond
	// ProxyRestartMaxBackoff caps the exponential backoff used when repeated
	// generation starts fail.
	ProxyRestartMaxBackoff = 2 * time.Second
	// ProxyRequestWaitTimeout bounds how long a request arriving inside the
	// restart window waits for the next generation to become ready before the
	// supervisor answers with an explicit retryable 503.
	ProxyRequestWaitTimeout = 5 * time.Second
)

// Failure codes returned by the stable supervisor handler. They are part of
// the observable contract across restarts: every failure response carries a
// machine-readable code and "retryable": true where a new generation may serve
// the request after a retry.
const (
	RestartCodeRestarting     = "backend_restarting"
	RestartCodeGenerationLost = "backend_generation_lost"
	RestartCodeEmptyResponse  = "backend_empty_response"
)

// RestartConfig tunes the supervised lifecycle of a stdio backend. Zero
// fields fall back to the package-level ProxyRestart* variables.
type RestartConfig struct {
	InitialBackoff     time.Duration
	MaxBackoff         time.Duration
	BackoffMultiplier  float64
	RequestWaitTimeout time.Duration
}

func (c RestartConfig) withDefaults() RestartConfig {
	if c.InitialBackoff <= 0 {
		c.InitialBackoff = ProxyRestartInitialBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = ProxyRestartMaxBackoff
	}
	if c.BackoffMultiplier <= 0 {
		c.BackoffMultiplier = 2
	}
	if c.RequestWaitTimeout <= 0 {
		c.RequestWaitTimeout = ProxyRequestWaitTimeout
	}
	if c.MaxBackoff < c.InitialBackoff {
		c.MaxBackoff = c.InitialBackoff
	}
	return c
}

// generation is one live backend epoch: one child process, one MCP client and
// one HTTP bridge handler. A generation is immutable in its routing role once
// published; the supervisor atomically swaps the current generation pointer
// when an epoch ends and a replacement becomes ready.
type generation struct {
	id      uint64
	cmdArgs []string

	cmdExec *exec.Cmd

	ctx    context.Context
	cancel context.CancelFunc

	handler http.Handler
	client  *client.Client

	// dead is closed by the process exit watcher once exec.Cmd.Wait returns.
	dead    chan struct{}
	waitErr error

	teardownOnce sync.Once
	closeHook    func() // test seam: invoked after the client is closed
}

func (g *generation) isDead() bool {
	select {
	case <-g.dead:
		return true
	default:
		return false
	}
}

// generationStarter creates and readies a single generation. The production
// implementation launches the configured stdio command and runs setupProxy;
// tests inject a fake starter to exercise epoch swaps without real processes.
type generationStarter func(ctx context.Context, logger *zap.Logger, cmdArgs []string) (*generation, error)

// ProxyBackend supervises a stdio MCP backend across process exits.
//
// The value returned by Run is the *ProxyBackend itself, which is a stable
// http.Handler: pkg/proxy keeps forwarding to that one handler for the whole
// lifetime of the proxy, while the supervisor atomically routes each request
// to the currently ready generation. When the child exits, the dying
// generation's context is canceled and its MCP client is closed; in-flight
// requests bound to that generation fail explicitly instead of hanging, and
// requests arriving during the restart window either wait briefly for the new
// generation or receive a retryable 503.
type ProxyBackend struct {
	logger *zap.Logger
	cmd    []string
	cfg    RestartConfig

	startGenerationFn generationStarter

	started   atomic.Bool
	closed    atomic.Bool
	closeOnce sync.Once

	rootCtx    context.Context
	rootCancel context.CancelFunc

	// loopDone is closed when the supervision loop has fully stopped.
	loopDone chan struct{}
	loopWg   sync.WaitGroup

	// Startup handoff for Run: the first successful generation or the first
	// start failure. Both channels are buffered so the loop never blocks.
	firstReady chan *generation
	firstErr   chan error

	// current is the atomically published ready generation (nil while the
	// supervisor is in the restart window or stopped).
	current atomic.Pointer[generation]

	// readyBroadcast is closed (and replaced) whenever the current generation
	// pointer changes, waking requests waiting for recovery.
	readyMu        sync.Mutex
	readyBroadcast chan struct{}

	// Observability counters.
	startCount   atomic.Uint64 // successful generations (first start + restarts)
	restartCount atomic.Uint64 // restart cycles entered after a runtime exit

	// Closed generations are retained (bounded) so callers and tests can
	// verify the old client was closed and is no longer referenced.
	historyMu sync.Mutex
	history   []*generation
}

// NewProxyBackend creates a supervised stdio backend launched with cmd as the
// original argv (cmd[0] is the executable). The same argv is used for every
// automatic relaunch.
func NewProxyBackend(logger *zap.Logger, cmd []string) Backend {
	return NewProxyBackendWithConfig(logger, cmd, RestartConfig{})
}

// NewProxyBackendWithConfig is like NewProxyBackend but allows tuning the
// restart timing. The returned concrete type also implements http.Handler.
func NewProxyBackendWithConfig(logger *zap.Logger, cmd []string, cfg RestartConfig) *ProxyBackend {
	if logger == nil {
		logger = zap.NewNop()
	}
	p := &ProxyBackend{
		logger:         logger,
		cmd:            append([]string(nil), cmd...),
		cfg:            cfg.withDefaults(),
		loopDone:       make(chan struct{}),
		firstReady:     make(chan *generation, 1),
		firstErr:       make(chan error, 1),
		readyBroadcast: make(chan struct{}),
	}
	p.startGenerationFn = p.startStdioGeneration
	return p
}

// newProxyBackendWithStarter is a test-only constructor that injects a
// generation factory (used by deterministic epoch/concurrency unit tests).
func newProxyBackendWithStarter(logger *zap.Logger, cfg RestartConfig, starter generationStarter) *ProxyBackend {
	p := NewProxyBackendWithConfig(logger, []string{"fake-backend"}, cfg)
	p.startGenerationFn = starter
	return p
}

// Run launches the first generation and returns the stable dispatcher
// handler. If the initial launch/initialization fails, Run returns the error
// and the supervisor does not enter the restart loop (preserving the
// one-shot startup contract used by the CLI wiring). After the first
// generation is ready, exits of later generations trigger automatic relaunch
// with the original argv until ctx is canceled or Close is called.
func (p *ProxyBackend) Run(ctx context.Context) (http.Handler, error) {
	if !p.started.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("proxy backend is already running")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.rootCtx, p.rootCancel = context.WithCancel(ctx)

	p.loopWg.Add(1)
	go p.supervise()

	select {
	case gen := <-p.firstReady:
		p.logger.Info("proxy backend started",
			zap.Uint64("generation", gen.id),
			zap.Strings("command", gen.cmdArgs),
		)
		return p, nil
	case err := <-p.firstErr:
		// The loop has already exited; make sure resources are released.
		p.Close()
		return nil, err
	case <-ctx.Done():
		p.Close()
		return nil, ctx.Err()
	}
}

// Wait blocks until the supervisor has stopped (context cancellation or
// Close). Transient backend exits are handled internally and do not cause Wait
// to return, so the surrounding proxy keeps serving across restarts.
func (p *ProxyBackend) Wait() error {
	<-p.loopDone
	return nil
}

// Close stops the supervision loop and tears down the current generation. It
// is safe to call multiple times and concurrently with ServeHTTP.
func (p *ProxyBackend) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		if p.rootCancel != nil {
			p.rootCancel()
		}
	})
	<-p.loopDone
	return nil
}

// Generation returns the epoch number of the latest successfully started
// generation (1 for the initial process, incremented on each relaunch).
func (p *ProxyBackend) Generation() uint64 {
	return p.startCount.Load()
}

// CurrentGeneration returns the epoch of the generation currently accepting
// requests, or 0 while the supervisor is inside the restart window (no ready
// generation published) or stopped.
func (p *ProxyBackend) CurrentGeneration() uint64 {
	if g := p.current.Load(); g != nil {
		return g.id
	}
	return 0
}

// RestartCount returns how many automatic restart cycles have been entered
// after a running generation exited.
func (p *ProxyBackend) RestartCount() uint64 {
	return p.restartCount.Load()
}

// WaitReady blocks until a ready generation is published or ctx is done. It
// is intended for tests and health checks.
func (p *ProxyBackend) WaitReady(ctx context.Context) bool {
	if p.current.Load() != nil {
		return true
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return p.current.Load() != nil
		case <-ticker.C:
			if p.current.Load() != nil {
				return true
			}
		}
	}
}

// ClosedGenerations returns copies of the generations that were torn down
// (most recent last, bounded history). White-box tests use it to assert old
// clients were closed and are no longer routed to.
func (p *ProxyBackend) ClosedGenerations() []*generation {
	p.historyMu.Lock()
	defer p.historyMu.Unlock()
	out := make([]*generation, len(p.history))
	copy(out, p.history)
	return out
}

func (p *ProxyBackend) publish(gen *generation) {
	p.current.Store(gen)
	p.readyMu.Lock()
	close(p.readyBroadcast)
	p.readyBroadcast = make(chan struct{})
	p.readyMu.Unlock()
}

func (p *ProxyBackend) rememberClosed(gen *generation) {
	p.historyMu.Lock()
	p.history = append(p.history, gen)
	if len(p.history) > 16 {
		p.history = p.history[len(p.history)-16:]
	}
	p.historyMu.Unlock()
}

func (p *ProxyBackend) supervise() {
	defer p.loopWg.Done()
	defer close(p.loopDone)

	startFailures := 0
	for attempt := 0; ; attempt++ {
		if p.rootCtx.Err() != nil {
			return
		}

		gen, err := p.startGenerationFn(p.rootCtx, p.logger, p.cmd)
		if err != nil {
			if attempt == 0 {
				p.firstErr <- fmt.Errorf("failed to start proxy backend %v: %w", p.cmd, err)
				return
			}
			startFailures++
			p.logger.Error("proxy backend generation failed to start; retrying",
				zap.Error(err),
				zap.Int("consecutive_failures", startFailures),
				zap.Strings("command", p.cmd),
			)
			if !p.sleep(p.backoffDelay(startFailures)) {
				return
			}
			continue
		}
		startFailures = 0
		p.startCount.Add(1)
		gen.id = p.startCount.Load()
		if gen.cmdArgs == nil {
			gen.cmdArgs = append([]string(nil), p.cmd...)
		}

		p.publish(gen)
		if attempt == 0 {
			p.firstReady <- gen
		} else {
			p.logger.Info("proxy backend restarted with original launch parameters",
				zap.Uint64("generation", gen.id),
				zap.Uint64("restart_count", p.restartCount.Load()),
				zap.Strings("command", gen.cmdArgs),
			)
		}

		// The generation stays current until its process exits or the
		// supervisor is shut down.
		select {
		case <-gen.dead:
			p.logger.Warn("proxy backend process exited; scheduling relaunch",
				zap.Uint64("generation", gen.id),
				zap.Error(gen.waitErr),
			)
		case <-p.rootCtx.Done():
			p.teardownGeneration(gen)
			return
		}

		// The epoch ended. Detach its request context and close its client so
		// no new request can reuse the dead MCP client and no in-flight call
		// can hang on the old transport.
		p.teardownGeneration(gen)
		p.rememberClosed(gen)

		if p.rootCtx.Err() != nil || p.closed.Load() {
			return
		}

		p.restartCount.Add(1)
		// Publish nil explicitly so ServeHTTP enters the restart-window path
		// and broadcasts to waiters.
		p.publish(nil)

		if !p.sleep(p.cfg.InitialBackoff) {
			return
		}
	}
}

func (p *ProxyBackend) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-p.rootCtx.Done():
		return false
	}
}

func (p *ProxyBackend) backoffDelay(consecutiveFailures int) time.Duration {
	d := p.cfg.InitialBackoff
	for i := 0; i < consecutiveFailures; i++ {
		d = time.Duration(float64(d) * p.cfg.BackoffMultiplier)
		if d >= p.cfg.MaxBackoff || d <= 0 {
			return p.cfg.MaxBackoff
		}
	}
	if d > p.cfg.MaxBackoff {
		return p.cfg.MaxBackoff
	}
	return d
}

func (p *ProxyBackend) teardownGeneration(gen *generation) {
	gen.teardownOnce.Do(func() {
		// Canceling the generation context unblocks any request bound to this
		// epoch (and, for the real exec command, terminates a still-running
		// child via exec.CommandContext).
		gen.cancel()
		if gen.client != nil {
			if err := gen.client.Close(); err != nil {
				p.logger.Debug("closing old backend MCP client", zap.Error(err))
			}
		}
		if gen.closeHook != nil {
			gen.closeHook()
		}
	})
}

// startStdioGeneration launches cmdArgs as a child process, wires its stdio
// pipes to an mcp-go IO transport and runs the bridge setup (initialize +
// tool/prompt/resource discovery). The returned generation is ready to serve.
func (p *ProxyBackend) startStdioGeneration(ctx context.Context, logger *zap.Logger, cmdArgs []string) (*generation, error) {
	if len(cmdArgs) == 0 {
		return nil, errors.New("empty backend command")
	}

	genCtx, genCancel := context.WithCancel(ctx)
	execCmd := exec.CommandContext(genCtx, cmdArgs[0], cmdArgs[1:]...)

	stdout, err := execCmd.StdoutPipe()
	if err != nil {
		genCancel()
		return nil, fmt.Errorf("failed to get stdout pipe: %w", err)
	}
	stdin, err := execCmd.StdinPipe()
	if err != nil {
		genCancel()
		return nil, fmt.Errorf("failed to get stdin pipe: %w", err)
	}
	// Child diagnostics inherit the proxy's stderr directly. The IO transport
	// receives a NopCloser around os.Stderr: transport.Close closes its
	// logging reader, and we must not close the process-wide stderr.
	execCmd.Stderr = os.Stderr

	if err := execCmd.Start(); err != nil {
		genCancel()
		return nil, fmt.Errorf("failed to start exec command: %w", err)
	}

	gen := &generation{
		cmdArgs: append([]string(nil), cmdArgs...),
		cmdExec: execCmd,
		ctx:     genCtx,
		cancel:  genCancel,
		dead:    make(chan struct{}),
	}

	// Single owner of execCmd.Wait; closing dead is the authoritative exit
	// signal for the supervision loop.
	go func() {
		gen.waitErr = execCmd.Wait()
		close(gen.dead)
	}()

	tr := transport.NewIO(stdout, stdin, io.NopCloser(os.Stderr))
	transport.WithCommandLogger(&zapLogger{logger})(tr)

	c, handler, err := setupProxy(genCtx, logger, tr)
	if err != nil {
		// setupProxy closes the client on its internal failures; make sure the
		// child is canceled and reaped before reporting the start failure.
		if c != nil {
			_ = c.Close()
		}
		genCancel()
		select {
		case <-gen.dead:
		case <-time.After(2 * time.Second):
		}
		return nil, err
	}

	gen.client = c
	gen.handler = handler
	return gen, nil
}

// ServeHTTP is the stable forwarding entry point used by pkg/proxy. Every
// request is bound to the generation it is dispatched to: if that epoch dies
// while the request is in flight, its context is canceled and the response
// guard guarantees an explicit failure instead of an empty/hanging reply.
func (p *ProxyBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	gen := p.current.Load()
	if gen == nil {
		gen = p.awaitGeneration(r.Context())
		if gen == nil {
			writeBackendError(w, http.StatusServiceUnavailable, RestartCodeRestarting,
				"backend is restarting; please retry the request", true, "1")
			return
		}
	}
	p.serveGeneration(gen, w, r)
}

// awaitGeneration waits (bounded by RequestWaitTimeout and the request
// context) for a ready generation after a restart-window arrival.
func (p *ProxyBackend) awaitGeneration(reqCtx context.Context) *generation {
	if g := p.current.Load(); g != nil {
		return g
	}
	timer := time.NewTimer(p.cfg.RequestWaitTimeout)
	defer timer.Stop()

	for {
		p.readyMu.Lock()
		broadcast := p.readyBroadcast
		p.readyMu.Unlock()

		select {
		case <-broadcast:
			if g := p.current.Load(); g != nil {
				return g
			}
		case <-timer.C:
			return nil
		case <-reqCtx.Done():
			return nil
		case <-p.loopDone:
			return nil
		}
	}
}

func (p *ProxyBackend) serveGeneration(gen *generation, w http.ResponseWriter, r *http.Request) {
	// Derive a request context that is canceled when either the caller goes
	// away or THIS generation is torn down. The bridge passes r.Context() into
	// the MCP tool call, so backend exit unblocks in-flight RPCs.
	reqCtx, cancelReq := context.WithCancel(r.Context())
	defer cancelReq()
	stopBind := context.AfterFunc(gen.ctx, cancelReq)
	defer stopBind()
	r = r.WithContext(reqCtx)

	guard := &responseGuard{ResponseWriter: w}
	gen.handler.ServeHTTP(guard, r)

	if guard.committed {
		return
	}

	// The bridge returned without writing a response. In mcp-go's stateless
	// streamable handler this happens when the request context was canceled
	// (generation death) before the JSON-RPC error could be encoded. Emit an
	// explicit, identifiable failure so the client never receives an empty
	// 200 and never mistakes the outcome for a successful old-generation
	// result.
	if gen.isDead() || reqCtx.Err() != nil {
		writeBackendError(w, http.StatusBadGateway, RestartCodeGenerationLost,
			"the backend process exited while handling this request; please retry",
			true, "")
		return
	}
	writeBackendError(w, http.StatusInternalServerError, RestartCodeEmptyResponse,
		"backend handler returned an empty response", true, "")
}

// responseGuard tracks whether the inner handler committed a response and
// forwards optional interface capabilities (flushing/hijacking) so streaming
// responses keep working.
type responseGuard struct {
	http.ResponseWriter
	committed bool
}

func (g *responseGuard) WriteHeader(code int) {
	g.committed = true
	g.ResponseWriter.WriteHeader(code)
}

func (g *responseGuard) Write(b []byte) (int, error) {
	g.committed = true
	return g.ResponseWriter.Write(b)
}

func (g *responseGuard) Flush() {
	g.committed = true
	if flusher, ok := g.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (g *responseGuard) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := g.ResponseWriter.(http.Hijacker); ok {
		g.committed = true
		return hijacker.Hijack()
	}
	return nil, nil, errors.New("response writer does not support hijacking")
}

// writeBackendError writes a JSON error envelope used for all supervisor-level
// failures. The envelope is stable across restart generations and never echoes
// upstream data.
func writeBackendError(w http.ResponseWriter, status int, code, message string, retryable bool, retryAfter string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":     message,
		"code":      code,
		"retryable": retryable,
	})
}
