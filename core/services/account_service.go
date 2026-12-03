package services

import (
	"context"
	"strings"
	"time"

	"github.com/Authula/authula/core/repositories"
	"github.com/Authula/authula/models"
	"github.com/Authula/authula/services"
	"github.com/Authula/authula/util"
)

type accountService struct {
	config       *models.Config
	accountRepo  repositories.AccountRepository
	tokenRepo    repositories.TokenRepository
	serviceHooks *models.CoreServiceHooksConfig
	logger       models.Logger
}

func NewAccountService(
	config *models.Config,
	accountRepo repositories.AccountRepository,
	tokenRepo repositories.TokenRepository,
	serviceHooks *models.CoreServiceHooksConfig,
	logger models.Logger,
) services.AccountService {
	return &accountService{config: config, accountRepo: accountRepo, tokenRepo: tokenRepo, serviceHooks: serviceHooks, logger: logger}
}
func (s *accountService) Create(ctx context.Context, userID string, accountID string, providerID string, password *string) (*models.Account, error) {
	accountID = normalizeEmailProviderAccountID(providerID, accountID)

	account := &models.Account{
		ID:         util.GenerateUUID(),
		UserID:     userID,
		AccountID:  accountID,
		ProviderID: providerID,
		Password:   password,
	}

	if s.serviceHooks != nil && s.serviceHooks.Accounts != nil {
		if err := runHooks(s.serviceHooks.Accounts.BeforeCreateHooks(), account); err != nil {
			return nil, err
		}
	}

	created, err := s.accountRepo.Create(ctx, account)
	if err != nil {
		return nil, err
	}

	if s.serviceHooks != nil && s.serviceHooks.Accounts != nil {
		runAfterHooks(s.logger, "after create account", s.serviceHooks.Accounts.AfterCreateHooks(), created)
	}

	return created, nil
}

// oauth2TokenWrite holds the already-encrypted token material and token
// metadata produced by one OAuth2 callback. Every field is resolved before any
// account row is touched, so an encryption failure can never leave a row with
// a mixture of old and new token values.
type oauth2TokenWrite struct {
	encryptedAccessToken  string
	encryptedRefreshToken *string
	accessTokenExpiresAt  *time.Time
	refreshTokenExpiresAt *time.Time
	scope                 *string
}

// prepareOAuth2TokenWrite validates and encrypts the plaintext token material
// of an OAuth2 callback. Refresh tokens, refresh-token expiry and scope are
// optional: a nil (or blank) value means the provider omitted the field and the
// stored value must be preserved, so those values are carried through untouched.
// No persistence happens here, which keeps encryption failures atomic.
func (s *accountService) prepareOAuth2TokenWrite(accessToken string, refreshToken *string, accessTokenExpiresAt *time.Time, refreshTokenExpiresAt *time.Time, scope *string) (*oauth2TokenWrite, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, ErrTokenExpired
	}
	if err := validateOAuthTokenExpiry(accessTokenExpiresAt); err != nil {
		return nil, err
	}

	encryptedAccessToken, err := s.tokenRepo.Encrypt(accessToken)
	if err != nil {
		return nil, err
	}

	encryptedRefreshToken, err := s.encryptOptionalToken(refreshToken)
	if err != nil {
		return nil, err
	}

	return &oauth2TokenWrite{
		encryptedAccessToken:  encryptedAccessToken,
		encryptedRefreshToken: encryptedRefreshToken,
		accessTokenExpiresAt:  accessTokenExpiresAt,
		refreshTokenExpiresAt: refreshTokenExpiresAt,
		scope:                 scope,
	}, nil
}

// applyOAuth2TokenWrite merges one token write into an account model. The
// access token and its expiry are always replaced. Refresh token, refresh-token
// expiry and scope are only replaced when the callback provided them; the
// stored values survive an omitted field.
func applyOAuth2TokenWrite(account *models.Account, write *oauth2TokenWrite) {
	account.AccessToken = &write.encryptedAccessToken
	account.AccessTokenExpiresAt = write.accessTokenExpiresAt
	if write.encryptedRefreshToken != nil {
		account.RefreshToken = write.encryptedRefreshToken
	}
	if write.refreshTokenExpiresAt != nil {
		account.RefreshTokenExpiresAt = write.refreshTokenExpiresAt
	}
	if write.scope != nil {
		account.Scope = write.scope
	}
}

// CreateOAuth2 stores the tokens of an OAuth2 callback against the account
// identified by provider and provider account ID. When a callback for the same
// provider/account ID arrives again the existing row is updated in place
// instead of creating a second row; if that row belongs to another user the
// call fails with ErrAccountLinkedToAnotherUser without changing any stored
// token. Token merging and ownership checks are shared with
// UpdateOAuth2Tokens.
func (s *accountService) CreateOAuth2(ctx context.Context, userID string, providerAccountID string, provider string, accessToken string, refreshToken *string, accessTokenExpiresAt *time.Time, refreshTokenExpiresAt *time.Time, scope *string) (*models.Account, error) {
	providerAccountID = normalizeEmailProviderAccountID(provider, providerAccountID)

	// Encrypt everything first: a failure here must never leave a partially
	// updated account behind.
	write, err := s.prepareOAuth2TokenWrite(accessToken, refreshToken, accessTokenExpiresAt, refreshTokenExpiresAt, scope)
	if err != nil {
		return nil, err
	}

	existing, err := s.accountRepo.GetByProviderAndAccountID(ctx, provider, providerAccountID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.UserID != userID {
			return nil, ErrAccountLinkedToAnotherUser
		}
		applyOAuth2TokenWrite(existing, write)
		return s.updateAccount(ctx, existing)
	}

	account := &models.Account{
		ID:                    util.GenerateUUID(),
		UserID:                userID,
		AccountID:             providerAccountID,
		ProviderID:            provider,
		AccessToken:           &write.encryptedAccessToken,
		RefreshToken:          write.encryptedRefreshToken,
		AccessTokenExpiresAt:  write.accessTokenExpiresAt,
		RefreshTokenExpiresAt: write.refreshTokenExpiresAt,
		Password:              nil,
		Scope:                 write.scope,
	}

	if s.serviceHooks != nil && s.serviceHooks.Accounts != nil {
		if err := runHooks(s.serviceHooks.Accounts.BeforeCreateHooks(), account); err != nil {
			return nil, err
		}
	}

	created, err := s.accountRepo.Create(ctx, account)
	if err == nil {
		if s.serviceHooks != nil && s.serviceHooks.Accounts != nil {
			runAfterHooks(s.logger, "after create account", s.serviceHooks.Accounts.AfterCreateHooks(), created)
		}
		return created, nil
	}

	// A concurrent callback may have inserted the same provider/account ID
	// between the lookup and the insert. Re-resolve the winner instead of
	// surfacing the unique-constraint error, so repeated/concurrent callbacks
	// converge on a single account row.
	if !isUniqueConstraintError(err) {
		return nil, err
	}

	raced, lookupErr := s.accountRepo.GetByProviderAndAccountID(ctx, provider, providerAccountID)
	if lookupErr != nil {
		return nil, err
	}
	if raced == nil {
		return nil, err
	}
	if raced.UserID != userID {
		return nil, ErrAccountLinkedToAnotherUser
	}

	applyOAuth2TokenWrite(raced, write)
	return s.updateAccount(ctx, raced)
}

func (s *accountService) GetByUserID(ctx context.Context, userID string) (*models.Account, error) {
	return s.accountRepo.GetByUserID(ctx, userID)
}

func (s *accountService) GetByUserIDAndProvider(ctx context.Context, userID, provider string) (*models.Account, error) {
	return s.accountRepo.GetByUserIDAndProvider(ctx, userID, provider)
}

func (s *accountService) GetByProviderAndAccountID(ctx context.Context, provider, accountID string) (*models.Account, error) {
	return s.accountRepo.GetByProviderAndAccountID(ctx, provider, accountID)
}

// UpdateOAuth2Tokens updates the OAuth2 token fields of a single account identified by
// its account ID. Tokens are encrypted at write time. When the provider omits a refresh
// token, refresh-token expiry, or scope, the stored value is kept. It shares the same
// encryption, merge and hook rules as CreateOAuth2.
func (s *accountService) UpdateOAuth2Tokens(ctx context.Context, accountID string, accessToken string, refreshToken *string, accessTokenExpiresAt *time.Time, refreshTokenExpiresAt *time.Time, scope *string) (*models.Account, error) {
	// Encrypt everything before loading and mutating the stored row so an
	// encryption failure leaves the existing tokens untouched.
	write, err := s.prepareOAuth2TokenWrite(accessToken, refreshToken, accessTokenExpiresAt, refreshTokenExpiresAt, scope)
	if err != nil {
		return nil, err
	}

	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountNotFound
	}

	applyOAuth2TokenWrite(account, write)

	return s.updateAccount(ctx, account)
}

func (s *accountService) Update(ctx context.Context, account *models.Account) (*models.Account, error) {
	return s.updateAccount(ctx, account)
}

func (s *accountService) updateAccount(ctx context.Context, account *models.Account) (*models.Account, error) {
	if account != nil {
		account.AccountID = normalizeEmailProviderAccountID(account.ProviderID, account.AccountID)
	}

	if s.serviceHooks != nil && s.serviceHooks.Accounts != nil {
		if err := runHooks(s.serviceHooks.Accounts.BeforeUpdateHooks(), account); err != nil {
			return nil, err
		}
	}

	updatedAccount, err := s.accountRepo.Update(ctx, account)
	if err != nil {
		return nil, err
	}

	if s.serviceHooks != nil && s.serviceHooks.Accounts != nil {
		runAfterHooks(s.logger, "after update account", s.serviceHooks.Accounts.AfterUpdateHooks(), updatedAccount)
	}

	return updatedAccount, nil
}

func (s *accountService) encryptOptionalToken(token *string) (*string, error) {
	if token == nil || strings.TrimSpace(*token) == "" {
		return nil, nil
	}

	encrypted, err := s.tokenRepo.Encrypt(*token)
	if err != nil {
		return nil, err
	}
	return &encrypted, nil
}

func validateOAuthTokenExpiry(expiresAt *time.Time) error {
	if expiresAt != nil && !expiresAt.After(time.Now()) {
		return ErrTokenExpired
	}
	return nil
}

func (s *accountService) UpdateFields(ctx context.Context, userID string, fields map[string]any) error {
	return s.accountRepo.UpdateFields(ctx, userID, fields)
}

// normalizeEmailProviderAccountID keeps email/password accounts keyed by the
// normalized email, matching users.email.
func normalizeEmailProviderAccountID(providerID, accountID string) string {
	if providerID == models.AuthProviderEmail.String() {
		return util.NormalizeEmail(accountID)
	}
	return accountID
}

// isUniqueConstraintError reports whether err represents a unique-constraint
// violation on any of the supported databases. The drivers do not expose a
// portable sentinel, so the vendor-specific SQL states/messages are matched by
// text.
func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}

	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "unique constraint failed"), // SQLite
		strings.Contains(message, "duplicate key value"), // PostgreSQL
		strings.Contains(message, "duplicate entry"),     // MySQL / MariaDB
		strings.Contains(message, "error 1062"),
		strings.Contains(message, "23505"), // PostgreSQL SQLSTATE
		strings.Contains(message, "23000"): // MySQL integrity-constraint SQLSTATE
		return true
	default:
		return false
	}
}
