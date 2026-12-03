package validator_test

// Cross-state regression suite for the three mechanisms that must stay
// consistent when they run together:
//
//  1. kid-miss -> one cache-bypassing refetch + retry; the rotated set is
//     cached so later new-kid requests never touch the remote again; a failed
//     refetch is never stored as a JWKS (fail closed, no claims).
//  2. hot config generation swap (audience change / issuer removal) must not
//     decide an in-flight old-generation request with the new config, and the
//     old issuer's keys must be written only under the old spec's cache key.
//  3. a concurrent flood of distinct kids is bounded by the per-issuer
//     refetch limiter while a genuinely new kid still gets its first fetch;
//     state stays race-clean and Close drains in-flight remote reads/writes.
//
// Every scenario uses a local httptest OIDC issuer and the in-memory cache;
// synchronization is channel/counter based (no time.Sleep).

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boogy/aws-oidc-warden/internal/cache"
	"github.com/boogy/aws-oidc-warden/internal/config"
	"github.com/boogy/aws-oidc-warden/internal/types"
	"github.com/boogy/aws-oidc-warden/internal/validator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crossRecorderCache wraps the memory cache and records every Set's key/kid so
// a test can prove which cache key each generation's write landed under.
type crossRecorderCache struct {
	cache.Cache
	mu   sync.Mutex
	sets []crossCacheWrite
}

type crossCacheWrite struct {
	key string
	kid string
	ttl time.Duration
}

func newCrossRecorderCache() *crossRecorderCache {
	return &crossRecorderCache{Cache: cache.NewMemoryCache()}
}

func (c *crossRecorderCache) Set(ctx context.Context, key string, value *types.JWKS, ttl time.Duration) {
	c.Cache.Set(ctx, key, value, ttl)
	kid := ""
	if value != nil && len(value.Keys) > 0 {
		kid = value.Keys[0].KeyID
	}
	c.mu.Lock()
	c.sets = append(c.sets, crossCacheWrite{key: key, kid: kid, ttl: ttl})
	c.mu.Unlock()
}

func (c *crossRecorderCache) writes() []crossCacheWrite {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]crossCacheWrite(nil), c.sets...)
}

func (c *crossRecorderCache) writeKeys() []string {
	ws := c.writes()
	keys := make([]string, len(ws))
	for i, w := range ws {
		keys[i] = w.key
	}
	return keys
}

func (c *crossRecorderCache) resetWrites() {
	c.mu.Lock()
	c.sets = nil
	c.mu.Unlock()
}

// crossIssuer is a mutable, counting local OIDC issuer. The optional gate holds
// /jwks requests until release, letting a test park a fetch mid-flight while a
// config reload or Close happens.
type crossIssuer struct {
	srv *httptest.Server
	url string

	mu      sync.Mutex
	jwks    *types.JWKS
	fail    int
	block   bool
	gate    chan struct{}
	started chan struct{} // signaled (non-blocking) on every /jwks entry
	aborted chan struct{} // signaled once when a blocked request's ctx ends

	jwksHits  atomic.Int64
	discHits  atomic.Int64
	abortOnce sync.Once
}

func newCrossIssuer(t *testing.T, jwks *types.JWKS) *crossIssuer {
	t.Helper()
	h := &crossIssuer{
		jwks:    jwks,
		gate:    make(chan struct{}),
		started: make(chan struct{}, 256),
		aborted: make(chan struct{}, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		h.discHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   h.url,
			"jwks_uri": h.url + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		h.jwksHits.Add(1)
		select {
		case h.started <- struct{}{}:
		default:
		}

		h.mu.Lock()
		block := h.block
		h.mu.Unlock()
		if block {
			select {
			case <-h.gate:
			case <-r.Context().Done():
				h.abortOnce.Do(func() {
					select {
					case h.aborted <- struct{}{}:
					default:
					}
				})
				return
			}
		}

		h.mu.Lock()
		fail, j := h.fail, h.jwks
		h.mu.Unlock()
		if fail != 0 {
			w.WriteHeader(fail)
			return
		}
		if j == nil || len(j.Keys) == 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(j)
	})
	h.srv = httptest.NewServer(mux)
	h.url = h.srv.URL
	t.Cleanup(h.srv.Close)
	return h
}

func (h *crossIssuer) setJWKS(j *types.JWKS) {
	h.mu.Lock()
	h.jwks = j
	h.mu.Unlock()
}

func (h *crossIssuer) setFail(status int) {
	h.mu.Lock()
	h.fail = status
	h.mu.Unlock()
}

func (h *crossIssuer) setBlock(block bool) {
	h.mu.Lock()
	h.block = block
	h.mu.Unlock()
}

// release opens the gate; safe to call once.
func (h *crossIssuer) release() {
	select {
	case <-h.gate:
	default:
		close(h.gate)
	}
}

// waitStarted blocks until a /jwks request has entered the handler or the
// timeout guard fires (a guard, not a synchronization sleep).
func (h *crossIssuer) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the /jwks request to start")
	}
}

func crossRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return k
}

type crossIssuerSpec struct {
	url       string
	audiences []string
}

func crossURLAud(url string, audiences ...string) crossIssuerSpec {
	return crossIssuerSpec{url: url, audiences: audiences}
}

// crossIssuerCfg builds a github-provider config trusting the given issuer
// URLs with the given audiences and a long JWKS TTL so cache expiry never
// masks a rotation assertion.
func crossIssuerCfg(t *testing.T, issuers ...crossIssuerSpec) *config.Config {
	t.Helper()
	cfg := &config.Config{
		RoleSessionName:      "aws-oidc-warden-cross",
		Cache:                &config.Cache{Type: "memory", TTL: time.Hour},
		AllowInsecureIssuers: true,
	}
	for _, is := range issuers {
		cfg.Issuers = append(cfg.Issuers, config.IssuerConfig{
			Issuer:         is.url,
			Provider:       "github",
			Audiences:      is.audiences,
			RequiredClaims: []string{"repository"},
		})
	}
	require.NoError(t, cfg.Validate())
	return cfg
}

// crossReloadProvider serves base until Refresh swaps in the bytes produced by
// payload; interval 0 disables polling so every swap is explicit/deterministic.
func crossReloadProvider(base *config.Config, payload *atomic.Pointer[string]) *config.Provider {
	return config.NewProvider(base, 0, "json", func(context.Context) ([]byte, error) {
		return []byte(*payload.Load()), nil
	})
}

// crossPtr returns a pointer to s for atomic.Pointer[string].Store.
func crossPtr(s string) *string { return &s }

func crossIssuerJSON(url string, audiences []string) string {
	audJSON, err := json.Marshal(audiences)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf(`{"issuers":[{"issuer":%q,"provider":"github","audiences":%s,"required_claims":["repository"]}]}`,
		url, audJSON)
}

// TestCross_RotationRefetchCachesNewKidAndNeverRefetchesAgain is objective 1
// happy path crossed with the cache: after the one bypass-cache refetch that
// picks up the rotated key, every later request carrying the new kid is served
// from cache with zero additional remote hits or writes.
func TestCross_RotationRefetchCachesNewKidAndNeverRefetchesAgain(t *testing.T) {
	oldKey, newKey := crossRSAKey(t), crossRSAKey(t)
	oldJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-old", &oldKey.PublicKey)}}
	newJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-new", &newKey.PublicKey)}}
	ci := newCrossIssuer(t, oldJWKS)

	cfg := crossIssuerCfg(t, crossURLAud(ci.url, "aud"))
	rec := newCrossRecorderCache()
	v := staticValidator(cfg, rec)
	t.Cleanup(func() { _ = v.Close() })

	// Prime the cache with the pre-rotation set.
	_, err := v.Validate(context.Background(), signToken(t, oldKey, "k-old", ci.url, "aud"))
	require.NoError(t, err)

	ci.jwksHits.Store(0)
	rec.resetWrites()

	// Rotate upstream and present the new kid.
	ci.setJWKS(newJWKS)
	tokenNew := signToken(t, newKey, "k-new", ci.url, "aud")
	claims, err := v.Validate(context.Background(), tokenNew)
	require.NoError(t, err, "rotated new kid must validate via one forced refetch")
	assert.Equal(t, "owner/repo", claims.Subject)

	assert.EqualValues(t, 1, ci.jwksHits.Load(),
		"the kid miss must trigger exactly one cache-bypassing JWKS fetch")
	ws := rec.writes()
	require.Len(t, ws, 1, "the rotated set must be written once")
	assert.Equal(t, ci.url, ws[0].key, "JWKS is cached under the issuer cache key")
	assert.Equal(t, "k-new", ws[0].kid)

	// Many subsequent requests with the same new kid must pass from cache.
	for range 25 {
		claims, err = v.Validate(context.Background(), tokenNew)
		require.NoError(t, err)
		assert.Equal(t, "owner/repo", claims.Subject)
	}
	assert.EqualValues(t, 1, ci.jwksHits.Load(),
		"post-rotation requests must not hit the remote JWKS again")
	assert.Len(t, rec.writes(), 1, "cache hits must not rewrite the JWKS")

	// The cached object really is the new key set, not a failure placeholder.
	cached, ok := rec.Get(context.Background(), ci.url)
	require.True(t, ok)
	require.Len(t, cached.Keys, 1)
	assert.Equal(t, "k-new", cached.Keys[0].KeyID)
}

// TestCross_RemoteOutageFailsClosedAndNeverNegativeCaches is objective 1's
// failure direction crossed with the limiter/failure-memo windows: an outage
// yields an explicit error and no claims, the good cached set keeps serving
// old kids, no failure is written into the JWKS cache, and recovery after the
// bounded windows lets the same kid succeed.
func TestCross_RemoteOutageFailsClosedAndNeverNegativeCaches(t *testing.T) {
	oldKey, freshKey := crossRSAKey(t), crossRSAKey(t)
	oldJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-old", &oldKey.PublicKey)}}
	freshJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-fresh", &freshKey.PublicKey)}}
	ci := newCrossIssuer(t, oldJWKS)

	cfg := crossIssuerCfg(t, crossURLAud(ci.url, "aud"))
	rec := newCrossRecorderCache()
	v, advance := clockedValidator(cfg, rec)
	t.Cleanup(func() { _ = v.Close() })

	_, err := v.Validate(context.Background(), signToken(t, oldKey, "k-old", ci.url, "aud"))
	require.NoError(t, err)
	require.Len(t, rec.writes(), 1)

	// Remote persistently fails: the brand-new kid request must fail explicitly.
	ci.setFail(http.StatusInternalServerError)
	freshToken := signToken(t, freshKey, "k-fresh", ci.url, "aud")
	_, err = v.Validate(context.Background(), freshToken)
	require.Error(t, err)
	assert.ErrorContains(t, err, "500", "the caller must see the upstream failure, not a generic key error")

	// No failure/placeholder may reach the JWKS cache.
	for _, w := range rec.writes() {
		assert.NotEmpty(t, w.kid, "only real JWKS documents are cached")
	}
	assert.Len(t, rec.writes(), 1, "the failed refetch must not add a cache write")

	// The previously cached good set still verifies the old kid during outage.
	_, err = v.Validate(context.Background(), signToken(t, oldKey, "k-old", ci.url, "aud"))
	require.NoError(t, err, "the last good JWKS must remain usable from cache")

	// Within the 5s failure memo the retry is suppressed before the kid slot.
	_, err = v.Validate(context.Background(), freshToken)
	require.Error(t, err)
	assert.ErrorContains(t, err, "skipped after recent failure")

	// Past the failure memo but inside the 60s per-kid cooldown the limiter
	// denies the refetch; the request still fails closed.
	advance(6 * time.Second)
	_, err = v.Validate(context.Background(), freshToken)
	require.Error(t, err)

	// After both windows elapse and the issuer recovers, the SAME token wins:
	// the earlier failures were bounded transient state, not a negative pin.
	advance(61 * time.Second)
	ci.setFail(0)
	ci.setJWKS(freshJWKS)
	claims, err := v.Validate(context.Background(), freshToken)
	require.NoError(t, err, "recovery after the cooldown windows must accept the genuine new kid")
	assert.Equal(t, "owner/repo", claims.Subject)

	ws := rec.writes()
	require.Len(t, ws, 2, "recovery must cache the recovered JWKS once")
	assert.Equal(t, ci.url, ws[1].key)
	assert.Equal(t, "k-fresh", ws[1].kid)
}

// TestCross_ConcurrentDistinctKidsFloodIsLimitedButGenuineNewKidWins is
// objective 3 under real concurrency: 96 goroutines with distinct kids at a
// fixed clock produce exactly one upstream JWKS fetch (the per-issuer
// backstop), every bogus request fails, and after the window clears a genuine
// rotated kid's first appearance succeeds. -race guards the shared state.
func TestCross_ConcurrentDistinctKidsFloodIsLimitedButGenuineNewKidWins(t *testing.T) {
	oldKey, genKey := crossRSAKey(t), crossRSAKey(t)
	oldJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-old", &oldKey.PublicKey)}}
	genJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-genuine", &genKey.PublicKey)}}
	ci := newCrossIssuer(t, oldJWKS)

	cfg := crossIssuerCfg(t, crossURLAud(ci.url, "aud"))
	rec := newCrossRecorderCache()
	v, advance := clockedValidator(cfg, rec)
	t.Cleanup(func() { _ = v.Close() })

	_, err := v.Validate(context.Background(), signToken(t, oldKey, "k-old", ci.url, "aud"))
	require.NoError(t, err)

	const floodN = 96
	tokens := make([]string, floodN)
	for i := range floodN {
		tokens[i] = signToken(t, oldKey, fmt.Sprintf("flood-kid-%04d", i), ci.url, "aud")
	}

	ci.jwksHits.Store(0)
	rec.resetWrites()

	var wg sync.WaitGroup
	var unexpectedSuccess atomic.Int64
	wg.Add(floodN)
	for i := range floodN {
		go func(i int) {
			defer wg.Done()
			if _, verr := v.Validate(context.Background(), tokens[i]); verr == nil {
				unexpectedSuccess.Add(1)
			}
		}(i)
	}
	wg.Wait()
	assert.Zero(t, unexpectedSuccess.Load(), "every distinct bogus kid must be rejected")

	assert.EqualValues(t, 1, ci.jwksHits.Load(),
		"a flood of %d distinct kids must force at most one upstream JWKS fetch per issuer window", floodN)

	// Rotation lands after the flood and the issuer backstop window elapses.
	ci.setJWKS(genJWKS)
	advance(3 * time.Second)
	genToken := signToken(t, genKey, "k-genuine", ci.url, "aud")
	claims, err := v.Validate(context.Background(), genToken)
	require.NoError(t, err, "a genuinely new kid's first appearance must still succeed after a flood")
	assert.Equal(t, "owner/repo", claims.Subject)

	// The genuine request added exactly one more fetch and cached the new set;
	// a repeat is served from cache.
	assert.EqualValues(t, 2, ci.jwksHits.Load())
	claims, err = v.Validate(context.Background(), genToken)
	require.NoError(t, err)
	assert.Equal(t, "owner/repo", claims.Subject)
	assert.EqualValues(t, 2, ci.jwksHits.Load())

	for _, key := range rec.writeKeys() {
		assert.Equal(t, ci.url, key, "all writes for this issuer stay under its single cache key")
	}
}

// TestCross_HotReloadAudienceChange_InFlightRequestKeepsOldVerdict covers
// objective 2's audience-generation crossing with a fetch parked mid-flight:
// the reload to aud-v2 happens while the old (aud-v1) request is blocked on
// the JWKS endpoint; releasing it must let the OLD generation decide (accept
// aud-v1), while every post-reload request is decided by the new config.
func TestCross_HotReloadAudienceChange_InFlightRequestKeepsOldVerdict(t *testing.T) {
	key := crossRSAKey(t)
	jwks := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k1", &key.PublicKey)}}
	ci := newCrossIssuer(t, jwks)
	ci.setBlock(true)

	base := crossIssuerCfg(t, crossURLAud(ci.url, "aud-v1"))
	var payload atomic.Pointer[string]
	payload.Store(crossPtr(crossIssuerJSON(ci.url, []string{"aud-v1"})))
	provider := crossReloadProvider(base, &payload)
	require.NoError(t, provider.Refresh(context.Background()))

	rec := newCrossRecorderCache()
	v := validator.NewTokenValidator(provider, rec)
	t.Cleanup(func() { _ = v.Close() })

	tokenV1 := signToken(t, key, "k1", ci.url, "aud-v1")

	oldResult := make(chan error, 1)
	go func() {
		_, verr := v.Validate(context.Background(), tokenV1)
		oldResult <- verr
	}()
	ci.waitStarted(t)

	// Swap the audience generation while the old request's fetch is in flight.
	payload.Store(crossPtr(crossIssuerJSON(ci.url, []string{"aud-v2"})))
	require.NoError(t, provider.Refresh(context.Background()))

	ci.release()
	select {
	case err := <-oldResult:
		require.NoError(t, err, "the in-flight request was pinned to the aud-v1 generation and must be decided by it")
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight old request did not finish after release")
	}

	// The old generation's keys were written under the old spec's cache key.
	assert.Contains(t, rec.writeKeys(), ci.url)

	// After the swap the new config decides deterministically.
	_, err := v.Validate(context.Background(), signToken(t, key, "k1", ci.url, "aud-v1"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, validator.ErrInvalidAudience),
		"aud-v1 must be rejected once the active generation requires aud-v2; got %v", err)

	claims, err := v.Validate(context.Background(), signToken(t, key, "k1", ci.url, "aud-v2"))
	require.NoError(t, err, "aud-v2 must be accepted under the new generation")
	assert.Equal(t, "owner/repo", claims.Subject)

	// Post-reload requests are served from the cached JWKS: no extra remote
	// fetch beyond the one the pinned old request made.
	assert.EqualValues(t, 1, ci.jwksHits.Load())
}

// TestCross_HotReloadIssuerRemoval_OldInFlightCompletesAndNewRequestsDenied is
// objective 2's removal crossing. V1 lists two issuers; the old one's fetch is
// parked; V2 removes it (keeping the second issuer, since Validate rejects an
// empty issuer list). The parked old request completes under V1, its keys land
// only under the old issuer's cache key, and post-reload tokens for the removed
// issuer are rejected as unknown without any network fetch.
func TestCross_HotReloadIssuerRemoval_OldInFlightCompletesAndNewRequestsDenied(t *testing.T) {
	oldKey, newKey := crossRSAKey(t), crossRSAKey(t)
	oldJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-old", &oldKey.PublicKey)}}
	newJWKS := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k-new", &newKey.PublicKey)}}
	oldCI := newCrossIssuer(t, oldJWKS)
	oldCI.setBlock(true)
	newCI := newCrossIssuer(t, newJWKS)

	base := crossIssuerCfg(t,
		crossURLAud(oldCI.url, "aud-old"),
		crossURLAud(newCI.url, "aud-new"),
	)
	v1Payload := fmt.Sprintf(`{"issuers":[
		{"issuer":%q,"provider":"github","audiences":["aud-old"],"required_claims":["repository"]},
		{"issuer":%q,"provider":"github","audiences":["aud-new"],"required_claims":["repository"]}
	]}`, oldCI.url, newCI.url)
	v2Payload := fmt.Sprintf(`{"issuers":[
		{"issuer":%q,"provider":"github","audiences":["aud-new"],"required_claims":["repository"]}
	]}`, newCI.url)

	var payload atomic.Pointer[string]
	payload.Store(crossPtr(v1Payload))
	provider := crossReloadProvider(base, &payload)
	require.NoError(t, provider.Refresh(context.Background()))

	rec := newCrossRecorderCache()
	v := validator.NewTokenValidator(provider, rec)
	t.Cleanup(func() { _ = v.Close() })

	oldToken := signToken(t, oldKey, "k-old", oldCI.url, "aud-old")
	oldResult := make(chan error, 1)
	go func() {
		_, verr := v.Validate(context.Background(), oldToken)
		oldResult <- verr
	}()
	oldCI.waitStarted(t)

	// Reload removes the old issuer entirely.
	payload.Store(crossPtr(v2Payload))
	require.NoError(t, provider.Refresh(context.Background()))

	oldCI.release()
	select {
	case err := <-oldResult:
		require.NoError(t, err, "the in-flight old-issuer request must finish under the generation that trusted it")
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight old-issuer request did not finish after release")
	}

	// The old issuer's keys were cached under the OLD issuer key, never under
	// the surviving new issuer's key.
	keys := rec.writeKeys()
	assert.Contains(t, keys, oldCI.url)
	assert.NotContains(t, keys, newCI.url,
		"the removed issuer's write must not be attributed to the new config's key before the new issuer is fetched")
	for _, w := range rec.writes() {
		if w.key == oldCI.url {
			assert.Equal(t, "k-old", w.kid)
		}
	}

	// New requests for the removed issuer are denied before any fetch.
	hitsBefore := oldCI.jwksHits.Load()
	_, err := v.Validate(context.Background(), oldToken)
	require.Error(t, err)
	assert.True(t, errors.Is(err, validator.ErrUnknownIssuer),
		"removed issuer must be unknown to the new generation; got %v", err)
	assert.Equal(t, hitsBefore, oldCI.jwksHits.Load(),
		"an unknown issuer must not trigger a JWKS fetch")

	// The surviving issuer still decides under the new config.
	newClaims, err := v.Validate(context.Background(), signToken(t, newKey, "k-new", newCI.url, "aud-new"))
	require.NoError(t, err)
	assert.Equal(t, "owner/repo", newClaims.Subject)
	assert.Contains(t, rec.writeKeys(), newCI.url)
}

// TestCross_CloseDrainsBlockedFetchAndRejectsNewRequests is the shutdown
// guarantee: Close cancels the validator-bound fetch context (the blocked
// remote read aborts), waits for the tracked call to finish, performs no cache
// write for the failed fetch, and rejects later Validate calls.
func TestCross_CloseDrainsBlockedFetchAndRejectsNewRequests(t *testing.T) {
	key := crossRSAKey(t)
	jwks := &types.JWKS{Keys: []types.JSONWebKey{jwkFromKey("k1", &key.PublicKey)}}
	ci := newCrossIssuer(t, jwks)
	ci.setBlock(true)

	cfg := crossIssuerCfg(t, crossURLAud(ci.url, "aud"))
	rec := newCrossRecorderCache()
	v := staticValidator(cfg, rec)

	token := signToken(t, key, "k1", ci.url, "aud")
	result := make(chan error, 1)
	go func() {
		_, err := v.Validate(context.Background(), token)
		result <- err
	}()
	ci.waitStarted(t)

	// Prompt shutdown must cancel the blocked remote read well before the
	// HTTP client's own 5s timeout would; a 2s guard makes the assertion
	// mutation-sensitive (removing Close's cancel leaves the fetch parked
	// until the client timeout ~5s and fails this guard).
	const shutdownGuard = 2 * time.Second

	closed := make(chan struct{})
	closeStarted := time.Now()
	go func() {
		_ = v.Close()
		close(closed)
	}()

	// Close must abort the blocked upstream request through its context.
	select {
	case <-ci.aborted:
	case <-time.After(shutdownGuard):
		t.Fatal("Close did not cancel the in-flight JWKS request within the prompt-shutdown window")
	}

	select {
	case <-closed:
	case <-time.After(shutdownGuard):
		t.Fatal("Close did not drain the in-flight fetch within the prompt-shutdown window")
	}
	assert.Less(t, time.Since(closeStarted), 5*time.Second,
		"Close+drain must return via cancellation, not the 5s client timeout")

	select {
	case err := <-result:
		require.Error(t, err, "the request interrupted by shutdown must fail, never succeed")
	case <-time.After(5 * time.Second):
		t.Fatal("the in-flight Validate did not return after Close")
	}

	assert.Empty(t, rec.writes(),
		"a fetch canceled by shutdown must not write a JWKS")

	_, err := v.Validate(context.Background(), token)
	require.Error(t, err)
	assert.True(t, errors.Is(err, validator.ErrValidatorClosed),
		"Validate after Close must fail with ErrValidatorClosed; got %v", err)

	// Close is idempotent.
	require.NoError(t, v.Close())

	ci.release()
}
