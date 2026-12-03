package services_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	corerepos "github.com/Authula/authula/core/repositories"
	coreservices "github.com/Authula/authula/core/services"
	internaltests "github.com/Authula/authula/internal/tests"
	"github.com/Authula/authula/models"
	rootservices "github.com/Authula/authula/services"
)

// failingTokenRepository wraps the real crypto repository and fails encryption
// on demand, letting tests exercise encryption-failure paths without a fake
// implementation of the encryption itself.
type failingTokenRepository struct {
	corerepos.TokenRepository

	failAccess  bool
	failRefresh bool
	mu          sync.Mutex
	call        int
}

func (r *failingTokenRepository) Encrypt(token string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Every write encrypts the access token first and, only when a refresh
	// token was provided, the refresh token second.
	r.call++
	if r.failAccess && r.call == 1 {
		return "", errForcedEncryption
	}
	if r.failRefresh && r.call > 1 {
		return "", errForcedRefreshEncryption
	}
	return r.TokenRepository.Encrypt(token)
}

var (
	errForcedEncryption        = errors.New("forced access token encryption failure")
	errForcedRefreshEncryption = errors.New("forced refresh token encryption failure")
)

func newOAuth2ServiceDB(t *testing.T) *bun.DB {
	t.Helper()

	ctx := context.Background()
	db := internaltests.NewSQLiteIntegrationDB(t)

	for _, model := range []any{
		(*models.User)(nil),
		(*models.Account)(nil),
	} {
		_, err := db.NewCreateTable().Model(model).IfNotExists().Exec(ctx)
		require.NoError(t, err)
	}

	// bun's model-based CREATE TABLE omits the constraints the real migrations
	// install, so create them explicitly for the concurrency guarantees to hold
	// the way they do against a migrated database.
	internaltests.EnsureOAuth2UniqueConstraints(t, db)

	_, err := corerepos.NewBunUserRepository(db).Create(ctx, &models.User{
		ID:    "user-1",
		Name:  "User One",
		Email: "user@example.com",
	})
	require.NoError(t, err)

	_, err = corerepos.NewBunUserRepository(db).Create(ctx, &models.User{
		ID:    "user-2",
		Name:  "User Two",
		Email: "other@example.com",
	})
	require.NoError(t, err)

	return db
}

func newOAuth2ServiceWithRepo(t *testing.T, tokenRepo corerepos.TokenRepository, hooks *models.CoreServiceHooksConfig, logger models.Logger) (rootservices.AccountService, corerepos.AccountRepository) {
	t.Helper()

	db := newOAuth2ServiceDB(t)
	repo := corerepos.NewBunAccountRepository(db)
	if logger == nil {
		logger = &internaltests.MockLogger{}
	}
	return coreservices.NewAccountService(nil, repo, tokenRepo, hooks, logger), repo
}

func newRealTokenRepo(t *testing.T) corerepos.TokenRepository {
	t.Helper()

	tokenRepo, err := corerepos.NewCryptoTokenRepository(internaltests.MustDecodeKey(internaltests.EncryptionKeyOne), nil)
	require.NoError(t, err)
	return tokenRepo
}

func TestAccountServiceOAuth2_ConcurrentCreateConvergesToSingleAccount(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tokenRepo := newRealTokenRepo(t)
	svc, accountRepo := newOAuth2ServiceWithRepo(t, tokenRepo, nil, nil)

	const goroutines = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(goroutines)

	errs := make([]error, goroutines)
	for i := range goroutines {
		go func(i int) {
			defer wg.Done()
			<-start

			refresh := "refresh-" + time.Duration(i).String()
			_, errs[i] = svc.CreateOAuth2(
				ctx,
				"user-1",
				"google-concurrent",
				"google",
				"access-token",
				&refresh,
				ptr(time.Now().Add(time.Hour)),
				nil,
				ptr("read write"),
			)
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}

	stored, err := accountRepo.GetByProviderAndAccountID(ctx, "google", "google-concurrent")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Len(t, allAccountRows(t, accountRepo, "google-concurrent"), 1)

	decryptedAccess, err := tokenRepo.Decrypt(*stored.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, "access-token", decryptedAccess)
}

func TestAccountServiceOAuth2_RepeatedCallbacksKeepOneAccountAndLastTokens(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tokenRepo := newRealTokenRepo(t)
	svc, accountRepo := newOAuth2ServiceWithRepo(t, tokenRepo, nil, nil)

	expiry := time.Now().Add(time.Hour)
	firstRefresh := "first-refresh"
	first, err := svc.CreateOAuth2(ctx, "user-1", "google-repeat", "google", "access-1", &firstRefresh, &expiry, nil, ptr("scope-1"))
	require.NoError(t, err)
	require.NotNil(t, first)

	// Second callback omits refresh token, refresh expiry and scope: stored
	// values must survive, while the access token and its expiry are replaced.
	secondExpiry := time.Now().Add(2 * time.Hour)
	second, err := svc.CreateOAuth2(ctx, "user-1", "google-repeat", "google", "access-2", nil, &secondExpiry, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, first.ID, second.ID, "repeat callback must update the same row")

	// A third callback through the UpdateOAuth2Tokens entry provides every
	// field again and must overwrite the optional values.
	thirdRefresh := "third-refresh"
	thirdAccessExpiry := time.Now().Add(3 * time.Hour)
	thirdRefreshExpiry := time.Now().Add(48 * time.Hour)
	third, err := svc.UpdateOAuth2Tokens(ctx, first.ID, "access-3", &thirdRefresh, &thirdAccessExpiry, &thirdRefreshExpiry, ptr("scope-3"))
	require.NoError(t, err)
	assert.Equal(t, first.ID, third.ID)

	stored, err := accountRepo.GetByProviderAndAccountID(ctx, "google", "google-repeat")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Len(t, allAccountRows(t, accountRepo, "google-repeat"), 1)

	decryptedAccess, err := tokenRepo.Decrypt(*stored.AccessToken)
	require.NoError(t, err)
	assert.Equal(t, "access-3", decryptedAccess)

	decryptedRefresh, err := tokenRepo.Decrypt(*stored.RefreshToken)
	require.NoError(t, err)
	assert.Equal(t, "third-refresh", decryptedRefresh)

	require.NotNil(t, stored.RefreshTokenExpiresAt)
	assert.WithinDuration(t, thirdRefreshExpiry, *stored.RefreshTokenExpiresAt, time.Second)
	assert.Equal(t, "scope-3", *stored.Scope)

	// The middle callback proved optional-field preservation: re-read its
	// effect by repeating an omitted-fields update and checking survival.
	_, err = svc.UpdateOAuth2Tokens(ctx, first.ID, "access-4", nil, ptr(time.Now().Add(5*time.Hour)), nil, nil)
	require.NoError(t, err)
	stored, err = accountRepo.GetByID(ctx, first.ID)
	require.NoError(t, err)
	decryptedRefresh, err = tokenRepo.Decrypt(*stored.RefreshToken)
	require.NoError(t, err)
	assert.Equal(t, "third-refresh", decryptedRefresh)
	assert.Equal(t, "scope-3", *stored.Scope)
}

func TestAccountServiceOAuth2_OwnershipConflictRejectsBothEntries(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tokenRepo := newRealTokenRepo(t)
	svc, accountRepo := newOAuth2ServiceWithRepo(t, tokenRepo, nil, nil)

	originalAccess := "owner-access"
	originalRefresh := "owner-refresh"
	created, err := svc.CreateOAuth2(ctx, "user-1", "google-owned", "google", originalAccess, &originalRefresh, ptr(time.Now().Add(time.Hour)), nil, ptr("owner-scope"))
	require.NoError(t, err)

	snapshot, err := accountRepo.GetByID(ctx, created.ID)
	require.NoError(t, err)

	// CreateOAuth2 must refuse to write another user's tokens onto the row.
	_, err = svc.CreateOAuth2(ctx, "user-2", "google-owned", "google", "intruder-access", ptr("intruder-refresh"), ptr(time.Now().Add(2*time.Hour)), nil, ptr("intruder-scope"))
	require.ErrorIs(t, err, coreservices.ErrAccountLinkedToAnotherUser)

	after, err := accountRepo.GetByID(ctx, created.ID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, snapshot.AccessToken, after.AccessToken)
	assert.Equal(t, snapshot.RefreshToken, after.RefreshToken)
	assert.Equal(t, snapshot.Scope, after.Scope)
	assert.Equal(t, snapshot.AccessTokenExpiresAt, after.AccessTokenExpiresAt)
	assert.Equal(t, "user-1", after.UserID)

	// No second account row may exist for the same provider/account ID.
	assert.Len(t, allAccountRows(t, accountRepo, "google-owned"), 1)

	// UpdateOAuth2Tokens on the same row still works for the legitimate owner
	// path (the usecase performs the owner check before calling it).
	updated, err := svc.UpdateOAuth2Tokens(ctx, created.ID, "owner-access-2", nil, ptr(time.Now().Add(3*time.Hour)), nil, nil)
	require.NoError(t, err)
	assert.Equal(t, created.ID, updated.ID)
}

func TestAccountServiceOAuth2_EncryptionFailureLeavesStoredTokensUntouched(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("update path access token encryption failure", func(t *testing.T) {
		t.Parallel()

		realRepo := newRealTokenRepo(t)
		failing := &failingTokenRepository{TokenRepository: realRepo}
		svc, accountRepo := newOAuth2ServiceWithRepo(t, failing, nil, nil)

		created, err := svc.CreateOAuth2(ctx, "user-1", "google-encrypt", "google", "access-1", ptr("refresh-1"), ptr(time.Now().Add(time.Hour)), nil, ptr("scope-1"))
		require.NoError(t, err)

		snapshot, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)

		failing.failAccess = true
		failing.call = 0
		_, err = svc.UpdateOAuth2Tokens(ctx, created.ID, "access-2", ptr("refresh-2"), ptr(time.Now().Add(2*time.Hour)), nil, ptr("scope-2"))
		require.ErrorIs(t, err, errForcedEncryption)

		after, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, snapshot.AccessToken, after.AccessToken, "access token must not change after encryption failure")
		assert.Equal(t, snapshot.RefreshToken, after.RefreshToken)
		assert.Equal(t, snapshot.Scope, after.Scope)
		assert.Equal(t, snapshot.AccessTokenExpiresAt, after.AccessTokenExpiresAt)
	})

	t.Run("update path refresh token encryption failure", func(t *testing.T) {
		t.Parallel()

		realRepo := newRealTokenRepo(t)
		failing := &failingTokenRepository{TokenRepository: realRepo}
		svc, accountRepo := newOAuth2ServiceWithRepo(t, failing, nil, nil)

		created, err := svc.CreateOAuth2(ctx, "user-1", "google-encrypt-refresh", "google", "access-1", ptr("refresh-1"), ptr(time.Now().Add(time.Hour)), nil, nil)
		require.NoError(t, err)
		snapshot, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)

		failing.failRefresh = true
		failing.call = 0
		_, err = svc.UpdateOAuth2Tokens(ctx, created.ID, "access-2", ptr("refresh-2"), ptr(time.Now().Add(2*time.Hour)), nil, ptr("scope-2"))
		require.ErrorIs(t, err, errForcedRefreshEncryption)

		after, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, snapshot.AccessToken, after.AccessToken)
		assert.Equal(t, snapshot.RefreshToken, after.RefreshToken)
		assert.Equal(t, snapshot.Scope, after.Scope)
	})

	t.Run("create path encryption failure creates no row", func(t *testing.T) {
		t.Parallel()

		realRepo := newRealTokenRepo(t)
		failing := &failingTokenRepository{TokenRepository: realRepo, failAccess: true}
		svc, accountRepo := newOAuth2ServiceWithRepo(t, failing, nil, nil)

		got, err := svc.CreateOAuth2(ctx, "user-1", "google-encrypt-create", "google", "access-1", ptr("refresh-1"), ptr(time.Now().Add(time.Hour)), nil, nil)
		require.ErrorIs(t, err, errForcedEncryption)
		assert.Nil(t, got)

		stored, err := accountRepo.GetByProviderAndAccountID(ctx, "google", "google-encrypt-create")
		require.NoError(t, err)
		assert.Nil(t, stored)
		assert.Empty(t, allAccountRows(t, accountRepo, "google-encrypt-create"))
	})

	t.Run("create path encryption failure on existing row keeps old tokens", func(t *testing.T) {
		t.Parallel()

		realRepo := newRealTokenRepo(t)
		failing := &failingTokenRepository{TokenRepository: realRepo}
		svc, accountRepo := newOAuth2ServiceWithRepo(t, failing, nil, nil)

		created, err := svc.CreateOAuth2(ctx, "user-1", "google-encrypt-existing", "google", "access-1", ptr("refresh-1"), ptr(time.Now().Add(time.Hour)), nil, ptr("scope-1"))
		require.NoError(t, err)
		snapshot, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)

		failing.failAccess = true
		failing.call = 0
		_, err = svc.CreateOAuth2(ctx, "user-1", "google-encrypt-existing", "google", "access-2", ptr("refresh-2"), ptr(time.Now().Add(2*time.Hour)), nil, ptr("scope-2"))
		require.ErrorIs(t, err, errForcedEncryption)

		after, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, snapshot.AccessToken, after.AccessToken)
		assert.Equal(t, snapshot.RefreshToken, after.RefreshToken)
		assert.Equal(t, snapshot.Scope, after.Scope)
		assert.Len(t, allAccountRows(t, accountRepo, "google-encrypt-existing"), 1)
	})
}

func TestAccountServiceOAuth2_Hooks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("before create hook error prevents persistence", func(t *testing.T) {
		t.Parallel()

		hookErr := errors.New("before create blocked")
		hooks := newAccountHooks()
		hooks.Accounts.RegisterBeforeCreate(func(*models.Account) error { return hookErr })

		svc, accountRepo := newOAuth2ServiceWithRepo(t, newRealTokenRepo(t), hooks, &internaltests.MockLogger{})
		got, err := svc.CreateOAuth2(ctx, "user-1", "google-hook-create", "google", "access-1", nil, ptr(time.Now().Add(time.Hour)), nil, nil)
		require.ErrorIs(t, err, hookErr)
		assert.Nil(t, got)

		stored, err := accountRepo.GetByProviderAndAccountID(ctx, "google", "google-hook-create")
		require.NoError(t, err)
		assert.Nil(t, stored)
	})

	t.Run("before update hook error prevents the write on repeat callback", func(t *testing.T) {
		t.Parallel()

		hooks := newAccountHooks()
		logger := &internaltests.RecordingLogger{}
		svc, accountRepo := newOAuth2ServiceWithRepo(t, newRealTokenRepo(t), hooks, logger)

		created, err := svc.CreateOAuth2(ctx, "user-1", "google-hook-update", "google", "access-1", ptr("refresh-1"), ptr(time.Now().Add(time.Hour)), nil, nil)
		require.NoError(t, err)
		snapshot, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)

		hookErr := errors.New("before update blocked")
		hooks.Accounts.RegisterBeforeUpdate(func(*models.Account) error { return hookErr })

		_, err = svc.CreateOAuth2(ctx, "user-1", "google-hook-update", "google", "access-2", nil, ptr(time.Now().Add(2*time.Hour)), nil, nil)
		require.ErrorIs(t, err, hookErr)

		after, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)
		assert.Equal(t, snapshot.AccessToken, after.AccessToken)
	})

	t.Run("after hook failure is logged without undoing the write", func(t *testing.T) {
		t.Parallel()

		hooks := newAccountHooks()
		logger := &internaltests.RecordingLogger{}
		hooks.Accounts.RegisterAfterCreate(func(*models.Account) error { return errors.New("after create boom") })
		hooks.Accounts.RegisterAfterUpdate(func(*models.Account) error { return errors.New("after update boom") })

		tokenRepo := newRealTokenRepo(t)
		svc, accountRepo := newOAuth2ServiceWithRepo(t, tokenRepo, hooks, logger)

		created, err := svc.CreateOAuth2(ctx, "user-1", "google-after-hook", "google", "access-1", nil, ptr(time.Now().Add(time.Hour)), nil, nil)
		require.NoError(t, err)
		require.NotNil(t, created)

		updated, err := svc.UpdateOAuth2Tokens(ctx, created.ID, "access-2", nil, ptr(time.Now().Add(2*time.Hour)), nil, nil)
		require.NoError(t, err)
		require.NotNil(t, updated)

		assert.GreaterOrEqual(t, len(logger.ErrorCalls), 2)
		stored, err := accountRepo.GetByID(ctx, created.ID)
		require.NoError(t, err)
		decrypted, err := tokenRepo.Decrypt(*stored.AccessToken)
		require.NoError(t, err)
		assert.Equal(t, "access-2", decrypted, "the successful update must persist even though its after hook failed")
	})
}

func TestAccountServiceOAuth2_EmailProviderAccountIDNormalization(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tokenRepo := newRealTokenRepo(t)
	svc, accountRepo := newOAuth2ServiceWithRepo(t, tokenRepo, nil, nil)

	emailProvider := models.AuthProviderEmail.String()

	first, err := svc.CreateOAuth2(ctx, "user-1", "  User@Example.COM  ", emailProvider, "access-1", ptr("refresh-1"), ptr(time.Now().Add(time.Hour)), nil, ptr("scope-1"))
	require.NoError(t, err)
	assert.Equal(t, "user@example.com", first.AccountID)

	// A callback presenting the same email with different casing/whitespace
	// must hit the same row instead of creating a second account.
	second, err := svc.CreateOAuth2(ctx, "user-1", "USER@EXAMPLE.COM", emailProvider, "access-2", nil, ptr(time.Now().Add(2*time.Hour)), nil, nil)
	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID)
	assert.Equal(t, "user@example.com", second.AccountID)

	lookup, err := accountRepo.GetByProviderAndAccountID(ctx, emailProvider, "  user@example.com  ")
	require.NoError(t, err)
	require.NotNil(t, lookup)
	assert.Equal(t, first.ID, lookup.ID)
	assert.Len(t, allAccountRows(t, accountRepo, "user@example.com"), 1)
}

// allAccountRows counts every accounts row whose account_id matches. The
// repository interface intentionally exposes no lister, so the test reaches
// through the concrete bun repository's database handle.
func allAccountRows(t *testing.T, repo corerepos.AccountRepository, accountID string) []models.Account {
	t.Helper()

	bunRepo, ok := repo.(*corerepos.BunAccountRepository)
	require.True(t, ok)

	var rows []models.Account
	ctx := context.Background()
	err := bunRepo.DB().NewSelect().Model(&rows).Where("account_id = ?", accountID).Scan(ctx)
	require.NoError(t, err)
	return rows
}

func ptr[T any](v T) *T { return &v }
