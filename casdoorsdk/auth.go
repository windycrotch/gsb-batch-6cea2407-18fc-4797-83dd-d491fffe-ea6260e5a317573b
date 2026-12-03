// Copyright 2021 The Casdoor Authors. All Rights Reserved.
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
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// Sentinel errors returned when an API call fails because the user's access token had to be
// renewed and the renewal did not succeed. They can be checked with errors.Is() so that the
// callers can distinguish an expired/invalid user token from an ordinary API error:
//
//	userClient := client.WithUserToken(token)
//	_, err := userClient.GetUsers()
//	switch {
//	case errors.Is(err, casdoorsdk.ErrRefreshTokenInvalid):
//		// the user must sign in again
//	case errors.Is(err, casdoorsdk.ErrTokenRefreshFailed):
//		// a transient failure, the same call can be retried later
//	}
var (
	// ErrTokenRefreshFailed is returned when the access token was expired and the attempt to
	// renew it failed for a transient reason (network error, the token endpoint returned an
	// unexpected response, ...). The client keeps its previous token state, so a later request
	// may try to renew the token again.
	ErrTokenRefreshFailed = errors.New("failed to refresh the OAuth access token")

	// ErrRefreshTokenInvalid is returned when the refresh token itself is expired or revoked.
	// The client then stays unavailable: every subsequent request fails fast with this error
	// without consuming the refresh token again, until a new token is provided via
	// WithUserToken().
	ErrRefreshTokenInvalid = errors.New("the OAuth refresh token is invalid or expired")
)

// tokenRefreshSkew is the safety margin applied to the access token expiry time: a token that
// expires within this window is treated as already expired, so that a request never leaves the
// client with a token that dies in flight.
const tokenRefreshSkew = 10 * time.Second

// AuthConfig is the core configuration.
// The first step to use this SDK is to use the InitConfig function to initialize the global authConfig.
type AuthConfig struct {
	Endpoint         string
	ClientId         string
	ClientSecret     string
	Certificate      string
	OrganizationName string
	ApplicationName  string
}

type Client struct {
	AuthConfig
	CustomHeaders map[string]string
	// AccessToken is the user's access token. If it's not empty, all the API requests
	// sent by this client will be authenticated as the user who owns the access token
	// (via the "Authorization: Bearer" header), instead of as the application itself
	// (via the client ID and client secret's Basic Auth).
	// Use WithAccessToken() to get such a client.
	AccessToken string

	// tokens is present only on clients created with WithUserToken(). It holds the user's
	// access/refresh tokens and coordinates their automatic renewal. It is shared by all the
	// copies of the client made with WithContext(), so that every goroutine using the same
	// user client renews the token at most once and shares the result. WithAccessToken()
	// deliberately detaches it to preserve the static access-token behavior.
	tokens *tokenManager

	ctx context.Context
}

// tokenManager keeps the user's OAuth tokens and makes sure that, when the access token has to
// be renewed, the renewal happens exactly once: concurrent callers wait for the same in-flight
// renewal and reuse its result instead of each consuming the refresh token on their own.
type tokenManager struct {
	client *Client

	mu         sync.Mutex
	cond       *sync.Cond
	current    *oauth2.Token
	refreshing bool
	// unavailable is set once the refresh token turns out to be expired or revoked. From that
	// point on getToken() fails fast instead of trying to renew the token again.
	unavailable bool
	refreshErr  error
}

// HttpClient interface has the method required to use a type as custom http client.
// The net/*http.Client type satisfies this interface.
type HttpClient interface {
	Do(*http.Request) (*http.Response, error)
}

type Response struct {
	Status string      `json:"status"`
	Msg    string      `json:"msg"`
	Sub    string      `json:"sub"`
	Name   string      `json:"name"`
	Data   interface{} `json:"data"`
	Data2  interface{} `json:"data2"`
	Data3  interface{} `json:"data3"`
}

// client is a shared http Client.
var client HttpClient = &http.Client{}
var globalClient *Client

func InitConfig(endpoint string, clientId string, clientSecret string, certificate string, organizationName string, applicationName string) {
	globalClient = NewClient(endpoint, clientId, clientSecret, certificate, organizationName, applicationName)
}

func NewClient(endpoint string, clientId string, clientSecret string, certificate string, organizationName string, applicationName string) *Client {
	return NewClientWithConf(
		&AuthConfig{
			Endpoint:         endpoint,
			ClientId:         clientId,
			ClientSecret:     clientSecret,
			Certificate:      certificate,
			OrganizationName: organizationName,
			ApplicationName:  applicationName,
		})
}

func NewClientWithConf(config *AuthConfig) *Client {
	return &Client{
		AuthConfig:    *config,
		CustomHeaders: make(map[string]string),
	}
}

// WithAccessToken returns a copy of the client that calls all the Casdoor APIs as the user
// who owns the given access token, rather than as the application. The access token is the
// user's OAuth access token returned by GetOAuthToken(), RefreshOAuthToken(),
// GetOAuthTokenByPassword() or ImpersonateUser().
// The returned client is independent from the original one, so the original client keeps
// using the application's client ID and client secret, and it's safe to create one client
// per user request:
//
//	token, err := client.GetOAuthToken(code, state)
//	user, err := client.WithAccessToken(token.AccessToken).GetUserByAccessToken()
//
// The access token is used as-is: it is not renewed when it expires. To get a client that
// renews the access token automatically, use WithUserToken() with the whole OAuth token.
//
// Note that the APIs are still subject to Casdoor's permission check, so a non-admin user
// can only access their own data.
func (c *Client) WithAccessToken(accessToken string) *Client {
	newClient := c.clone()
	// An explicitly provided access token keeps its historical, static behavior: it is never
	// auto-renewed, even when the source client managed a full user token.
	newClient.tokens = nil
	newClient.AccessToken = accessToken
	return newClient
}

// WithUserToken returns a copy of the client that calls all the Casdoor APIs as the user who
// owns the given OAuth token, and renews the user's access token automatically:
//
//	token, err := client.GetOAuthToken(code, state)
//	userClient := client.WithUserToken(token)
//	users, err := userClient.GetUsers()
//
// When the access token is (about to be) expired, or the server rejects a request because it
// is expired, the client exchanges the user's refresh token for a new token and retries the
// request with it, instead of returning the expiration error to the caller. The renewal is
// coordinated across all the copies of the returned client (including the ones obtained with
// WithContext()): when several goroutines need a new token at the same time, the refresh
// happens exactly once and every goroutine reuses the same new token, so the refresh token is
// consumed only once.
//
// If the refresh token itself is expired or revoked, the client becomes unavailable and all
// subsequent calls fail fast with ErrRefreshTokenInvalid until a new token is provided.
//
// The AccessToken field of the returned client only keeps the token that was passed in: renewed
// tokens live inside the client and are used automatically. Call GetUserToken() to read the
// current token (including any rotated refresh token) after a renewal.
func (c *Client) WithUserToken(token *oauth2.Token) *Client {
	if token == nil {
		token = &oauth2.Token{}
	}

	// own the token so later mutations by the caller cannot race with the manager
	tokenCopy := *token

	newClient := c.clone()
	newClient.tokens = newTokenManager(c, &tokenCopy)
	newClient.AccessToken = tokenCopy.AccessToken
	return newClient
}

// WithContext returns a copy of the client that sends all the Casdoor API requests with the
// given context, so they can be cancelled or bounded by a deadline:
//
//	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
//	defer cancel()
//	users, err := client.WithContext(ctx).GetUsers()
//
// Like WithAccessToken(), the original client is not affected. On a client created with
// WithUserToken(), the context also bounds the token renewal request: cancelling it while a
// renewal is in progress fails only this call, while the renewal and the token state used by
// the other goroutines are left untouched.
func (c *Client) WithContext(ctx context.Context) *Client {
	newClient := c.clone()
	newClient.ctx = ctx
	return newClient
}

// GetUserToken returns a copy of the OAuth token currently held by a client created with
// WithUserToken(), including the token obtained after an automatic renewal (and any rotated
// refresh token). It returns nil on a client created with NewClient() or WithAccessToken(),
// which do not manage a refresh token. It does not trigger a renewal.
func (c *Client) GetUserToken() *oauth2.Token {
	if c.tokens == nil {
		return nil
	}

	c.tokens.mu.Lock()
	defer c.tokens.mu.Unlock()

	if c.tokens.current == nil {
		return nil
	}

	tokenCopy := *c.tokens.current
	return &tokenCopy
}

func (c *Client) clone() *Client {
	customHeaders := make(map[string]string, len(c.CustomHeaders))
	for key, value := range c.CustomHeaders {
		customHeaders[key] = value
	}

	return &Client{
		AuthConfig:    c.AuthConfig,
		CustomHeaders: customHeaders,
		AccessToken:   c.AccessToken,
		// The token manager is intentionally shared, so every copy of a WithUserToken() client
		// takes part in the same single-flight renewal and sees the same renewed tokens.
		tokens: c.tokens,
		ctx:    c.ctx,
	}
}

func (c *Client) getContext() context.Context {
	if c.ctx == nil {
		return context.Background()
	}

	return c.ctx
}

// SetHttpClient sets custom http Client.
func SetHttpClient(httpClient HttpClient) {
	client = httpClient
}

// OAuthOption is a function type for configuring OAuth requests.
type OAuthOption func(*oauthOptions)

// oauthOptions holds configuration options for OAuth operations.
type oauthOptions struct {
	httpClient *http.Client
}

// WithHTTPClient sets a custom http client for oauth operations.
func WithHTTPClient(httpClient *http.Client) OAuthOption {
	return func(opts *oauthOptions) {
		opts.httpClient = httpClient
	}
}

// getOAuthConfig returns the OAuth config, tokenAction is the action of the token API,
// like "access_token" or "refresh_token"
func (c *Client) getOAuthConfig(tokenAction string) oauth2.Config {
	return oauth2.Config{
		ClientID:     c.ClientId,
		ClientSecret: c.ClientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:   fmt.Sprintf("%s/api/login/oauth/authorize", c.Endpoint),
			TokenURL:  fmt.Sprintf("%s/api/login/oauth/%s", c.Endpoint, tokenAction),
			AuthStyle: oauth2.AuthStyleInParams,
		},
		// RedirectURL: redirectUri,
		Scopes: nil,
	}
}

func (c *Client) getOAuthContext(opts ...OAuthOption) context.Context {
	options := &oauthOptions{}
	for _, opt := range opts {
		opt(options)
	}

	ctx := c.getContext()
	if options.httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, options.httpClient)
	}

	return ctx
}

// checkOAuthToken converts the "error: xxx" access token returned by the Casdoor server into a real error
func checkOAuthToken(token *oauth2.Token, err error) (*oauth2.Token, error) {
	if err != nil {
		return token, err
	}

	if strings.HasPrefix(token.AccessToken, "error:") {
		return nil, errors.New(strings.TrimPrefix(token.AccessToken, "error: "))
	}

	return token, nil
}

// GetOAuthToken gets the pivotal and necessary secret to interact with the Casdoor server
func (c *Client) GetOAuthToken(code string, state string, opts ...OAuthOption) (*oauth2.Token, error) {
	config := c.getOAuthConfig("access_token")

	token, err := config.Exchange(c.getOAuthContext(opts...), code)
	return checkOAuthToken(token, err)
}

// RefreshOAuthToken refreshes the OAuth token
func (c *Client) RefreshOAuthToken(refreshToken string, opts ...OAuthOption) (*oauth2.Token, error) {
	config := c.getOAuthConfig("refresh_token")

	token, err := config.TokenSource(c.getOAuthContext(opts...), &oauth2.Token{RefreshToken: refreshToken}).Token()
	return checkOAuthToken(token, err)
}

// GetOAuthTokenByPassword gets the OAuth token via the "password" grant type, i.e., the
// "Resource Owner Password Credentials Grant" of OAuth 2.0. The "password" grant type
// must be enabled in the application's "Grant types" in Casdoor.
// The username is the user's name inside the application's organization, like "alice"
// instead of "my-org/alice".
func (c *Client) GetOAuthTokenByPassword(username string, password string, opts ...OAuthOption) (*oauth2.Token, error) {
	config := c.getOAuthConfig("access_token")

	token, err := config.PasswordCredentialsToken(c.getOAuthContext(opts...), username, password)
	return checkOAuthToken(token, err)
}

// ImpersonateUser gets an OAuth token which acts as the given user, so that an admin can
// call the APIs on behalf of the user, without knowing the user's own password. It's the
// SDK equivalent of the "Impersonation" button in Casdoor's Web UI.
// The masterPassword is the "Master password" of the user's organization, it needs to be
// set in Casdoor first: "Organizations" -> Edit the organization -> "Master password".
// See: https://casdoor.org/docs/user/impersonation
func (c *Client) ImpersonateUser(username string, masterPassword string, opts ...OAuthOption) (*oauth2.Token, error) {
	return c.GetOAuthTokenByPassword(username, masterPassword, opts...)
}

func newTokenManager(c *Client, token *oauth2.Token) *tokenManager {
	m := &tokenManager{
		client:  c,
		current: token,
	}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// isExpired reports whether the access token can no longer be used for a new request. A token
// without an expiry time is considered valid until the server says otherwise.
func isTokenExpired(token *oauth2.Token) bool {
	if token == nil || token.AccessToken == "" {
		return true
	}

	if token.Expiry.IsZero() {
		return false
	}

	return !token.Expiry.Add(-tokenRefreshSkew).After(time.Now())
}

// getToken returns an access token that can authenticate a request, renewing it first when it
// is (about to be) expired. When a renewal is already in flight, the call waits for it and
// reuses its result instead of consuming the refresh token a second time.
//
// The given context only bounds the wait of this caller: cancelling it fails this call without
// interrupting the renewal or changing the token state shared with the other goroutines.
func (m *tokenManager) getToken(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.unavailable {
		return "", m.refreshErr
	}

	if !m.refreshing && !isTokenExpired(m.current) {
		return m.current.AccessToken, nil
	}

	if m.refreshing {
		return m.waitForRefresh(ctx)
	}

	return m.startRefresh(ctx)
}

// refreshAfterRejectedRequest renews the token after the server rejected the request that used
// staleToken. If another goroutine has already renewed the token in the meantime, the fresh
// token is returned without another renewal, so the refresh token is never consumed twice.
func (m *tokenManager) refreshAfterRejectedRequest(ctx context.Context, staleToken string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.unavailable {
		return "", m.refreshErr
	}

	if m.refreshing {
		return m.waitForRefresh(ctx)
	}

	if m.current.AccessToken != staleToken {
		// another goroutine already swapped in a new token: reuse it.
		if isTokenExpired(m.current) {
			return m.startRefresh(ctx)
		}
		return m.current.AccessToken, nil
	}

	return m.startRefresh(ctx)
}

// waitForRefresh waits for the in-flight renewal to finish. It must be called with m.mu held.
func (m *tokenManager) waitForRefresh(ctx context.Context) (string, error) {
	// A watcher that wakes up the cond waiters once the caller's context is done. It only
	// broadcasts: the renewal itself keeps running with its own context, so cancelling one
	// request never corrupts the token state used by the other requests.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			m.cond.Broadcast()
		case <-stop:
		}
	}()

	for m.refreshing {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		m.cond.Wait()
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}

	if m.unavailable || m.refreshErr != nil {
		return "", m.refreshErr
	}

	return m.current.AccessToken, nil
}

// startRefresh runs the renewal and broadcasts the outcome to the waiting goroutines. It must
// be called with m.mu held and only when no renewal is in flight.
func (m *tokenManager) startRefresh(ctx context.Context) (string, error) {
	m.refreshing = true
	m.refreshErr = nil
	refreshToken := m.current.RefreshToken

	go m.doRefresh(refreshToken)

	return m.waitForRefresh(ctx)
}

// doRefresh performs the actual refresh-token exchange outside of the mutex.
func (m *tokenManager) doRefresh(refreshToken string) {
	newToken, err := m.client.exchangeRefreshToken(refreshToken)

	m.mu.Lock()
	defer m.mu.Unlock()

	m.refreshing = false
	if err != nil {
		m.refreshErr = err
		if errors.Is(err, ErrRefreshTokenInvalid) {
			// the refresh token can no longer be used: fail every later request fast instead
			// of retrying forever.
			m.unavailable = true
		}
	} else {
		if newToken.RefreshToken == "" {
			// some providers keep issuing the same refresh token only on the first response.
			newToken.RefreshToken = refreshToken
		}
		m.current = newToken
		m.refreshErr = nil
	}
	m.cond.Broadcast()
}

// exchangeRefreshToken calls the Casdoor token endpoint with the user's refresh token. It runs
// without the caller's request context: a single request being cancelled must not abort a
// renewal that other goroutines are also waiting for.
func (c *Client) exchangeRefreshToken(refreshToken string) (*oauth2.Token, error) {
	config := c.getOAuthConfig("refresh_token")
	token, err := config.TokenSource(context.Background(), &oauth2.Token{RefreshToken: refreshToken}).Token()
	if err != nil {
		if isInvalidRefreshTokenError(err) {
			return nil, fmt.Errorf("%w: %v", ErrRefreshTokenInvalid, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrTokenRefreshFailed, err)
	}

	if strings.HasPrefix(token.AccessToken, "error:") {
		// Casdoor signals a rejected refresh token with an "error: ..." payload.
		return nil, fmt.Errorf("%w: %s", ErrRefreshTokenInvalid,
			strings.TrimPrefix(token.AccessToken, "error: "))
	}

	return token, nil
}

// isInvalidRefreshTokenError tells a dead refresh token (the user must sign in again) apart
// from a transient failure of the token endpoint (the renewal may be retried later).
func isInvalidRefreshTokenError(err error) bool {
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) {
		switch retrieveErr.Response.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			return true
		}
	}

	body := strings.ToLower(err.Error())
	return strings.Contains(body, "invalid_grant") ||
		strings.Contains(body, "invalid refresh token") ||
		strings.Contains(body, "refresh token is expired") ||
		strings.Contains(body, "refresh token has expired") ||
		strings.Contains(body, "refresh token is not set")
}
