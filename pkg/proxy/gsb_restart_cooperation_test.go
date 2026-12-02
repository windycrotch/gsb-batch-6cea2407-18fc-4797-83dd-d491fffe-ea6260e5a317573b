package proxy

import (
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

// gsbGenPhase models the stable backend handler contract implemented by
// pkg/backend's generation supervisor: requests are routed to the current
// generation; during the restart window the handler itself answers 503 with a
// retryable envelope (and records nothing at a generation).
const (
	gsbPhaseGen1       = "gen1"
	gsbPhaseRestarting = "restarting"
	gsbPhaseGen2       = "gen2"
)

type gsbProxyCall struct {
	Marker string
	Gen    string
	Header http.Header
}

type gsbGenerationStub struct {
	mu sync.Mutex

	phase string
	calls []gsbProxyCall

	// restartingHits counts requests answered with the restart-window 503.
	restartingHits atomic.Int32

	// gen1Block, when non-nil, makes gen1 record the call and then block until
	// the channel is closed, modeling requests in flight to the old
	// generation at the switch instant.
	gen1Block <-chan struct{}
}

func newGSBGenerationStub() *gsbGenerationStub {
	return &gsbGenerationStub{phase: gsbPhaseGen1}
}

func (s *gsbGenerationStub) setPhase(phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phase = phase
}

func (s *gsbGenerationStub) snapshotCalls() []gsbProxyCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]gsbProxyCall, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *gsbGenerationStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	marker := r.Header.Get("X-Request-Marker")

	s.mu.Lock()
	phase := s.phase
	block := s.gen1Block
	if phase == gsbPhaseGen1 || phase == gsbPhaseGen2 {
		s.calls = append(s.calls, gsbProxyCall{
			Marker: marker,
			Gen:    phase,
			Header: r.Header.Clone(),
		})
	}
	s.mu.Unlock()

	if phase == gsbPhaseRestarting {
		s.restartingHits.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"error":"backend is restarting; please retry","code":"backend_restarting","retryable":true}`)
		return
	}

	if phase == gsbPhaseGen1 && block != nil {
		<-block
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{"generation":%q,"marker":%q,"user":%q,"auth":%q}`,
		phase, marker, r.Header.Get("X-User-Email"), r.Header.Get("X-Auth-Token"))
}

// gsbMintJWT signs an RS256 JWT with iss/aud = externalURL and an email claim
// used by the header mapping.
func gsbMintJWT(t *testing.T, privKey *rsa.PrivateKey, externalURL, email string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"sub":   "user-" + email,
		"email": email,
		"iss":   externalURL,
		"aud":   externalURL,
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(privKey)
	require.NoError(t, err)
	return signed
}

func gsbNewProxyRouterWithStub(t *testing.T, stub http.Handler, externalURL string) (*ProxyRouter, *rsa.PrivateKey) {
	t.Helper()
	priv, pub, err := generateRSAKeyPair()
	require.NoError(t, err)

	proxyHeaders := http.Header{}
	proxyHeaders.Set("X-Auth-Token", "proxy-secret")

	router, err := NewProxyRouter(
		externalURL,
		stub,
		pub,
		proxyHeaders,
		false,
		false, // do not forward the client Bearer token
		map[string]string{"/email": "X-User-Email"},
		"/",
	)
	require.NoError(t, err)
	return router, priv
}

func gsbServeJSON(t *testing.T, router *ProxyRouter, method, target, token, marker string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	router.SetupRoutes(r)
	req := httptest.NewRequest(method, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if marker != "" {
		req.Header.Set("X-Request-Marker", marker)
		// Client tries to spoof the injected credential/header.
		req.Header.Set("X-Auth-Token", "attacker-token")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// A6 + A5 sequential: injected auth/user headers follow each request and the
// current generation; the restart window yields a retryable 503; after the
// swap the new generation sees only the new request's identity.
func TestGSBProxyRouter_GenerationSwitchHeadersStayConsistent(t *testing.T) {
	const externalURL = "http://gsb-proxy-seq.test/"
	stub := newGSBGenerationStub()
	router, priv := gsbNewProxyRouterWithStub(t, stub, externalURL)

	// Gen1 request for alice.
	tokenAlice := gsbMintJWT(t, priv, externalURL, "alice@example.com")
	w := gsbServeJSON(t, router, http.MethodGet, "/mcp", tokenAlice, "seq-alice")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, gsbPhaseGen1, body["generation"])
	require.Equal(t, "alice@example.com", body["user"])
	require.Equal(t, "proxy-secret", body["auth"])

	// Restart window: explicit retryable rejection passed through unchanged.
	stub.setPhase(gsbPhaseRestarting)
	w = gsbServeJSON(t, router, http.MethodPost, "/mcp", gsbMintJWT(t, priv, externalURL, "bob@example.com"), "seq-window")
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Equal(t, "1", w.Header().Get("Retry-After"))
	var errEnv map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errEnv))
	require.Equal(t, "backend_restarting", errEnv["code"])
	require.Equal(t, true, errEnv["retryable"])

	// Recovery on gen2 with bob's identity.
	stub.setPhase(gsbPhaseGen2)
	w = gsbServeJSON(t, router, http.MethodGet, "/mcp", gsbMintJWT(t, priv, externalURL, "bob@example.com"), "seq-bob")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, gsbPhaseGen2, body["generation"])
	require.Equal(t, "bob@example.com", body["user"])
	require.Equal(t, "proxy-secret", body["auth"])

	calls := stub.snapshotCalls()
	require.Len(t, calls, 2, "only the two generation-phase requests reach a generation handler")
	byMarker := map[string]gsbProxyCall{}
	for _, c := range calls {
		byMarker[c.Marker] = c
	}
	aliceCall, ok := byMarker["seq-alice"]
	require.True(t, ok)
	require.Equal(t, gsbPhaseGen1, aliceCall.Gen)
	require.Equal(t, "alice@example.com", aliceCall.Header.Get("X-User-Email"))
	require.Equal(t, "proxy-secret", aliceCall.Header.Get("X-Auth-Token"))
	require.Empty(t, aliceCall.Header.Get("Authorization"), "client JWT must be stripped when forwarding is disabled")

	bobCall, ok := byMarker["seq-bob"]
	require.True(t, ok)
	require.Equal(t, gsbPhaseGen2, bobCall.Gen)
	require.Equal(t, "bob@example.com", bobCall.Header.Get("X-User-Email"))
	require.Equal(t, "proxy-secret", bobCall.Header.Get("X-Auth-Token"))

	// No cross-generation contamination: gen1 never saw bob and gen2 never saw alice.
	for _, c := range calls {
		if c.Gen == gsbPhaseGen1 {
			require.Equal(t, "alice@example.com", c.Header.Get("X-User-Email"))
		}
		if c.Gen == gsbPhaseGen2 {
			require.Equal(t, "bob@example.com", c.Header.Get("X-User-Email"))
		}
	}
}

// A4/A5 concurrency across the switch instant: requests in flight to gen1
// while the phase flips keep their own injected headers; window requests are
// rejected; gen2 requests carry their own identities. Every response marker
// is correlated with exactly the generation record that served it.
func TestGSBProxyRouter_ConcurrentBurstAcrossGenerationSwitch(t *testing.T) {
	const externalURL = "http://gsb-proxy-conc.test/"

	blockGen1 := make(chan struct{})
	stub := newGSBGenerationStub()
	stub.gen1Block = blockGen1

	router, priv := gsbNewProxyRouterWithStub(t, stub, externalURL)

	gin.SetMode(gin.TestMode)
	g := gin.New()
	router.SetupRoutes(g)
	ts := httptest.NewServer(g)
	defer ts.Close()

	const oldN = 8
	const newN = 8
	const windowN = 4

	// Mint every token in the test goroutine before fanning out.
	tokenFor := func(marker, email string) string {
		return gsbMintJWT(t, priv, externalURL, email)
	}
	tokens := map[string]string{}
	emails := map[string]string{}
	for i := 0; i < oldN; i++ {
		marker := fmt.Sprintf("old-%d", i)
		email := fmt.Sprintf("old-user-%d@example.com", i)
		emails[marker] = email
		tokens[marker] = tokenFor(marker, email)
	}
	for i := 0; i < windowN; i++ {
		marker := fmt.Sprintf("win-%d", i)
		email := fmt.Sprintf("win-user-%d@example.com", i)
		emails[marker] = email
		tokens[marker] = tokenFor(marker, email)
	}
	for i := 0; i < newN; i++ {
		marker := fmt.Sprintf("new-%d", i)
		email := fmt.Sprintf("new-user-%d@example.com", i)
		emails[marker] = email
		tokens[marker] = tokenFor(marker, email)
	}

	type outcome struct {
		marker string
		status int
		gen    string
		user   string
	}
	outcomes := make(chan outcome, oldN+newN+windowN)
	var wg sync.WaitGroup

	fire := func(marker string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", nil)
			req.Header.Set("Authorization", "Bearer "+tokens[marker])
			req.Header.Set("X-Request-Marker", marker)
			req.Header.Set("X-Auth-Token", "spoofed-"+marker)
			client := &http.Client{Timeout: 15 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				outcomes <- outcome{marker: marker, status: 0}
				return
			}
			defer resp.Body.Close()
			var body map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&body)
			gen, _ := body["generation"].(string)
			user, _ := body["user"].(string)
			outcomes <- outcome{marker: marker, status: resp.StatusCode, gen: gen, user: user}
		}()
	}

	// 1) Old-generation requests enter gen1 and block inside the stub.
	for i := 0; i < oldN; i++ {
		fire(fmt.Sprintf("old-%d", i))
	}

	// Wait until all old requests are recorded at gen1 and blocked.
	require.Eventually(t, func() bool {
		calls := stub.snapshotCalls()
		n := 0
		for _, c := range calls {
			if c.Gen == gsbPhaseGen1 {
				n++
			}
		}
		return n == oldN
	}, 10*time.Second, 10*time.Millisecond)

	// 2) Switch to the restart window; window requests must be rejected.
	stub.setPhase(gsbPhaseRestarting)
	for i := 0; i < windowN; i++ {
		fire(fmt.Sprintf("win-%d", i))
	}
	// Wait until every window request has actually been answered in the
	// restarting phase before simulating recovery.
	require.Eventually(t, func() bool { return stub.restartingHits.Load() == windowN },
		10*time.Second, 5*time.Millisecond, "all window requests should hit the restarting phase")

	// 3) Recover on gen2, release the blocked old requests, then fire new ones.
	stub.setPhase(gsbPhaseGen2)
	close(blockGen1)
	for i := 0; i < newN; i++ {
		fire(fmt.Sprintf("new-%d", i))
	}

	wg.Wait()
	close(outcomes)

	got := map[string]outcome{}
	for o := range outcomes {
		require.NotEqual(t, 0, o.status, "request %s transport failed", o.marker)
		got[o.marker] = o
	}
	require.Len(t, got, oldN+newN+windowN)

	// Window requests: explicit 503 retryable.
	for i := 0; i < windowN; i++ {
		o := got[fmt.Sprintf("win-%d", i)]
		require.Equal(t, http.StatusServiceUnavailable, o.status, "window marker %s", o.marker)
	}

	// Old requests completed against gen1 with their own identity and the
	// injected static credential, regardless of the concurrent switch.
	for i := 0; i < oldN; i++ {
		marker := fmt.Sprintf("old-%d", i)
		o := got[marker]
		require.Equal(t, http.StatusOK, o.status, marker)
		require.Equal(t, gsbPhaseGen1, o.gen, marker)
		require.Equal(t, emails[marker], o.user, marker)
	}
	// New requests hit gen2 with their own identity.
	for i := 0; i < newN; i++ {
		marker := fmt.Sprintf("new-%d", i)
		o := got[marker]
		require.Equal(t, http.StatusOK, o.status, marker)
		require.Equal(t, gsbPhaseGen2, o.gen, marker)
		require.Equal(t, emails[marker], o.user, marker)
	}

	// Cross-check against the headers the stub actually received per generation.
	calls := stub.snapshotCalls()
	byMarker := map[string]gsbProxyCall{}
	for _, c := range calls {
		if _, dup := byMarker[c.Marker]; dup {
			t.Fatalf("marker %s recorded at multiple generations", c.Marker)
		}
		byMarker[c.Marker] = c
	}
	for i := 0; i < oldN; i++ {
		marker := fmt.Sprintf("old-%d", i)
		c, ok := byMarker[marker]
		require.True(t, ok, "old marker %s must be recorded", marker)
		require.Equal(t, gsbPhaseGen1, c.Gen)
		require.Equal(t, emails[marker], c.Header.Get("X-User-Email"))
		require.Equal(t, "proxy-secret", c.Header.Get("X-Auth-Token"))
	}
	for i := 0; i < newN; i++ {
		marker := fmt.Sprintf("new-%d", i)
		c, ok := byMarker[marker]
		require.True(t, ok, "new marker %s must be recorded", marker)
		require.Equal(t, gsbPhaseGen2, c.Gen)
		require.Equal(t, emails[marker], c.Header.Get("X-User-Email"))
		require.Equal(t, "proxy-secret", c.Header.Get("X-Auth-Token"))
	}
	// Window markers never reached a generation handler.
	for i := 0; i < windowN; i++ {
		_, ok := byMarker[fmt.Sprintf("win-%d", i)]
		require.False(t, ok, "window request must not be forwarded to a generation")
	}
}

// A7 negative: an invalid Bearer token is rejected with 401 and never reaches
// the backend handler (and therefore cannot trigger any restart).
func TestGSBProxyRouter_InvalidTokenRejectedBeforeBackend(t *testing.T) {
	stub := newGSBGenerationStub()
	router, _ := gsbNewProxyRouterWithStub(t, stub, "http://gsb-proxy-neg.test/")

	w := gsbServeJSON(t, router, http.MethodGet, "/mcp", "not-a-valid-jwt", "neg")
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Contains(t, w.Body.String(), "Invalid token")
	require.Empty(t, stub.snapshotCalls())

	// Missing credentials likewise.
	w = gsbServeJSON(t, router, http.MethodGet, "/mcp", "", "neg-missing")
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Empty(t, stub.snapshotCalls())
}
