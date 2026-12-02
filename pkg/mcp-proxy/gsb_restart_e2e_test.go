package mcpproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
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

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sigbit/mcp-auth-proxy/v2/pkg/backend"
	"github.com/sigbit/mcp-auth-proxy/v2/pkg/proxy"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// gsbE2EFixture* builds the crashable stdio fixture for the full-chain test.
// Names are prefixed to avoid collisions with other test files in the package.
var (
	gsbE2EFixtureOnce sync.Once
	gsbE2EFixtureBin  string
	gsbE2EFixtureErr  error
)

func gsbE2ECrashFixture(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("MCP_TEST_CRASH_BIN"); p != "" {
		if _, statErr := os.Stat(p); statErr == nil {
			return p
		} else {
			t.Fatalf("MCP_TEST_CRASH_BIN missing: %v", statErr)
		}
	}
	gsbE2EFixtureOnce.Do(func() {
		_, thisFile, _, _ := runtime.Caller(0)
		repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
		exe := filepath.Join(os.TempDir(), fmt.Sprintf("mcp-testcrash-gsb-e2e-%d.exe", os.Getpid()))
		cmd := exec.Command("go", "build", "-o", exe, "./pkg/backend/testcrash")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=0",
			"GOPROXY=https://goproxy.cn,direct")
		var logs bytes.Buffer
		cmd.Stdout = &logs
		cmd.Stderr = &logs
		if err := cmd.Run(); err != nil {
			gsbE2EFixtureErr = fmt.Errorf("build e2e crash fixture: %w: %s", err, logs.String())
			return
		}
		gsbE2EFixtureBin = exe
	})
	require.NoError(t, gsbE2EFixtureErr)
	return gsbE2EFixtureBin
}

type gsbE2EEnv struct {
	pb       *backend.ProxyBackend
	priv     *rsa.PrivateKey
	external string
	endpoint string
}

func gsbE2ESetup(t *testing.T) *gsbE2EEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	bin := gsbE2ECrashFixture(t)
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	const externalURL = "http://gsb-e2e.test/"

	pb := backend.NewProxyBackendWithConfig(zap.NewNop(), []string{bin}, backend.RestartConfig{
		InitialBackoff:     20 * time.Millisecond,
		MaxBackoff:         200 * time.Millisecond,
		BackoffMultiplier:  2,
		RequestWaitTimeout: 8 * time.Second,
	})
	t.Cleanup(func() { _ = pb.Close() })

	runCtx, cancelRun := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancelRun)
	beHandler, err := pb.Run(runCtx)
	require.NoError(t, err)
	require.True(t, pb.WaitReady(runCtx))

	proxyHeaders := http.Header{}
	proxyHeaders.Set("X-Auth-Token", "e2e-proxy-secret")
	proxyRouter, err := proxy.NewProxyRouter(
		externalURL,
		beHandler,
		&priv.PublicKey,
		proxyHeaders,
		false,
		false,
		map[string]string{"/email": "X-User-Email"},
		"/",
	)
	require.NoError(t, err)

	router := gin.New()
	proxyRouter.SetupRoutes(router)
	ts := httptest.NewServer(router)
	t.Cleanup(ts.Close)

	return &gsbE2EEnv{
		pb:       pb,
		priv:     priv,
		external: externalURL,
		endpoint: ts.URL + "/mcp",
	}
}

func (e *gsbE2EEnv) token(t *testing.T, email string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"sub":   "e2e-user",
		"email": email,
		"iss":   e.external,
		"aud":   e.external,
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := tok.SignedString(e.priv)
	require.NoError(t, err)
	return signed
}

func (e *gsbE2EEnv) call(t *testing.T, ctx context.Context, token, id, tool string, args map[string]any) (int, []byte) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func gsbE2EToolText(t *testing.T, raw []byte) (string, error) {
	t.Helper()
	var env struct {
		Result *struct {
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
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("decode %q: %w", string(raw), err)
	}
	if env.Error != nil {
		return "", fmt.Errorf("json-rpc error %d: %s", env.Error.Code, env.Error.Message)
	}
	if env.Result == nil {
		return "", fmt.Errorf("no result: %s", string(raw))
	}
	for _, c := range env.Result.Content {
		if c.Type == "text" {
			return c.Text, nil
		}
	}
	return "", fmt.Errorf("no text: %s", string(raw))
}

func gsbE2EInstance(text string) string {
	const marker = "instance="
	i := bytes.Index([]byte(text), []byte(marker))
	if i < 0 {
		return ""
	}
	rest := text[i+len(marker):]
	for j, r := range rest {
		if r == '\n' || r == ':' {
			return rest[:j]
		}
	}
	return rest
}

// A6 baseline through the real authenticated proxy + real stdio backend.
func TestGSBEndToEnd_NormalAuthenticatedRequest(t *testing.T) {
	env := gsbE2ESetup(t)
	token := env.token(t, "alice@example.com")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	status, body := env.call(t, ctx, token, "e2e-1", "instance_id", nil)
	require.Equal(t, http.StatusOK, status, "body=%s", string(body))
	text, err := gsbE2EToolText(t, body)
	require.NoError(t, err)
	id1 := gsbE2EInstance(text)
	require.Len(t, id1, 12, "fixture instance id should be a 12-hex-char generation id, got %q", text)

	status, body = env.call(t, ctx, token, "e2e-2", "echo", map[string]any{"message": "hello-e2e"})
	require.Equal(t, http.StatusOK, status, "body=%s", string(body))
	text, err = gsbE2EToolText(t, body)
	require.NoError(t, err)
	require.Contains(t, text, "echo:hello-e2e:instance="+id1)

	require.Equal(t, uint64(1), env.pb.Generation())
	require.Equal(t, uint64(0), env.pb.RestartCount())
}

// A7: invalid/missing Bearer tokens are rejected at the proxy and never reach
// the backend, so no restart is triggered.
func TestGSBEndToEnd_InvalidTokenRejectedAndNoRestart(t *testing.T) {
	env := gsbE2ESetup(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	status, body := env.call(t, ctx, "not-a-jwt", "bad-1", "instance_id", nil)
	require.Equal(t, http.StatusUnauthorized, status)
	require.Contains(t, string(body), "Invalid token")

	status, body = env.call(t, ctx, "", "bad-2", "instance_id", nil)
	require.Equal(t, http.StatusUnauthorized, status)
	require.Contains(t, string(body), "Unauthorized")

	require.Equal(t, uint64(1), env.pb.Generation())
	require.Equal(t, uint64(0), env.pb.RestartCount(), "failed auth must not touch the backend lifecycle")
}

// A1 + A2 end-to-end: a request in flight when the stdio process exits gets
// an explicit failure through the proxy; the proxy then transparently
// restarts the backend with the same argv and authenticated requests succeed
// against the new generation.
func TestGSBEndToEnd_CrashInFlightThenRecovery(t *testing.T) {
	env := gsbE2ESetup(t)
	token := env.token(t, "carol@example.com")

	callCtx, callCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer callCancel()
	status, body := env.call(t, callCtx, token, "before-crash", "instance_id", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	beforeText, err := gsbE2EToolText(t, body)
	require.NoError(t, err)
	id1 := gsbE2EInstance(beforeText)
	require.Len(t, id1, 12)

	// Fire the crash tool: the fixture exits mid-call after a short delay.
	type result struct {
		status int
		body   []byte
	}
	crashCh := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		st, b := env.call(t, ctx, token, "crash-call", "crash_midcall", map[string]any{"delay_ms": 300})
		crashCh <- result{status: st, body: b}
	}()

	select {
	case r := <-crashCh:
		require.NotEmpty(t, r.body, "crashing call must return a non-empty explicit response")
		failed := r.status >= 400 || gsbE2EJSONRPCError(r.body)
		require.True(t, failed, "expected explicit failure (HTTP error or JSON-RPC error), got status=%d body=%s",
			r.status, string(r.body))
		if r.status >= 400 {
			var envelope map[string]any
			require.NoError(t, json.Unmarshal(r.body, &envelope))
			require.Equal(t, "backend_generation_lost", envelope["code"])
		}
	case <-time.After(20 * time.Second):
		t.Fatal("crash call hung through the proxy")
	}

	require.Eventually(t, func() bool { return env.pb.Generation() >= 2 }, 25*time.Second, 50*time.Millisecond,
		"proxy should observe exit and restart the stdio backend")
	require.Eventually(t, func() bool { return env.pb.RestartCount() >= 1 }, 5*time.Second, 50*time.Millisecond)

	// Authenticated request after recovery must be served by the new process.
	recCtx, recCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer recCancel()
	require.Eventually(t, func() bool {
		st, b := env.call(t, recCtx, token, "after-recovery", "instance_id", nil)
		if st != http.StatusOK {
			return false
		}
		txt, err := gsbE2EToolText(t, b)
		if err != nil {
			return false
		}
		id2 := gsbE2EInstance(txt)
		return id2 != "" && id2 != id1
	}, 25*time.Second, 100*time.Millisecond, "post-restart call should return a new generation id")

	st, b := env.call(t, recCtx, token, "after-recovery-echo", "echo", map[string]any{"message": "recovered"})
	require.Equal(t, http.StatusOK, st, string(b))
	txt, err := gsbE2EToolText(t, b)
	require.NoError(t, err)
	id2 := gsbE2EInstance(txt)
	require.NotEqual(t, id1, id2)
	require.Contains(t, txt, "echo:recovered:instance="+id2)
}

// A3 end-to-end burst fired inside the real restart window: every response is
// non-empty and is either a success from the recovered generation, an
// explicit retryable rejection, or an explicit generation-lost/RPC error.
// No empty response and no mismatched result may occur.
func TestGSBEndToEnd_WindowBurstDuringRestart(t *testing.T) {
	env := gsbE2ESetup(t)
	token := env.token(t, "dave@example.com")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, body := env.call(t, ctx, token, "gen-before", "instance_id", nil)
	txt, err := gsbE2EToolText(t, body)
	require.NoError(t, err)
	idBefore := gsbE2EInstance(txt)
	require.Len(t, idBefore, 12)

	// Trigger a crash of gen 1; the crash call itself is not the subject here.
	go func() {
		crashCtx, crashCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer crashCancel()
		_, _ = env.call(t, crashCtx, token, "burst-crash", "crash_midcall", map[string]any{"delay_ms": 250})
	}()

	// Wait until the supervisor has detached the dead generation and has not
	// yet published the replacement: that is the restart window.
	require.Eventually(t, func() bool { return env.pb.CurrentGeneration() == 0 },
		15*time.Second, 20*time.Millisecond, "supervisor should enter the restart window")

	const n = 16
	var wg sync.WaitGroup
	var newSuccess atomic.Int64
	var oldSuccess atomic.Int64
	var rejected atomic.Int64
	var lost atomic.Int64
	var rpcError atomic.Int64
	var empty atomic.Int64
	var otherFail atomic.Int64

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			callCtx, callCancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer callCancel()
			id := fmt.Sprintf("burst-%d", i)
			status, respBody := env.call(t, callCtx, token, id, "instance_id", nil)
			if len(respBody) == 0 {
				empty.Add(1)
				return
			}
			switch {
			case status == http.StatusServiceUnavailable:
				var envelope map[string]any
				if json.Unmarshal(respBody, &envelope) == nil && envelope["code"] == "backend_restarting" {
					rejected.Add(1)
				} else {
					otherFail.Add(1)
				}
			case status == http.StatusBadGateway:
				var envelope map[string]any
				if json.Unmarshal(respBody, &envelope) == nil && envelope["code"] == "backend_generation_lost" {
					lost.Add(1)
				} else {
					otherFail.Add(1)
				}
			case status != http.StatusOK:
				otherFail.Add(1)
			default:
				text, toolErr := gsbE2EToolText(t, respBody)
				if toolErr != nil {
					// HTTP 200 carrying a JSON-RPC error is an explicit failure.
					rpcError.Add(1)
					return
				}
				instance := gsbE2EInstance(text)
				switch instance {
				case "":
					otherFail.Add(1)
				case idBefore:
					// Served by the old process before it exited: a legitimate
					// old-generation result for a request that truly reached it.
					oldSuccess.Add(1)
				default:
					newSuccess.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()

	require.Zero(t, empty.Load(), "no empty responses during restart window")
	require.Zero(t, otherFail.Load(), "unexpected response classification; inspect bodies")
	accounted := newSuccess.Load() + oldSuccess.Load() + rejected.Load() + lost.Load() + rpcError.Load()
	require.Equal(t, int64(n), accounted,
		"every burst request must end in a defined explicit outcome (new=%d old=%d reject=%d lost=%d rpcErr=%d)",
		newSuccess.Load(), oldSuccess.Load(), rejected.Load(), lost.Load(), rpcError.Load())
	require.GreaterOrEqual(t, newSuccess.Load(), int64(1), "at least one window request must succeed on the recovered generation")

	// Fully recovered: a fresh authenticated call returns the new generation id.
	require.Eventually(t, func() bool { return env.pb.Generation() >= 2 }, 25*time.Second, 100*time.Millisecond)
	finalCtx, finalCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer finalCancel()
	status, body := env.call(t, finalCtx, token, "final", "instance_id", nil)
	require.Equal(t, http.StatusOK, status, string(body))
	finalText, err := gsbE2EToolText(t, body)
	require.NoError(t, err)
	finalID := gsbE2EInstance(finalText)
	require.NotEmpty(t, finalID)
	require.NotEqual(t, idBefore, finalID, "post-recovery request must not be served by the crashed generation")
}

func gsbE2EJSONRPCError(body []byte) bool {
	var env struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &env) == nil && env.Error != nil
}
