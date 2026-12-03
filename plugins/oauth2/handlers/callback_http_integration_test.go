package handlers_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"golang.org/x/oauth2"

	corerepos "github.com/Authula/authula/core/repositories"
	coreservices "github.com/Authula/authula/core/services"
	internaltests "github.com/Authula/authula/internal/tests"
	"github.com/Authula/authula/models"
	"github.com/Authula/authula/plugins/oauth2/constants"
	"github.com/Authula/authula/plugins/oauth2/handlers"
	flowrepos "github.com/Authula/authula/plugins/oauth2/repositories"
	oauth2tests "github.com/Authula/authula/plugins/oauth2/tests"
	"github.com/Authula/authula/plugins/oauth2/types"
	"github.com/Authula/authula/plugins/oauth2/usecases"
	rootservices "github.com/Authula/authula/services"
	"github.com/Authula/authula/util"
)

// httpCallbackFixture wires the full callback stack against a real SQLite
// database: handler -> use case -> services -> bun repositories, with the real
// XChaCha20-Poly1305 token encryption in place.
type httpCallbackFixture struct {
	db            *bun.DB
	handler       *handlers.CallbackHandler
	accountRepo   corerepos.AccountRepository
	tokenRepo     corerepos.TokenRepository
	userService   rootservices.UserService
	flowStateRepo flowrepos.FlowStateRepository
	accountSvc    rootservices.AccountService
	provider      *oauth2tests.MockProvider
}

// encryptFailTokenRepository fails Encrypt once armed, simulating an
// encryption outage while keeping every other token operation real.
type encryptFailTokenRepository struct {
	corerepos.TokenRepository
	armed bool
	mu    sync.Mutex
}

func (r *encryptFailTokenRepository) Encrypt(token string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.armed {
		return "", errHTTPForcedEncryption
	}
	return r.TokenRepository.Encrypt(token)
}

var errHTTPForcedEncryption = errors.New("forced http encryption failure")

func newHTTPCallbackFixture(t *testing.T, tokenRepo corerepos.TokenRepository) *httpCallbackFixture {
	t.Helper()

	ctx := context.Background()
	db := internaltests.NewSQLiteIntegrationDB(t)

	for _, model := range []any{
		(*models.User)(nil),
		(*models.Account)(nil),
		(*models.Session)(nil),
		(*types.OAuthFlowState)(nil),
	} {
		_, err := db.NewCreateTable().Model(model).IfNotExists().Exec(ctx)
		require.NoError(t, err)
	}

	internaltests.EnsureOAuth2UniqueConstraints(t, db)

	accountRepo := corerepos.NewBunAccountRepository(db)
	userRepo := corerepos.NewBunUserRepository(db)
	sessionRepo := corerepos.NewBunSessionRepository(db)
	flowStateRepo := flowrepos.NewBunFlowStateRepository(db)

	userService := coreservices.NewUserService(userRepo, nil, &internaltests.MockLogger{})
	accountService := coreservices.NewAccountService(nil, accountRepo, tokenRepo, nil, &internaltests.MockLogger{})
	sessionService := coreservices.NewSessionService(sessionRepo, nil, nil, &internaltests.MockLogger{})
	tokenService := coreservices.NewTokenService(
		mustRealTokenRepo(t),
	)

	provider := &oauth2tests.MockProvider{
		ProviderName: "google",
		Token: &oauth2.Token{
			AccessToken:  "plain-access-token",
			RefreshToken: "plain-refresh-token",
			Expiry:       time.Now().Add(time.Hour),
		},
		UserInfo: &types.UserInfo{
			ProviderAccountID: "google-http-1",
			Email:             "http@example.com",
			EmailVerified:     true,
			Name:              "HTTP User",
		},
	}

	useCase := usecases.NewCallbackUseCase(
		&models.Config{Session: models.SessionConfig{ExpiresIn: time.Hour}},
		oauth2tests.NewRegistry(provider),
		&internaltests.MockLogger{},
		flowStateRepo,
		userService,
		accountService,
		sessionService,
		tokenService,
	)

	return &httpCallbackFixture{
		db:            db,
		handler:       &handlers.CallbackHandler{UseCase: useCase, Logger: &internaltests.MockLogger{}},
		accountRepo:   accountRepo,
		tokenRepo:     tokenRepo,
		userService:   userService,
		flowStateRepo: flowStateRepo,
		accountSvc:    accountService,
		provider:      provider,
	}
}

func mustRealTokenRepo(t *testing.T) corerepos.TokenRepository {
	t.Helper()
	repo, err := corerepos.NewCryptoTokenRepository(internaltests.MustDecodeKey(internaltests.EncryptionKeyOne), nil)
	require.NoError(t, err)
	return repo
}

func (f *httpCallbackFixture) seedFlowState(t *testing.T, state, binding, purpose string, userID *string) {
	t.Helper()

	_, err := f.flowStateRepo.Create(context.Background(), &types.OAuthFlowState{
		ID:        util.GenerateUUID(),
		StateHash: util.HashWithSalt(state, binding),
		Provider:  "google",
		Purpose:   purpose,
		UserID:    userID,
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	})
	require.NoError(t, err)
}

func (f *httpCallbackFixture) invokeCallback(t *testing.T, state, binding string, mutate func(*http.Request, *models.RequestContext)) *models.RequestContext {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback/google?code=code-1&state="+state, nil)
	req.SetPathValue("provider", "google")
	req.AddCookie(&http.Cookie{Name: constants.CookieFlowBinding, Value: binding})

	recorder := httptest.NewRecorder()
	reqCtx := &models.RequestContext{
		Request:        req,
		ResponseWriter: recorder,
		Values:         make(map[string]any),
	}
	if mutate != nil {
		mutate(req, reqCtx)
	}
	req = req.WithContext(models.NewContextWithRequestContext(req.Context(), reqCtx))
	reqCtx.Request = req

	f.handler.Handle()(recorder, req)
	return reqCtx
}

func accountRowsByID(t *testing.T, f *httpCallbackFixture, accountID string) []models.Account {
	t.Helper()

	var rows []models.Account
	err := f.db.NewSelect().Model(&rows).Where("account_id = ?", accountID).Scan(context.Background())
	require.NoError(t, err)
	return rows
}

func TestHTTPCallback_ConcurrentCallbacksConvergeOnSingleAccount(t *testing.T) {
	t.Parallel()

	f := newHTTPCallbackFixture(t, mustRealTokenRepo(t))

	const count = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(count)
	statuses := make([]int, count)

	for i := range count {
		state := "state-" + time.Duration(i).String() + "-" + util.GenerateUUID()
		binding := "binding-" + util.GenerateUUID()
		f.seedFlowState(t, state, binding, types.OAuthFlowPurposeLogin, nil)

		go func(i int, state, binding string) {
			defer wg.Done()
			<-start
			reqCtx := f.invokeCallback(t, state, binding, nil)
			statuses[i] = reqCtx.ResponseStatus
		}(i, state, binding)
	}
	close(start)
	wg.Wait()

	for i, status := range statuses {
		assert.Equalf(t, http.StatusOK, status, "callback %d must succeed", i)
	}

	rows := accountRowsByID(t, f, "google-http-1")
	require.Len(t, rows, 1, "concurrent callbacks must leave exactly one account row")

	stored, err := f.accountRepo.GetByProviderAndAccountID(context.Background(), "google", "google-http-1")
	require.NoError(t, err)
	require.NotNil(t, stored.AccessToken)
	decrypted, err := f.tokenRepo.Decrypt(*stored.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, "plain-access-token", decrypted)
}

func TestHTTPCallback_RepeatedCallbackUpdatesSameAccountAndPreservesOptionalFields(t *testing.T) {
	t.Parallel()

	f := newHTTPCallbackFixture(t, mustRealTokenRepo(t))

	state1, binding1 := "state-repeat-1", "binding-repeat-1"
	f.seedFlowState(t, state1, binding1, types.OAuthFlowPurposeLogin, nil)
	reqCtx := f.invokeCallback(t, state1, binding1, nil)
	require.Equal(t, http.StatusOK, reqCtx.ResponseStatus)

	rows := accountRowsByID(t, f, "google-http-1")
	require.Len(t, rows, 1)
	firstID := rows[0].ID

	// Second callback: the provider omits the refresh token this time, so the
	// stored refresh token must survive while the access token is replaced.
	f.provider.Token = &oauth2.Token{
		AccessToken: "second-plain-access-token",
		Expiry:      time.Now().Add(2 * time.Hour),
	}
	state2, binding2 := "state-repeat-2", "binding-repeat-2"
	f.seedFlowState(t, state2, binding2, types.OAuthFlowPurposeLogin, nil)
	reqCtx = f.invokeCallback(t, state2, binding2, nil)
	require.Equal(t, http.StatusOK, reqCtx.ResponseStatus)

	rows = accountRowsByID(t, f, "google-http-1")
	require.Len(t, rows, 1)
	assert.Equal(t, firstID, rows[0].ID)

	stored, err := f.accountRepo.GetByID(context.Background(), firstID)
	require.NoError(t, err)
	require.NotNil(t, stored.RefreshToken)
	decryptedRefresh, err := f.tokenRepo.Decrypt(*stored.RefreshToken)
	require.NoError(t, err)
	assert.Equal(t, "plain-refresh-token", decryptedRefresh, "omitted refresh token must be preserved")

	decryptedAccess, err := f.tokenRepo.Decrypt(*stored.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, "second-plain-access-token", decryptedAccess, "the new access token must overwrite the stored one")
}

func TestHTTPCallback_EncryptionFailureDoesNotCorruptStoredTokens(t *testing.T) {
	t.Parallel()

	failing := &encryptFailTokenRepository{TokenRepository: mustRealTokenRepo(t)}
	f := newHTTPCallbackFixture(t, failing)

	state1, binding1 := "state-enc-1", "binding-enc-1"
	f.seedFlowState(t, state1, binding1, types.OAuthFlowPurposeLogin, nil)
	reqCtx := f.invokeCallback(t, state1, binding1, nil)
	require.Equal(t, http.StatusOK, reqCtx.ResponseStatus)

	rows := accountRowsByID(t, f, "google-http-1")
	require.Len(t, rows, 1)
	snapshot, err := f.accountRepo.GetByID(context.Background(), rows[0].ID)
	require.NoError(t, err)

	// Arm an encryption outage and fire another callback for the same account.
	failing.armed = true
	state2, binding2 := "state-enc-2", "binding-enc-2"
	f.seedFlowState(t, state2, binding2, types.OAuthFlowPurposeLogin, nil)
	reqCtx = f.invokeCallback(t, state2, binding2, nil)
	assert.Equal(t, http.StatusInternalServerError, reqCtx.ResponseStatus)

	after, err := f.accountRepo.GetByID(context.Background(), snapshot.ID)
	require.NoError(t, err)
	assert.Equal(t, snapshot.AccessToken, after.AccessToken, "stored access token must be untouched after encryption failure")
	assert.Equal(t, snapshot.RefreshToken, after.RefreshToken)
	assert.Equal(t, snapshot.Scope, after.Scope)
	assert.Len(t, accountRowsByID(t, f, "google-http-1"), 1)
}

func TestHTTPCallback_OwnershipConflictReturns409AndKeepsTokens(t *testing.T) {
	t.Parallel()

	f := newHTTPCallbackFixture(t, mustRealTokenRepo(t))
	ctx := context.Background()

	// The OAuth2 identity is already attached to user-2.
	owner, err := f.userService.Create(ctx, "Owner", "owner@example.com", true, nil, nil)
	require.NoError(t, err)
	_, err = f.accountSvc.CreateOAuth2(ctx, owner.ID, "google-http-1", "google",
		"owner-access", ptrString("owner-refresh"), ptrTime(time.Now().Add(time.Hour)), nil, ptrString("owner-scope"))
	require.NoError(t, err)

	snapshot, err := f.accountRepo.GetByProviderAndAccountID(ctx, "google", "google-http-1")
	require.NoError(t, err)

	// A signed-in user-1 attempts to link the same provider identity.
	linker, err := f.userService.Create(ctx, "Linker", "linker@example.com", true, nil, nil)
	require.NoError(t, err)
	session, err := coreservices.NewSessionService(
		corerepos.NewBunSessionRepository(f.db), nil, nil, &internaltests.MockLogger{},
	).Create(ctx, linker.ID, "hashed-session", nil, nil, time.Hour)
	require.NoError(t, err)

	state, binding := "state-link", "binding-link"
	f.seedFlowState(t, state, binding, types.OAuthFlowPurposeLink, &linker.ID)

	reqCtx := f.invokeCallback(t, state, binding, func(_ *http.Request, rc *models.RequestContext) {
		rc.Actor = &models.Actor{ID: linker.ID, Type: models.ActorUser}
		rc.Values[models.ContextSessionID.String()] = session.ID
	})

	assert.Equal(t, http.StatusConflict, reqCtx.ResponseStatus)
	assert.Contains(t, string(reqCtx.ResponseBody), "account conflict")

	after, err := f.accountRepo.GetByID(ctx, snapshot.ID)
	require.NoError(t, err)
	assert.Equal(t, snapshot.AccessToken, after.AccessToken)
	assert.Equal(t, snapshot.RefreshToken, after.RefreshToken)
	assert.Equal(t, snapshot.Scope, after.Scope)
	assert.Equal(t, owner.ID, after.UserID)
	assert.Len(t, accountRowsByID(t, f, "google-http-1"), 1)
}

func TestHTTPCallback_EmailProviderAccountIDIsNormalizedAcrossCallbacks(t *testing.T) {
	t.Parallel()

	tokenRepo := mustRealTokenRepo(t)
	db := internaltests.NewSQLiteIntegrationDB(t)
	ctx := context.Background()

	for _, model := range []any{
		(*models.User)(nil),
		(*models.Account)(nil),
		(*models.Session)(nil),
		(*types.OAuthFlowState)(nil),
	} {
		_, err := db.NewCreateTable().Model(model).IfNotExists().Exec(ctx)
		require.NoError(t, err)
	}

	internaltests.EnsureOAuth2UniqueConstraints(t, db)

	accountRepo := corerepos.NewBunAccountRepository(db)
	userRepo := corerepos.NewBunUserRepository(db)
	sessionRepo := corerepos.NewBunSessionRepository(db)
	flowStateRepo := flowrepos.NewBunFlowStateRepository(db)

	userService := coreservices.NewUserService(userRepo, nil, &internaltests.MockLogger{})
	accountService := coreservices.NewAccountService(nil, accountRepo, tokenRepo, nil, &internaltests.MockLogger{})
	sessionService := coreservices.NewSessionService(sessionRepo, nil, nil, &internaltests.MockLogger{})

	emailProvider := models.AuthProviderEmail.String()
	provider := &oauth2tests.MockProvider{
		ProviderName: emailProvider,
		Token:        &oauth2.Token{AccessToken: "access-1", Expiry: time.Now().Add(time.Hour)},
		UserInfo: &types.UserInfo{
			ProviderAccountID: "  User@Example.COM  ",
			Email:             "user@example.com",
			EmailVerified:     true,
		},
	}
	useCase := usecases.NewCallbackUseCase(
		&models.Config{Session: models.SessionConfig{ExpiresIn: time.Hour}},
		oauth2tests.NewRegistry(provider),
		&internaltests.MockLogger{},
		flowStateRepo,
		userService,
		accountService,
		sessionService,
		coreservices.NewTokenService(tokenRepo),
	)
	handler := &handlers.CallbackHandler{UseCase: useCase, Logger: &internaltests.MockLogger{}}

	invoke := func(state, binding, providerAccountID string) *models.RequestContext {
		provider.UserInfo.ProviderAccountID = providerAccountID
		_, err := flowStateRepo.Create(ctx, &types.OAuthFlowState{
			ID:        util.GenerateUUID(),
			StateHash: util.HashWithSalt(state, binding),
			Provider:  emailProvider,
			Purpose:   types.OAuthFlowPurposeLogin,
			ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback/email?code=code-1&state="+state, nil)
		req.SetPathValue("provider", emailProvider)
		req.AddCookie(&http.Cookie{Name: constants.CookieFlowBinding, Value: binding})
		recorder := httptest.NewRecorder()
		reqCtx := &models.RequestContext{Request: req, ResponseWriter: recorder, Values: make(map[string]any)}
		req = req.WithContext(models.NewContextWithRequestContext(req.Context(), reqCtx))
		reqCtx.Request = req
		handler.Handle()(recorder, req)
		return reqCtx
	}

	first := invoke("state-email-1", "binding-email-1", "  User@Example.COM  ")
	require.Equal(t, http.StatusOK, first.ResponseStatus)

	second := invoke("state-email-2", "binding-email-2", "USER@EXAMPLE.COM")
	require.Equal(t, http.StatusOK, second.ResponseStatus)

	var rows []models.Account
	require.NoError(t, db.NewSelect().Model(&rows).Where("provider_id = ?", emailProvider).Scan(ctx))
	require.Len(t, rows, 1, "case/whitespace variants of one email must not split into two accounts")
	assert.Equal(t, "user@example.com", rows[0].AccountID)
}

func ptrString(v string) *string     { return &v }
func ptrTime(v time.Time) *time.Time { return &v }
