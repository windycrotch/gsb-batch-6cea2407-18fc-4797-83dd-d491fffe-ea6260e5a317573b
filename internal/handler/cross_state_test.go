package handler_test

// Pipeline-level crossing tests for the OIDC->STS path. The validator package
// proves verification invariants in isolation; these drive the REAL wiring
// (config.Provider + validator.TokenValidator + SelfExtractor +
// RequestProcessor) and assert the security outcomes the task cares about:
//
//   - JWKS outage / rate limiting during a flood denies every request and
//     never calls AssumeRole (no credentials can leak).
//   - A hot config swap landing while one old-generation request is parked
//     inside its JWKS fetch leaves the OLD generation in charge of that
//     request's authorization (and its single STS call), while every request
//     after the swap is decided by the new config and issues nothing.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boogy/aws-oidc-warden/internal/cache"
	"github.com/boogy/aws-oidc-warden/internal/config"
	"github.com/boogy/aws-oidc-warden/internal/handler"
	"github.com/boogy/aws-oidc-warden/internal/types"
	"github.com/boogy/aws-oidc-warden/internal/validator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crossPipelineIssuer is a counting local OIDC issuer with an optional gate
// that parks /jwks handlers until release.
type crossPipelineIssuer struct {
	srv     *httptest.Server
	url     string
	jwks    *types.JWKS
	gate    chan struct{}
	started chan struct{}

	block    atomic.Bool
	fail     atomic.Int32
	jwksHits atomic.Int64
	discHits atomic.Int64
	gateOnce sync.Once
}

func newCrossPipelineIssuer(t *testing.T, jwks *types.JWKS) *crossPipelineIssuer {
	t.Helper()
	h := &crossPipelineIssuer{
		jwks:    jwks,
		gate:    make(chan struct{}),
		started: make(chan struct{}, 64),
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
		if h.block.Load() {
			select {
			case <-h.gate:
			case <-r.Context().Done():
				return
			}
		}
		if status := h.fail.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(h.jwks)
	})
	h.srv = httptest.NewServer(mux)
	h.url = h.srv.URL
	t.Cleanup(h.srv.Close)
	return h
}

func (h *crossPipelineIssuer) release() {
	h.gateOnce.Do(func() { close(h.gate) })
}

func (h *crossPipelineIssuer) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for /jwks request to start")
	}
}

func crossPipelineKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return k
}

// TestCrossPipeline_OutageAndFloodNeverIssueCredentials drives concurrent
// requests at an issuer whose JWKS endpoint is down. All must fail at token
// validation; the fake STS consumer must record zero AssumeRole calls, and
// singleflight + the failure memo must bound the remote load.
func TestCrossPipeline_OutageAndFloodNeverIssueCredentials(t *testing.T) {
	silenceDefaultLogger(t)
	key := crossPipelineKey(t)
	ci := newCrossPipelineIssuer(t, &types.JWKS{Keys: []types.JSONWebKey{driftJWK("k1", &key.PublicKey)}})
	ci.fail.Store(http.StatusInternalServerError)

	cfg := driftGenA(ci.url)
	require.NoError(t, cfg.Validate())
	provider := config.NewStaticProvider(cfg)
	tv := validator.NewTokenValidator(provider, cache.NewMemoryCache())
	t.Cleanup(func() { _ = tv.Close() })
	extractor := validator.NewSelfExtractor(tv)
	consumer := &driftConsumer{}
	proc := handler.NewRequestProcessor(provider, consumer, extractor, nil, "cross-outage")

	token := driftSignToken(t, key, "k1", ci.url, "aud-v1")
	const workers = 16
	var wg sync.WaitGroup
	var failures atomic.Int64
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			_, err := proc.ProcessRequest(context.Background(),
				&handler.RequestData{Token: token, Role: driftAllowedRole},
				validator.ExtractionInput{Token: token},
				"cross-outage-req", noopLogger())
			if err != nil {
				failures.Add(1)
				assert.True(t, errors.Is(err, handler.ErrTokenValidationFailed),
					"outage must surface as token validation failure, got %v", err)
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, workers, failures.Load())

	consumer.mu.Lock()
	calls := append([]driftCall(nil), consumer.calls...)
	consumer.mu.Unlock()
	assert.Empty(t, calls, "no STS credentials may be issued while JWKS verification fails")
	assert.EqualValues(t, 1, ci.jwksHits.Load(),
		"concurrent cold failures coalesce into one upstream JWKS request")

	// A immediate retry is absorbed by the failure memo and adds no remote hit.
	_, err := proc.ProcessRequest(context.Background(),
		&handler.RequestData{Token: token, Role: driftAllowedRole},
		validator.ExtractionInput{Token: token},
		"cross-outage-retry", noopLogger())
	require.Error(t, err)
	assert.EqualValues(t, 1, ci.jwksHits.Load())
	consumer.mu.Lock()
	assert.Empty(t, consumer.calls)
	consumer.mu.Unlock()
}

// TestCrossPipeline_ReloadInterleaveOwnsOutcome is the end-to-end version of
// objective 2: one generation-A request is parked inside its JWKS fetch while
// the provider swaps to generation B (audience rotated, role mapping
// retired). The parked request must be authorized AND issue credentials
// under A (exactly one STS call); every request after the swap is decided by
// B and issues nothing.
func TestCrossPipeline_ReloadInterleaveOwnsOutcome(t *testing.T) {
	silenceDefaultLogger(t)
	key := crossPipelineKey(t)
	ci := newCrossPipelineIssuer(t, &types.JWKS{Keys: []types.JSONWebKey{driftJWK("k1", &key.PublicKey)}})
	ci.block.Store(true)

	base := driftGenA(ci.url)
	require.NoError(t, base.Validate())

	var payload atomic.Pointer[[]byte]
	v1Payload := driftGenAJSON(ci.url)
	payload.Store(&v1Payload)
	provider := config.NewProvider(base, 0, "json", func(context.Context) ([]byte, error) {
		return *payload.Load(), nil
	})
	require.NoError(t, provider.Refresh(context.Background()))

	tv := validator.NewTokenValidator(provider, cache.NewMemoryCache())
	t.Cleanup(func() { _ = tv.Close() })
	extractor := validator.NewSelfExtractor(tv)
	consumer := &driftConsumer{}
	proc := handler.NewRequestProcessor(provider, consumer, extractor, nil, "cross-reload")

	tokenV1 := driftSignToken(t, key, "k1", ci.url, "aud-v1")
	type procResult struct {
		creds *handler.IssuedCredentials
		err   error
	}
	resultCh := make(chan procResult, 1)
	go func() {
		creds, err := proc.ProcessRequest(context.Background(),
			&handler.RequestData{Token: tokenV1, Role: driftAllowedRole},
			validator.ExtractionInput{Token: tokenV1},
			"cross-old-inflight", noopLogger())
		resultCh <- procResult{creds: creds, err: err}
	}()
	ci.waitStarted(t)

	// Hot swap to generation B while the old request is mid-fetch.
	v2 := driftGenBJSON(ci.url)
	payload.Store(&v2)
	require.NoError(t, provider.Refresh(context.Background()))

	ci.release()
	var old procResult
	select {
	case old = <-resultCh:
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight generation-A request did not finish after JWKS release")
	}
	require.NoError(t, old.err, "the in-flight request must be decided by its pinned generation A")
	require.NotNil(t, old.creds, "generation A authorizes and issues credentials")

	consumer.mu.Lock()
	calls := append([]driftCall(nil), consumer.calls...)
	consumer.mu.Unlock()
	require.Len(t, calls, 1, "only the pinned old-generation request may reach AssumeRole")
	assert.Equal(t, driftAllowedRole, calls[0].role)

	// Post-swap request carrying the old audience is rejected at validation.
	_, err := proc.ProcessRequest(context.Background(),
		&handler.RequestData{Token: tokenV1, Role: driftAllowedRole},
		validator.ExtractionInput{Token: tokenV1},
		"cross-after-v1-aud", noopLogger())
	require.Error(t, err)
	assert.True(t, errors.Is(err, handler.ErrTokenValidationFailed), "got %v", err)

	// Post-swap request carrying the new audience authenticates but generation
	// B retired the role mapping, so authorization denies and no STS call happens.
	tokenV2 := driftSignToken(t, key, "k1", ci.url, "aud-v2")
	_, err = proc.ProcessRequest(context.Background(),
		&handler.RequestData{Token: tokenV2, Role: driftAllowedRole},
		validator.ExtractionInput{Token: tokenV2},
		"cross-after-v2-authz", noopLogger())
	require.Error(t, err)
	assert.True(t, errors.Is(err, handler.ErrRoleNotPermitted), "got %v", err)

	consumer.mu.Lock()
	calls = append([]driftCall(nil), consumer.calls...)
	consumer.mu.Unlock()
	assert.Len(t, calls, 1, "new-generation denials must not issue credentials")
	assert.Equal(t, driftAllowedRole, calls[0].role)

	// The whole interleaving produced a single JWKS fetch for the parked request;
	// later validations reuse its cached keys.
	assert.EqualValues(t, 1, ci.jwksHits.Load())
}
