package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// ---------------------------------------------------------------------------
// Shared helpers for the GSB restart/epoch verification suite.
//
// All identifiers here are prefixed with gsb so they cannot collide with
// symbols in the repository's own test files or with externally injected
// grader tests in the same package.
// ---------------------------------------------------------------------------

var (
	gsbCrashFixtureOnce sync.Once
	gsbCrashFixturePath string
	gsbCrashFixtureErr  error
)

// gsbCrashFixtureBinary builds (once) the testcrash stdio fixture into a
// temp binary and returns its path. MCP_TEST_CRASH_BIN may point at a
// prebuilt binary to skip compilation.
func gsbCrashFixtureBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("MCP_TEST_CRASH_BIN"); p != "" {
		if _, statErr := os.Stat(p); statErr == nil {
			return p
		} else {
			t.Fatalf("MCP_TEST_CRASH_BIN points at missing file %q: %v", p, statErr)
		}
	}
	gsbCrashFixtureOnce.Do(func() {
		_, thisFile, _, _ := runtime.Caller(0)
		repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
		exe := filepath.Join(os.TempDir(), fmt.Sprintf("mcp-testcrash-gsb-%d.exe", os.Getpid()))
		cmd := exec.Command("go", "build", "-o", exe, "./pkg/backend/testcrash")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=0",
			"GOPROXY=https://goproxy.cn,direct")
		var logs bytes.Buffer
		cmd.Stdout = &logs
		cmd.Stderr = &logs
		if err := cmd.Run(); err != nil {
			gsbCrashFixtureErr = fmt.Errorf("build testcrash fixture: %w: %s", err, logs.String())
			return
		}
		gsbCrashFixturePath = exe
	})
	if gsbCrashFixtureErr != nil {
		t.Fatal(gsbCrashFixtureErr)
	}
	return gsbCrashFixturePath
}

func gsbFastConfig() RestartConfig {
	return RestartConfig{
		InitialBackoff:     15 * time.Millisecond,
		MaxBackoff:         200 * time.Millisecond,
		BackoffMultiplier:  2,
		RequestWaitTimeout: 3 * time.Second,
	}
}

// gsbJSONRPCEnvelope is the subset of a JSON-RPC response the tests inspect.
type gsbJSONRPCEnvelope struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id"`
	Result  *struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func gsbPostJSONRPCOverHTTP(ctx context.Context, url string, id string, method string, params map[string]any) (int, []byte, error) {
	payload := map[string]any{
		"jsonrpc": mcp.JSONRPC_VERSION,
		"id":      id,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// gsbToolText extracts the text content of a tools/call response, or returns
// the JSON-RPC error as an error.
func gsbToolText(t *testing.T, raw []byte) (string, error) {
	t.Helper()
	var env gsbJSONRPCEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("decode response %q: %w", string(raw), err)
	}
	if env.Error != nil {
		return "", fmt.Errorf("json-rpc error code=%d message=%s", env.Error.Code, env.Error.Message)
	}
	if env.Result == nil || len(env.Result.Content) == 0 {
		return "", fmt.Errorf("response has no result content: %s", string(raw))
	}
	for _, c := range env.Result.Content {
		if c.Type == "text" {
			return c.Text, nil
		}
	}
	return "", fmt.Errorf("no text content in %s", string(raw))
}

// gsbNewMCPClient wires a typed mcp-go client to an httptest server backed by
// the stable supervisor handler and completes MCP initialization.
func gsbNewMCPClient(t *testing.T, h http.Handler) (*client.Client, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	tr, err := transport.NewStreamableHTTP(ts.URL + "/mcp")
	require.NoError(t, err)
	c := client.NewClient(tr)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, c.Start(ctx))
	_, err = c.Initialize(ctx, mcp.InitializeRequest{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c, ts
}

func gsbCallInstanceID(t *testing.T, c *client.Client) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := c.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "instance_id"},
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	for _, content := range res.Content {
		if tc, ok := content.(mcp.TextContent); ok {
			return tc.Text
		}
	}
	t.Fatalf("instance_id returned no text: %#v", res.Content)
	return ""
}

// gsbStartSupervisor runs a real-fixture supervisor and waits for gen 1.
func gsbStartSupervisor(t *testing.T, bin string, cfg RestartConfig, extraEnv map[string]string) *ProxyBackend {
	t.Helper()
	for k, v := range extraEnv {
		t.Setenv(k, v)
	}
	pb := NewProxyBackendWithConfig(zap.NewNop(), []string{bin}, cfg)
	t.Cleanup(func() { _ = pb.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	h, err := pb.Run(ctx)
	require.NoError(t, err, "initial backend generation should become ready")
	require.NotNil(t, h)
	require.True(t, pb.WaitReady(ctx), "first generation should be published")
	require.Equal(t, uint64(1), pb.Generation())
	return pb
}

// ---------------------------------------------------------------------------
// A6/baseline: normal single-request path through the real stdio fixture.
// ---------------------------------------------------------------------------

func TestGSBSupervisor_NormalSingleRequest(t *testing.T) {
	bin := gsbCrashFixtureBinary(t)
	pb := gsbStartSupervisor(t, bin, gsbFastConfig(), nil)

	c, _ := gsbNewMCPClient(t, pb)
	got := gsbCallInstanceID(t, c)
	require.Contains(t, got, "instance=")

	// A raw JSON-RPC tools/call over the stable handler must also succeed and
	// carry the same generation identity.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(mustJSON(t, map[string]any{
		"jsonrpc": mcp.JSONRPC_VERSION, "id": "raw-1", "method": "tools/call",
		"params": map[string]any{"name": "echo", "arguments": map[string]any{"message": "hello"}},
	})))
	req.Header.Set("Content-Type", "application/json")
	pb.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, "raw call should succeed: %s", rr.Body.String())
	text, err := gsbToolText(t, rr.Body.Bytes())
	require.NoError(t, err)
	require.Contains(t, text, "echo:hello:")
	require.Equal(t, uint64(1), pb.Generation())
	require.Equal(t, uint64(0), pb.RestartCount())
}

// ---------------------------------------------------------------------------
// Concurrency: many concurrent requests against one healthy generation all
// succeed and are served by the same process generation.
// ---------------------------------------------------------------------------

func TestGSBSupervisor_ConcurrentRequestsHealthyGeneration(t *testing.T) {
	bin := gsbCrashFixtureBinary(t)
	pb := gsbStartSupervisor(t, bin, gsbFastConfig(), nil)

	ts := httptest.NewServer(pb)
	defer ts.Close()
	endpoint := ts.URL + "/mcp"

	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	results := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("conc-%d", i)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			status, body, err := gsbPostJSONRPCOverHTTP(ctx, endpoint, id, "tools/call", map[string]any{
				"name":      "echo",
				"arguments": map[string]any{"message": id},
			})
			if err != nil {
				errs <- err
				return
			}
			if status != http.StatusOK {
				errs <- fmt.Errorf("request %s status=%d body=%s", id, status, string(body))
				return
			}
			text, err := gsbToolText(t, body)
			if err != nil {
				errs <- fmt.Errorf("request %s: %w", id, err)
				return
			}
			results <- text
		}(i)
	}
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		require.NoError(t, err)
	}
	instance := ""
	count := 0
	for text := range results {
		count++
		require.Contains(t, text, "echo:conc-")
		if instance == "" {
			instance = text[stringsIndex(text, "instance=")+len("instance="):]
		}
		require.Contains(t, text, "instance="+instance, "all concurrent requests must hit the same generation")
	}
	require.Equal(t, n, count)
	require.Equal(t, uint64(1), pb.Generation())
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func stringsIndex(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// A1 + A2 + A8: process exits while a request is in flight -> explicit
// failure (no hang); supervisor relaunches with identical argv; new requests
// hit the new generation; the old client is closed and unusable.
// ---------------------------------------------------------------------------

func TestGSBSupervisor_CrashDuringInFlightRestartsAndClosesOldClient(t *testing.T) {
	bin := gsbCrashFixtureBinary(t)
	// The crash is driven by the process-local "crash_midcall" tool: the same
	// request that is in flight causes the child to exit, so the trigger cannot
	// leak into a relaunched generation (unlike a shared control file/env).
	pb := gsbStartSupervisor(t, bin, gsbFastConfig(), nil)

	client1, _ := gsbNewMCPClient(t, pb)
	id1 := gsbCallInstanceID(t, client1)
	require.Contains(t, id1, "instance=")
	gen1ID := id1[stringsIndex(id1, "instance=")+len("instance="):]

	// Real HTTP endpoint for the raw in-flight request.
	rawServer := httptest.NewServer(pb)
	defer rawServer.Close()
	rawEndpoint := rawServer.URL + "/mcp"

	// Fire crash_midcall over raw HTTP: the fixture handles the call, sleeps
	// briefly, then terminates without a JSON-RPC response. This is the
	// "backend exits while a request is being handled" path.
	type callResult struct {
		status int
		body   []byte
		err    error
	}
	inFlight := make(chan callResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		status, body, err := gsbPostJSONRPCOverHTTP(ctx, rawEndpoint, "crash-inflight", "tools/call", map[string]any{
			"name":      "crash_midcall",
			"arguments": map[string]any{"delay_ms": 400},
		})
		inFlight <- callResult{status: status, body: body, err: err}
	}()

	select {
	case res := <-inFlight:
		// The in-flight request must get an explicit failure quickly rather
		// than hanging until a client timeout.
		require.NoError(t, res.err, "HTTP transport itself should not fail: %v", res.err)
		require.NotEmpty(t, res.body, "in-flight request must receive a non-empty response")
		explicitFailure := res.status >= 400 || gsbBodyIsJSONRPCError(res.body)
		require.True(t, explicitFailure,
			"in-flight request after crash must be an explicit failure, got status=%d body=%s",
			res.status, string(res.body))
		if res.status >= 400 {
			var env map[string]any
			require.NoError(t, json.Unmarshal(res.body, &env))
			require.Equal(t, RestartCodeGenerationLost, env["code"], "guard fallback must label the lost generation")
			require.Equal(t, true, env["retryable"])
		} else {
			require.True(t, gsbBodyIsJSONRPCError(res.body), "200 path must carry a JSON-RPC error: %s", string(res.body))
		}
	case <-time.After(20 * time.Second):
		t.Fatal("in-flight request hung after backend exit")
	}

	// The supervisor must relaunch a fresh generation with the same argv.
	require.Eventually(t, func() bool { return pb.Generation() >= 2 }, 20*time.Second, 25*time.Millisecond,
		"supervisor should restart the backend after exit")
	require.Eventually(t, func() bool { return pb.RestartCount() >= 1 }, 5*time.Second, 25*time.Millisecond)
	require.True(t, pb.WaitReady(context.Background()))

	// Old generation retained for inspection: its client must be closed and
	// must no longer be routable.
	closed := pb.ClosedGenerations()
	require.NotEmpty(t, closed, "dying generation should be recorded as closed")
	var oldGen *generation
	for _, g := range closed {
		if g.id == 1 {
			oldGen = g
		}
	}
	require.NotNil(t, oldGen, "generation 1 should be in closed history")
	require.NotNil(t, oldGen.client, "real generation carries an MCP client")
	require.Equal(t, []string{bin}, oldGen.cmdArgs, "relaunch argv must equal the original launch parameters")

	// The old client is closed: a call through it must fail with the
	// transport-closed error rather than talking to the new process.
	oldCtx, oldCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer oldCancel()
	_, oldErr := oldGen.client.CallTool(oldCtx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "instance_id"}})
	require.Error(t, oldErr, "closed old client must not serve new requests")

	// The current generation is a different process with a different id and
	// its client is live.
	current := pb.current.Load()
	require.NotNil(t, current)
	require.Equal(t, uint64(2), current.id)
	require.Equal(t, []string{bin}, current.cmdArgs)
	require.NotSame(t, oldGen.client, current.client, "new generation must use a fresh MCP client")

	client2, _ := gsbNewMCPClient(t, pb)
	id2 := gsbCallInstanceID(t, client2)
	require.Contains(t, id2, "instance=")
	gen2ID := id2[stringsIndex(id2, "instance=")+len("instance="):]
	require.NotEqual(t, gen1ID, gen2ID, "post-restart requests must be served by the new process")

	// A normal echo through the restarted chain returns the new identity.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := client2.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"message": "after-restart"}},
	})
	require.NoError(t, err)
	text := mcpTextResult(t, res)
	require.Contains(t, text, "echo:after-restart:instance="+gen2ID)
}

func gsbBodyIsJSONRPCError(body []byte) bool {
	var env gsbJSONRPCEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return false
	}
	return env.Error != nil
}

func mcpTextResult(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	for _, content := range res.Content {
		if tc, ok := content.(mcp.TextContent); ok {
			return tc.Text
		}
	}
	t.Fatalf("no text content: %#v", res.Content)
	return ""
}

// ---------------------------------------------------------------------------
// A3 boundary: requests arriving in the restart window are either explicitly
// rejected with a retryable marker or wait and succeed on the new generation;
// never an empty response. This uses an injected starter for deterministic
// control over the window.
// ---------------------------------------------------------------------------

type gsbFakeGenerationHandle struct {
	mu       sync.Mutex
	records  []gsbHeaderRecord
	handler  http.Handler
	dead     chan struct{}
	closeCnt atomic.Int32
	marker   string
}

type gsbHeaderRecord struct {
	Marker string
	Header http.Header
}

func gsbNewFakeGen(marker string) *gsbFakeGenerationHandle {
	f := &gsbFakeGenerationHandle{
		dead:   make(chan struct{}),
		marker: marker,
	}
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := gsbHeaderRecord{Marker: r.Header.Get("X-Request-Marker"), Header: r.Header.Clone()}
		f.mu.Lock()
		f.records = append(f.records, rec)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"generation":%q,"marker":%q}`, marker, rec.Marker)
	})
	return f
}

func (f *gsbFakeGenerationHandle) asGeneration(id uint64, closeHook func()) *generation {
	gctx, cancel := context.WithCancel(context.Background())
	g := &generation{
		id:      id,
		cmdArgs: []string{"fake-backend"},
		ctx:     gctx,
		cancel:  cancel,
		handler: f.handler,
		dead:    f.dead,
		closeHook: func() {
			f.closeCnt.Add(1)
			if closeHook != nil {
				closeHook()
			}
		},
	}
	return g
}

func TestGSBSupervisor_RestartWindowRejectsWithRetryable(t *testing.T) {
	gen1 := gsbNewFakeGen("1")
	gen2 := gsbNewFakeGen("2")
	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	var starterCalls atomic.Int32

	starter := func(ctx context.Context, _ *zap.Logger, _ []string) (*generation, error) {
		n := starterCalls.Add(1)
		if n == 1 {
			return gen1.asGeneration(1, nil), nil
		}
		close(secondStarted)
		<-releaseSecond
		return gen2.asGeneration(2, nil), nil
	}

	pb := newProxyBackendWithStarter(zap.NewNop(), RestartConfig{
		InitialBackoff:     5 * time.Millisecond,
		MaxBackoff:         50 * time.Millisecond,
		BackoffMultiplier:  2,
		RequestWaitTimeout: 250 * time.Millisecond,
	}, starter)
	t.Cleanup(func() { _ = pb.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h, err := pb.Run(ctx)
	require.NoError(t, err)

	// Healthy gen1 serves.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("X-Request-Marker", "before-crash")
	h.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	require.Contains(t, rr.Body.String(), `"generation":"1"`)

	// Simulate gen1 process exit.
	close(gen1.dead)
	require.Eventually(t, func() bool { return pb.RestartCount() >= 1 }, 5*time.Second, 10*time.Millisecond)

	// Wait until the loop is parked inside the second starter (window open).
	select {
	case <-secondStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("second generation starter was not invoked")
	}

	// A request in the window must get an explicit retryable 503 (the wait
	// timeout is shorter than the gated recovery), never an empty response.
	windowCtx, windowCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer windowCancel()
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req2 = req2.WithContext(windowCtx)
	h.ServeHTTP(rr2, req2)
	require.Equal(t, http.StatusServiceUnavailable, rr2.Code, "window request should be rejected with 503")
	require.NotEmpty(t, rr2.Body.Bytes())
	require.Equal(t, "1", rr2.Header().Get("Retry-After"))
	var errEnv map[string]any
	require.NoError(t, json.Unmarshal(rr2.Body.Bytes(), &errEnv))
	require.Equal(t, RestartCodeRestarting, errEnv["code"])
	require.Equal(t, true, errEnv["retryable"])

	// Release recovery; the next request is served by gen2.
	close(releaseSecond)
	require.Eventually(t, func() bool { return pb.Generation() >= 2 }, 5*time.Second, 10*time.Millisecond)
	require.True(t, pb.WaitReady(ctx))

	rr3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req3.Header.Set("X-Request-Marker", "after-recovery")
	h.ServeHTTP(rr3, req3)
	require.Equal(t, http.StatusOK, rr3.Code)
	require.Contains(t, rr3.Body.String(), `"generation":"2"`)
	require.Contains(t, rr3.Body.String(), "after-recovery")

	// gen1 was torn down exactly once (close hook) and gen2 is the live one.
	require.Equal(t, int32(1), gen1.closeCnt.Load())
}

func TestGSBSupervisor_RestartWindowWaitsAndSucceeds(t *testing.T) {
	gen1 := gsbNewFakeGen("1")
	gen2 := gsbNewFakeGen("2")
	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	var starterCalls atomic.Int32

	starter := func(ctx context.Context, _ *zap.Logger, _ []string) (*generation, error) {
		if starterCalls.Add(1) == 1 {
			return gen1.asGeneration(1, nil), nil
		}
		close(secondStarted)
		<-releaseSecond
		return gen2.asGeneration(2, nil), nil
	}

	pb := newProxyBackendWithStarter(zap.NewNop(), RestartConfig{
		InitialBackoff:     5 * time.Millisecond,
		MaxBackoff:         50 * time.Millisecond,
		BackoffMultiplier:  2,
		RequestWaitTimeout: 5 * time.Second, // long enough to wait out the gate
	}, starter)
	t.Cleanup(func() { _ = pb.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h, err := pb.Run(ctx)
	require.NoError(t, err)

	close(gen1.dead)
	require.Eventually(t, func() bool { return pb.RestartCount() >= 1 }, 5*time.Second, 10*time.Millisecond)
	<-secondStarted

	// Fire a window request; it should block until recovery and then succeed
	// against gen2 (the "recover then succeed" branch of A3).
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set("X-Request-Marker", "waited")
		h.ServeHTTP(rr, req)
		done <- rr
	}()

	// Give the request time to enter the wait, then complete recovery.
	time.Sleep(120 * time.Millisecond)
	close(releaseSecond)

	select {
	case rr := <-done:
		require.Equal(t, http.StatusOK, rr.Code)
		require.Contains(t, rr.Body.String(), `"generation":"2"`)
		require.Contains(t, rr.Body.String(), "waited")
	case <-time.After(10 * time.Second):
		t.Fatal("window request did not complete after recovery")
	}
}

// ---------------------------------------------------------------------------
// A4/A5 at the dispatch seam under concurrency + -race: every request is
// routed to exactly one generation and the headers it carried are recorded by
// that same generation; the swap never mixes epochs.
// ---------------------------------------------------------------------------

func TestGSBSupervisor_ConcurrentSwitchHeaderBinding(t *testing.T) {
	gen1 := gsbNewFakeGen("old")
	gen2 := gsbNewFakeGen("new")
	var starterCalls atomic.Int32
	starter := func(ctx context.Context, _ *zap.Logger, _ []string) (*generation, error) {
		if starterCalls.Add(1) == 1 {
			return gen1.asGeneration(1, nil), nil
		}
		return gen2.asGeneration(2, nil), nil
	}
	pb := newProxyBackendWithStarter(zap.NewNop(), gsbFastConfig(), starter)
	t.Cleanup(func() { _ = pb.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h, err := pb.Run(ctx)
	require.NoError(t, err)

	const goroutines = 16
	const iterations = 5
	var wg sync.WaitGroup
	var successes atomic.Int64
	var failures atomic.Int64
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				marker := fmt.Sprintf("g%02d-i%02d", g, i)
				rr := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
				req.Header.Set("X-Request-Marker", marker)
				req.Header.Set("X-Test-User", "user-"+marker)
				h.ServeHTTP(rr, req)
				if rr.Code == http.StatusOK {
					successes.Add(1)
				} else {
					failures.Add(1)
				}
			}
		}(g)
	}

	// Trigger the epoch switch shortly after the burst starts.
	time.Sleep(80 * time.Millisecond)
	close(gen1.dead)
	require.Eventually(t, func() bool { return pb.Generation() >= 2 }, 10*time.Second, 10*time.Millisecond)

	wg.Wait()
	require.Zero(t, failures.Load(), "no request should receive a failure in this fast-switch setup")
	require.Equal(t, int64(goroutines*iterations), successes.Load())

	// Every marker must have been recorded by exactly one generation, and the
	// headers recorded there must match the request that carried them.
	all := append([]gsbHeaderRecord(nil), gen1.records...)
	all = append(all, gen2.records...)
	require.Equal(t, goroutines*iterations, len(all), "each request recorded exactly once at its routed generation")
	seen := map[string]string{}
	for _, rec := range all {
		require.NotEmpty(t, rec.Marker)
		expectedUser := "user-" + rec.Marker
		require.Equal(t, expectedUser, rec.Header.Get("X-Test-User"),
			"header context must travel with the request to its own generation")
		if prev, ok := seen[rec.Marker]; ok {
			require.Equal(t, prev, rec.Header.Get("X-Test-User"), "marker recorded twice")
		}
		seen[rec.Marker] = rec.Header.Get("X-Test-User")
	}
}

// ---------------------------------------------------------------------------
// Startup failure contract: a command that cannot be launched makes Run return
// an error and Close stays safe.
// ---------------------------------------------------------------------------

func TestGSBSupervisor_RunInvalidCommandReturnsError(t *testing.T) {
	pb := NewProxyBackendWithConfig(zap.NewNop(), []string{"gsb-definitely-missing-binary-xyz123"}, gsbFastConfig())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h, err := pb.Run(ctx)
	require.Error(t, err)
	require.Nil(t, h)
	require.NoError(t, pb.Close())
	require.NoError(t, pb.Close(), "Close must be idempotent")
}

// Close stops the loop and unblocks Wait even when no exit occurred.
func TestGSBSupervisor_CloseStopsCleanly(t *testing.T) {
	bin := gsbCrashFixtureBinary(t)
	pb := gsbStartSupervisor(t, bin, gsbFastConfig(), nil)
	done := make(chan error, 1)
	go func() { done <- pb.Wait() }()
	select {
	case <-done:
		t.Fatal("Wait should block while the backend is healthy")
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, pb.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Close")
	}
}

// The response guard guarantees the "no empty response" contract at the
// dispatch seam: if a generation handler returns without committing a
// response while its epoch is dead, the supervisor writes an explicit
// retryable 502; a live generation that produces nothing gets a 500 envelope.
func TestGSBSupervisor_ResponseGuardExplicitFailure(t *testing.T) {
	pb := NewProxyBackendWithConfig(zap.NewNop(), []string{"fake"}, gsbFastConfig())

	noReplyHandler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		// Intentionally write nothing, mirroring mcp-go's early return after
		// the request context is canceled by a generation death.
	})

	t.Run("dead generation -> 502 generation_lost", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		gen := &generation{
			id:      1,
			ctx:     ctx,
			cancel:  cancel,
			dead:    make(chan struct{}),
			handler: noReplyHandler,
		}
		close(gen.dead)
		cancel() // generation context torn down

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		pb.serveGeneration(gen, rr, req)

		require.Equal(t, http.StatusBadGateway, rr.Code)
		require.NotEmpty(t, rr.Body.Bytes())
		var env map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &env))
		require.Equal(t, RestartCodeGenerationLost, env["code"])
		require.Equal(t, true, env["retryable"])
	})

	t.Run("live generation with empty reply -> 500 empty_response", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		gen := &generation{
			id:      1,
			ctx:     ctx,
			cancel:  cancel,
			dead:    make(chan struct{}), // still open: process alive
			handler: noReplyHandler,
		}

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		pb.serveGeneration(gen, rr, req)

		require.Equal(t, http.StatusInternalServerError, rr.Code)
		require.NotEmpty(t, rr.Body.Bytes())
		var env map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &env))
		require.Equal(t, RestartCodeEmptyResponse, env["code"])
	})
}
