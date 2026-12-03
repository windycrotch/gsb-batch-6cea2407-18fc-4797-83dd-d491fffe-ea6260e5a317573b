// Copyright 2026 The Casdoor Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package casdoorsdk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// refreshFakeServer is a fake Casdoor server that records everything the SDK does: the API
// requests (with their Authorization header and body) and the refresh-token requests.
type refreshFakeServer struct {
	*httptest.Server

	apiRequests     chan apiCall
	refreshRequests chan refreshCall

	refreshCount      atomic.Int32
	apiCount          atomic.Int32
	refreshStatus     atomic.Int32
	refreshBody       atomic.Value // string returned by the token endpoint
	returnRTOnRefresh atomic.Bool  // whether the token response carries a refresh token

	blockMu       sync.Mutex
	blockCond     *sync.Cond
	refreshesOpen bool
}

type apiCall struct {
	auth string
	body string
}

type refreshCall struct {
	refreshToken string
}

func newRefreshFakeServer(t *testing.T) *refreshFakeServer {
	t.Helper()

	s := &refreshFakeServer{
		apiRequests:     make(chan apiCall, 256),
		refreshRequests: make(chan refreshCall, 256),
		refreshesOpen:   true,
	}
	s.blockCond = sync.NewCond(&s.blockMu)
	s.refreshStatus.Store(http.StatusOK)
	s.refreshBody.Store("")
	s.returnRTOnRefresh.Store(true)

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/login/oauth/refresh_token":
			body, _ := io.ReadAll(r.Body)
			s.refreshCount.Add(1)
			s.refreshRequests <- refreshCall{refreshToken: parseFormValue(string(body), "refresh_token")}

			// optional blocking, used to keep a renewal in flight for concurrency tests
			s.blockMu.Lock()
			for !s.refreshesOpen {
				s.blockCond.Wait()
			}
			s.blockMu.Unlock()
			status := int(s.refreshStatus.Load())
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if custom := s.refreshBody.Load(); custom != nil && custom.(string) != "" {
				_, _ = io.WriteString(w, custom.(string))
				return
			}
			if status != http.StatusOK {
				if status == http.StatusBadRequest || status == http.StatusUnauthorized ||
					status == http.StatusForbidden {
					_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
				} else {
					_, _ = io.WriteString(w, `{"error":"server_error","error_description":"temporary failure"}`)
				}
				return
			}
			rtField := ""
			if s.returnRTOnRefresh.Load() {
				rtField = `,"refresh_token":"new-refresh-token"`
			}
			_, _ = io.WriteString(w,
				`{"access_token":"new-access-token","token_type":"Bearer","expires_in":3600`+rtField+`}`)

		default:
			body, _ := io.ReadAll(r.Body)
			s.apiCount.Add(1)
			s.apiRequests <- apiCall{auth: r.Header.Get("Authorization"), body: string(body)}

			auth := r.Header.Get("Authorization")
			if auth == "Bearer expired-access-token" || auth == "Bearer rejected-access-token" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"status":"error","msg":"Unauthorized"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"ok","msg":"","data":"hello"}`)
		}
	}))

	t.Cleanup(s.Server.Close)
	// unblock any renewal still waiting when the test ends, so its handler can finish
	t.Cleanup(s.unblockRefreshes)
	return s
}

// blockRefreshes makes refresh-token handlers wait until unblockRefreshes() is called, so a
// test can keep a renewal in flight while exercising concurrent callers and cancellation.
func (s *refreshFakeServer) blockRefreshes() {
	s.blockMu.Lock()
	s.refreshesOpen = false
	s.blockMu.Unlock()
}

// unblockRefreshes lets all pending and future refresh-token handlers return immediately.
func (s *refreshFakeServer) unblockRefreshes() {
	s.blockMu.Lock()
	s.refreshesOpen = true
	s.blockCond.Broadcast()
	s.blockMu.Unlock()
}

func parseFormValue(form, key string) string {
	prefix := key + "="
	for i := 0; i+len(prefix) <= len(form); i++ {
		if (i == 0 || form[i-1] == '&') && form[i:i+len(prefix)] == prefix {
			end := i + len(prefix)
			for end < len(form) && form[end] != '&' {
				end++
			}
			return form[i+len(prefix) : end]
		}
	}
	return ""
}

// waitUntil polls cond until it becomes true, failing the test after a deadline. It keeps the
// concurrency tests deterministic without relying on arbitrary sleeps.
func waitUntil(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Timed out waiting for %s", what)
}

func expiredUserToken() *oauth2.Token {
	return &oauth2.Token{
		AccessToken:  "expired-access-token",
		RefreshToken: "old-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-time.Minute),
	}
}

func validUserToken() *oauth2.Token {
	return &oauth2.Token{
		AccessToken:  "valid-access-token",
		RefreshToken: "old-refresh-token",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}
}

// TestAutoRefreshBeforeRequest checks that an expired access token is renewed before the API
// request is even sent, and that every later request reuses the renewed token.
func TestAutoRefreshBeforeRequest(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("Failed to call the API after the renewal: %v", err)
	}

	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected exactly 1 refresh, got %d", got)
	}
	select {
	case call := <-server.refreshRequests:
		if call.refreshToken != "old-refresh-token" {
			t.Fatalf("Unexpected refresh token: %q", call.refreshToken)
		}
	default:
		t.Fatal("No refresh request was recorded")
	}
	select {
	case call := <-server.apiRequests:
		if call.auth != "Bearer new-access-token" {
			t.Fatalf("The renewed token was not used on the API request: %q", call.auth)
		}
	default:
		t.Fatal("No API request was recorded")
	}

	// a second request must reuse the new token without another renewal
	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("Failed the second API call: %v", err)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("The token was renewed %d times, expected still 1", got)
	}
	if got := userClient.GetUserToken().AccessToken; got != "new-access-token" {
		t.Fatalf("The client did not adopt the renewed token: %q", got)
	}
}

// TestRefreshAfterServerRejection covers a token that looks valid locally (no expiry known) but
// is rejected by the server as expired: the request is retried once with the renewed token.
func TestRefreshAfterServerRejection(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	// zero expiry: the SDK cannot know the token is dead until the server says so
	token := &oauth2.Token{AccessToken: "rejected-access-token", RefreshToken: "old-refresh-token"}
	userClient := c.WithUserToken(token)

	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("Expected the retried request to succeed: %v", err)
	}

	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected exactly 1 refresh, got %d", got)
	}
	if got := server.apiCount.Load(); got != 2 {
		t.Fatalf("Expected the rejected request and one retry, got %d API calls", got)
	}
	first := <-server.apiRequests
	second := <-server.apiRequests
	if first.auth != "Bearer rejected-access-token" || second.auth != "Bearer new-access-token" {
		t.Fatalf("Unexpected tokens on the two attempts: %q then %q", first.auth, second.auth)
	}
}

// TestConcurrentSingleRefresh makes many goroutines hit an expired-token client at once. The
// renewal must happen exactly once and every goroutine must succeed with the same new token.
func TestConcurrentSingleRefresh(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.blockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	const goroutines = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			<-start
			_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
			errs <- err
		}()
	}

	close(start)
	// wait until the single renewal is in flight, so every goroutine is parked on it before
	// the renewal is allowed to finish
	waitUntil(t, func() bool { return server.refreshCount.Load() == 1 }, "the renewal to start")
	server.unblockRefreshes()
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("A concurrent request failed: %v", err)
		}
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected a single renewal for %d concurrent requests, got %d", goroutines, got)
	}
	if got := server.apiCount.Load(); got != goroutines {
		t.Fatalf("Expected %d API requests, got %d", goroutines, got)
	}
	for i := 0; i < goroutines; i++ {
		call := <-server.apiRequests
		if call.auth != "Bearer new-access-token" {
			t.Fatalf("A concurrent request did not use the renewed token: %q", call.auth)
		}
	}
}

// TestTransientRefreshFailureKeepsClientUsable checks that a failed renewal returns a
// recognizable error, does not leave the client in a fake "renewed" state, and can be retried
// successfully once the token endpoint works again.
func TestTransientRefreshFailureKeepsClientUsable(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.refreshStatus.Store(http.StatusInternalServerError)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
	if !errors.Is(err, ErrTokenRefreshFailed) {
		t.Fatalf("Expected ErrTokenRefreshFailed, got %v", err)
	}
	if got := server.apiCount.Load(); got != 0 {
		t.Fatalf("No API request should be sent with a known-expired token, got %d", got)
	}
	if got := userClient.GetUserToken().AccessToken; got != "expired-access-token" {
		t.Fatalf("The client must keep its old token after a failed renewal, got %q", got)
	}

	// the failure is transient: a later request retries the renewal and succeeds
	server.refreshStatus.Store(http.StatusOK)
	server.unblockRefreshes()

	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("Expected the retry to succeed: %v", err)
	}
	if got := userClient.GetUserToken().AccessToken; got != "new-access-token" {
		t.Fatalf("The renewed token was not adopted after the retry: %q", got)
	}
}

// TestInvalidRefreshTokenFailsFast checks that a dead refresh token makes the client
// unavailable: the first call returns ErrRefreshTokenInvalid and every later call fails
// immediately, without consuming the refresh token again.
func TestInvalidRefreshTokenFailsFast(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.refreshStatus.Store(http.StatusBadRequest)

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	for i := 0; i < 3; i++ {
		_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
		if !errors.Is(err, ErrRefreshTokenInvalid) {
			t.Fatalf("Call %d: expected ErrRefreshTokenInvalid, got %v", i+1, err)
		}
	}

	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("The dead refresh token was consumed %d times, expected only 1", got)
	}
	if got := server.apiCount.Load(); got != 0 {
		t.Fatalf("An unavailable client must not call the API, got %d calls", got)
	}

	// providing a fresh token revives the client
	server.refreshStatus.Store(http.StatusOK)
	server.unblockRefreshes()
	revived := c.WithUserToken(validUserToken())
	if _, err := revived.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("The client with a new token should work again: %v", err)
	}
}

// TestCasdoorStyleErrorPayloadIsInvalidRefreshToken covers Casdoor's way of rejecting a
// refresh token: HTTP 200 with an "error: ..." access token in the JSON payload.
func TestCasdoorStyleErrorPayloadIsInvalidRefreshToken(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.refreshBody.Store(`{"access_token":"error: Unauthorized","token_type":"Bearer"}`)

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
	if !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("Expected ErrRefreshTokenInvalid for an error-payload, got %v", err)
	}
	if _, err = userClient.DoGetBytesRaw(server.URL + "/api/get-account"); !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("The client should stay unavailable, got %v", err)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected 1 refresh attempt, got %d", got)
	}
}

// TestContextCancellationDuringRefresh verifies that cancelling the context of a request that
// is waiting for a renewal ends that request with a cancellation error, while the renewal
// itself and the token state used by the other goroutines stay intact.
func TestContextCancellationDuringRefresh(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.blockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	ctx, cancel := context.WithCancel(context.Background())
	canceledClient := userClient.WithContext(ctx)

	canceledErr := make(chan error, 1)
	go func() {
		_, err := canceledClient.DoGetBytesRaw(server.URL + "/api/get-account")
		canceledErr <- err
	}()

	// a second, uncancelled caller waits on the very same renewal
	backgroundErr := make(chan error, 1)
	go func() {
		_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
		backgroundErr <- err
	}()

	// wait until the single renewal is in flight, then cancel only the first caller
	waitUntil(t, func() bool { return server.refreshCount.Load() == 1 }, "the renewal to start")
	cancel()

	select {
	case err := <-canceledErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("The cancelled request did not return")
	}

	// the cancellation must not have killed the shared renewal: let it finish and check that
	// the other goroutine succeeds with the renewed token
	server.unblockRefreshes()
	select {
	case err := <-backgroundErr:
		if err != nil {
			t.Fatalf("The uncancelled request should have succeeded: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("The uncancelled request did not return")
	}

	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected exactly 1 renewal despite the cancellation, got %d", got)
	}

	// the token state must not be polluted: a later request reuses the renewed token directly
	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("A later request failed after the cancelled renewal wait: %v", err)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("The renewed state was lost, the token was refreshed %d times", got)
	}
}

// TestContextDeadlineDuringRefresh checks the timeout variant of the cancellation behavior.
func TestContextDeadlineDuringRefresh(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.blockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := userClient.WithContext(ctx).DoGetBytesRaw(server.URL + "/api/get-account")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Expected context.DeadlineExceeded, got %v", err)
	}

	server.unblockRefreshes()
	// after the timeout, the (still running) renewal eventually completes and the shared
	// client becomes usable again without a second renewal
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if server.refreshCount.Load() == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected 1 renewal to complete, got %d", got)
	}
	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("The client should recover after the timed-out wait: %v", err)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected no extra renewal, got %d", got)
	}
}

// TestStaticAccessTokenIsNeverRenewed guarantees the historical WithAccessToken() behavior:
// an explicit access token is sent as-is, an expiration error is returned to the caller and
// the refresh endpoint is never involved.
func TestStaticAccessTokenIsNeverRenewed(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	staticClient := c.WithAccessToken("rejected-access-token")

	_, err := staticClient.DoGetBytesRaw(server.URL + "/api/get-account")
	if err == nil {
		t.Fatal("Expected the expired-token error to be returned to the caller")
	}
	if got := server.refreshCount.Load(); got != 0 {
		t.Fatalf("A static access token must not be refreshed, got %d refreshes", got)
	}
	call := <-server.apiRequests
	if call.auth != "Bearer rejected-access-token" {
		t.Fatalf("The static token was not used as-is: %q", call.auth)
	}

	// detaching a WithUserToken() client via WithAccessToken() also disables auto-renewal
	userClient := c.WithUserToken(expiredUserToken()).WithAccessToken("rejected-access-token")
	if userClient.tokens != nil {
		t.Fatal("WithAccessToken() must detach the token manager")
	}
	_, err = userClient.DoGetBytesRaw(server.URL + "/api/get-account")
	if err == nil {
		t.Fatal("Expected the expired-token error on the detached client")
	}
	if got := server.refreshCount.Load(); got != 0 {
		t.Fatalf("The detached client triggered a refresh, got %d", got)
	}
}

// TestApplicationAuthIsUnchanged checks that a client without a user token keeps using the
// application's Basic Auth and never attempts a renewal.
func TestApplicationAuthIsUnchanged(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")

	if _, err := c.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("The application call failed: %v", err)
	}
	if got := server.refreshCount.Load(); got != 0 {
		t.Fatalf("An application client must never refresh, got %d refreshes", got)
	}
	call := <-server.apiRequests
	if !strings.HasPrefix(call.auth, "Basic ") {
		t.Fatalf("Unexpected application auth header: %q", call.auth)
	}

	// a 401 on an application client is returned as the ordinary status error, not a renewal
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer failing.Close()
	if _, err := c.DoGetBytesRaw(failing.URL + "/api/get-account"); err == nil {
		t.Fatal("Expected the 401 to be returned as an error")
	}
}

// TestWithContextSharesTokenState checks that copies made with WithContext() take part in the
// same single-flight renewal and observe the same renewed token.
func TestWithContextSharesTokenState(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())
	ctxClient := userClient.WithContext(context.Background())

	if ctxClient.tokens != userClient.tokens {
		t.Fatal("WithContext() must share the token manager with the source client")
	}
	if _, err := ctxClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("The contextualized client failed: %v", err)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected 1 renewal, got %d", got)
	}
	// the original client sees the token renewed through its contextualized copy
	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("The original client failed: %v", err)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("The two copies did not share the renewed state, got %d refreshes", got)
	}
}

// TestPostRetryReplaysBody verifies that a POST rejected for an expired token is replayed
// after the renewal with the very same body and content type.
func TestPostRetryReplaysBody(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	// a token without expiry, rejected on the first attempt by the fake server
	token := &oauth2.Token{AccessToken: "rejected-access-token", RefreshToken: "old-refresh-token"}
	userClient := c.WithUserToken(token)

	body := []byte(`{"name":"alice"}`)
	if _, err := userClient.DoPostBytesRaw(server.URL+"/api/add-user", "application/json", bytes.NewReader(body)); err != nil {
		t.Fatalf("The retried POST failed: %v", err)
	}
	if got := server.refreshCount.Load(); got != 1 {
		t.Fatalf("Expected 1 renewal, got %d", got)
	}
	first := <-server.apiRequests
	second := <-server.apiRequests
	if first.body != string(body) || second.body != string(body) {
		t.Fatalf("The POST body was not replayed: %q then %q", first.body, second.body)
	}
	if first.auth != "Bearer rejected-access-token" || second.auth != "Bearer new-access-token" {
		t.Fatalf("Unexpected tokens on the POST attempts: %q then %q", first.auth, second.auth)
	}
}

// TestRefreshTokenRotation verifies that the new refresh token is stored and used on the next
// renewal, and that an omitted refresh token falls back to the previous one.
func TestRefreshTokenRotation(t *testing.T) {
	t.Run("new refresh token is stored", func(t *testing.T) {
		server := newRefreshFakeServer(t)
		server.unblockRefreshes()

		c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
		userClient := c.WithUserToken(expiredUserToken())

		if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
			t.Fatalf("First renewal failed: %v", err)
		}
		<-server.refreshRequests // first renewal used the old token

		// force a second renewal by expiring the current token through the manager
		mgr := userClient.tokens
		mgr.mu.Lock()
		mgr.current.Expiry = time.Now().Add(-time.Minute)
		mgr.mu.Unlock()

		if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
			t.Fatalf("Second renewal failed: %v", err)
		}
		second := <-server.refreshRequests
		if second.refreshToken != "new-refresh-token" {
			t.Fatalf("The rotated refresh token was not used: %q", second.refreshToken)
		}
	})

	t.Run("omitted refresh token is reused", func(t *testing.T) {
		server := newRefreshFakeServer(t)
		server.unblockRefreshes()
		server.returnRTOnRefresh.Store(false)

		c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
		userClient := c.WithUserToken(expiredUserToken())

		if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
			t.Fatalf("First renewal failed: %v", err)
		}
		<-server.refreshRequests

		mgr := userClient.tokens
		mgr.mu.Lock()
		mgr.current.Expiry = time.Now().Add(-time.Minute)
		mgr.mu.Unlock()

		if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
			t.Fatalf("Second renewal failed: %v", err)
		}
		second := <-server.refreshRequests
		if second.refreshToken != "old-refresh-token" {
			t.Fatalf("The previous refresh token should be reused, got %q", second.refreshToken)
		}
	})
}

// TestDoGetResponseWrapsRenewalErrors checks that the high-level helpers surface the sentinel
// renewal errors instead of a generic message.
func TestDoGetResponseWrapsRenewalErrors(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.refreshStatus.Store(http.StatusBadRequest)

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	if _, err := userClient.DoGetResponse(server.URL + "/api/get-account"); !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("Expected ErrRefreshTokenInvalid from DoGetResponse, got %v", err)
	}
}

// TestForbiddenTokenMessageTriggersRefresh covers Casdoor's typical expiration response:
// HTTP 403 whose message mentions an expired/invalid token. It must still trigger one renewal
// and a successful retry.
func TestForbiddenTokenMessageTriggersRefresh(t *testing.T) {
	var apiCount, refreshCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login/oauth/refresh_token" {
			refreshCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"new-access-token","token_type":"Bearer","refresh_token":"new-refresh-token","expires_in":3600}`)
			return
		}

		apiCount.Add(1)
		if r.Header.Get("Authorization") == "Bearer rejected-access-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"status":"error","msg":"Please sign in first, your access token has expired"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","msg":""}`)
	}))
	defer server.Close()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(&oauth2.Token{AccessToken: "rejected-access-token", RefreshToken: "old-refresh-token"})

	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("Expected the retried request to succeed: %v", err)
	}
	if got := refreshCount.Load(); got != 1 {
		t.Fatalf("Expected 1 renewal, got %d", got)
	}
	if got := apiCount.Load(); got != 2 {
		t.Fatalf("Expected 2 API calls (rejected + retry), got %d", got)
	}
}

// TestForbiddenNonTokenErrorIsNotRetried makes sure an ordinary permission-denied 403 is not
// mistaken for an expired token: the error is returned and no renewal happens.
func TestForbiddenNonTokenErrorIsNotRetried(t *testing.T) {
	var apiCount, refreshCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login/oauth/refresh_token" {
			refreshCount.Add(1)
			return
		}

		apiCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"status":"error","msg":"You are not allowed to modify this resource"}`)
	}))
	defer server.Close()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(validUserToken())

	_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
	if err == nil || err.Error() != "You are not allowed to modify this resource" {
		t.Fatalf("Expected the permission error to be returned as-is, got %v", err)
	}
	if got := refreshCount.Load(); got != 0 {
		t.Fatalf("A permission error must not trigger a renewal, got %d", got)
	}
	if got := apiCount.Load(); got != 1 {
		t.Fatalf("Expected exactly one API call without retry, got %d", got)
	}
}

// TestConcurrentValidTokenNeverRefreshes verifies that heavy concurrent use of a still-valid
// token never starts a renewal and every request carries the same token.
func TestConcurrentValidTokenNeverRefreshes(t *testing.T) {
	server := newRefreshFakeServer(t)

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(validUserToken())

	const goroutines, perGoroutine = 30, 5
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, goroutines*perGoroutine)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < perGoroutine; j++ {
				_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
				errs <- err
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("A request with a valid token failed: %v", err)
		}
	}

	if got := server.refreshCount.Load(); got != 0 {
		t.Fatalf("A valid token must never be renewed, got %d refreshes", got)
	}
	want := goroutines * perGoroutine
	if got := server.apiCount.Load(); got != int32(want) {
		t.Fatalf("Expected %d API calls, got %d", want, got)
	}
	for i := 0; i < want; i++ {
		call := <-server.apiRequests
		if call.auth != "Bearer valid-access-token" {
			t.Fatalf("A request did not use the valid token: %q", call.auth)
		}
	}
}

// TestRepeatedExpiryCyclesUnderConcurrency drives two independent expiry cycles, each hit by
// several goroutines: every cycle must produce exactly one renewal and the rotated refresh
// token must be used on the second cycle.
func TestRepeatedExpiryCyclesUnderConcurrency(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.blockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	const goroutines = 8

	// start the first burst while the renewal is deliberately held back
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, goroutines)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			<-start
			_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
			errs <- err
		}()
	}
	close(start)

	waitUntil(t, func() bool { return server.refreshCount.Load() == 1 }, "the first renewal to start")
	server.unblockRefreshes()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("A concurrent request failed: %v", err)
		}
	}

	first := <-server.refreshRequests
	if first.refreshToken != "old-refresh-token" {
		t.Fatalf("Unexpected refresh token on the first cycle: %q", first.refreshToken)
	}
	if got := server.apiCount.Load(); got != goroutines {
		t.Fatalf("Expected %d API calls in the first cycle, got %d", goroutines, got)
	}

	// expire the renewed token to force a second cycle, and hit it concurrently again
	mgr := userClient.tokens
	mgr.mu.Lock()
	mgr.current.Expiry = time.Now().Add(-time.Minute)
	mgr.mu.Unlock()

	errs2 := make(chan error, goroutines)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
			errs2 <- err
		}()
	}
	wg.Wait()
	close(errs2)
	for err := range errs2 {
		if err != nil {
			t.Fatalf("A concurrent request failed in the second cycle: %v", err)
		}
	}

	second := <-server.refreshRequests
	if second.refreshToken != "new-refresh-token" {
		t.Fatalf("The rotated refresh token was not used on the second cycle: %q", second.refreshToken)
	}
	if got := server.refreshCount.Load(); got != 2 {
		t.Fatalf("Expected 2 renewals in total, got %d", got)
	}
	if got := server.apiCount.Load(); got != 2*goroutines {
		t.Fatalf("Expected %d API calls, got %d", 2*goroutines, got)
	}
}

// TestNilAndRefreshlessToken verifies the boundary inputs of WithUserToken(): a nil token and
// a token without a refresh token both fail with recognizable renewal errors rather than
// panicking, and a refresh-less failure does not mark the client permanently unavailable.
func TestNilAndRefreshlessToken(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()
	server.refreshStatus.Store(http.StatusBadRequest)

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")

	t.Run("nil token does not panic", func(t *testing.T) {
		userClient := c.WithUserToken(nil)
		_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
		if !errors.Is(err, ErrRefreshTokenInvalid) {
			t.Fatalf("Expected ErrRefreshTokenInvalid for a nil token, got %v", err)
		}
	})

	t.Run("token without a refresh token is permanently unavailable", func(t *testing.T) {
		userClient := c.WithUserToken(&oauth2.Token{AccessToken: ""})
		for i := 0; i < 2; i++ {
			_, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account")
			if !errors.Is(err, ErrRefreshTokenInvalid) {
				t.Fatalf("Call %d: expected ErrRefreshTokenInvalid without a refresh token, got %v", i+1, err)
			}
		}
		if got := server.refreshCount.Load(); got != 0 {
			t.Fatalf("A client without a refresh token must not hit the token endpoint, got %d calls", got)
		}
	})

	t.Run("a transient endpoint failure is retriable once it recovers", func(t *testing.T) {
		flakyServer := newRefreshFakeServer(t)
		flakyServer.unblockRefreshes()
		flakyServer.refreshStatus.Store(http.StatusInternalServerError)

		flakyClient := NewClient(flakyServer.URL, "clientId", "clientSecret", "", "casbin", "app").
			WithUserToken(expiredUserToken())

		_, err := flakyClient.DoGetBytesRaw(flakyServer.URL + "/api/get-account")
		if !errors.Is(err, ErrTokenRefreshFailed) {
			t.Fatalf("Expected ErrTokenRefreshFailed, got %v", err)
		}

		// the client kept its old token and retries the renewal once the endpoint recovers
		flakyServer.refreshStatus.Store(http.StatusOK)
		if _, err = flakyClient.DoGetBytesRaw(flakyServer.URL + "/api/get-account"); err != nil {
			t.Fatalf("Expected the retriable client to recover, got %v", err)
		}
		if got := flakyClient.GetUserToken().AccessToken; got != "new-access-token" {
			t.Fatalf("Unexpected renewed token: %q", got)
		}
	})
}

// TestGetUserTokenSnapshots checks that GetUserToken() returns an independent snapshot.
func TestGetUserTokenSnapshots(t *testing.T) {
	server := newRefreshFakeServer(t)
	server.unblockRefreshes()

	c := NewClient(server.URL, "clientId", "clientSecret", "", "casbin", "app")
	userClient := c.WithUserToken(expiredUserToken())

	before := userClient.GetUserToken()
	if before.AccessToken != "expired-access-token" || before.RefreshToken != "old-refresh-token" {
		t.Fatalf("Unexpected initial snapshot: %+v", before)
	}
	before.AccessToken = "mutated-by-caller"

	if _, err := userClient.DoGetBytesRaw(server.URL + "/api/get-account"); err != nil {
		t.Fatalf("The renewal failed: %v", err)
	}

	after := userClient.GetUserToken()
	if after.AccessToken != "new-access-token" || after.RefreshToken != "new-refresh-token" {
		t.Fatalf("The snapshot does not reflect the renewed token: %+v", after)
	}
	// mutating the earlier snapshot must not have touched the manager's state
	if userClient.GetUserToken().AccessToken != "new-access-token" {
		t.Fatal("The manager state was affected by a caller mutation of a snapshot")
	}

	// non-managing clients report no token
	if got := c.WithAccessToken("static").GetUserToken(); got != nil {
		t.Fatalf("Expected nil token on a static client, got %+v", got)
	}
	if got := c.GetUserToken(); got != nil {
		t.Fatalf("Expected nil token on an application client, got %+v", got)
	}
}
