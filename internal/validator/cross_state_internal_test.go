package validator

// White-box cross-state invariants that only the package itself can observe:
// the refetch limiter's maps stay consistent under concurrent admission, and
// the Close admission/drain accounting cannot lose a fetch or double-close.

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boogy/aws-oidc-warden/internal/cache"
	"github.com/boogy/aws-oidc-warden/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCrossRefetchLimiter_ConcurrentFloodAdmitsExactlyOnePerIssuerWindow
// hammers allow() with distinct kids at a fixed clock. The per-issuer
// cooldown is the backstop that protects the remote even when every kid is
// new; exactly one admission may win while the clock is frozen.
func TestCrossRefetchLimiter_ConcurrentFloodAdmitsExactlyOnePerIssuerWindow(t *testing.T) {
	now := time.Now()
	l := newRefetchLimiter(func() time.Time { return now }, defaultRefetchKeyCooldown)

	const goroutines = 64
	const callsEach = 16
	var admitted atomic.Int64
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := range goroutines {
		go func(g int) {
			defer wg.Done()
			for i := range callsEach {
				kid := "kid-" + strconv.Itoa(g) + "-" + strconv.Itoa(i)
				if l.allow("https://issuer.example", kid) {
					admitted.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()

	assert.EqualValues(t, 1, admitted.Load(),
		"at a frozen clock the per-issuer window admits exactly one forced refetch")

	l.mu.Lock()
	assert.Len(t, l.perIssuer, 1)
	assert.Equal(t, now, l.perIssuer["https://issuer.example"])
	assert.LessOrEqual(t, len(l.perKey), maxTrackedRefetchKeys)
	l.mu.Unlock()

	// Advancing past the issuer backstop opens the window again; a brand-new
	// kid is admitted immediately (genuine rotation first appearance).
	now = now.Add(defaultRefetchIssuerCooldown + time.Second)
	assert.True(t, l.allow("https://issuer.example", "kid-genuine-rotated"),
		"a genuinely new kid after the backstop must be admitted")
}

// TestCrossRefetchLimiter_PerKeyWindowStillLimitsSameKid verifies the
// (issuer,kid) dimension independently of the issuer backstop.
func TestCrossRefetchLimiter_PerKeyWindowStillLimitsSameKid(t *testing.T) {
	now := time.Now()
	l := newRefetchLimiter(func() time.Time { return now }, 60*time.Second)

	require.True(t, l.allow("iss", "same-kid"))
	assert.False(t, l.allow("iss", "same-kid"), "the same kid inside its cooldown is denied")
	// A different kid is also held by the issuer backstop at the same instant.
	assert.False(t, l.allow("iss", "other-kid"))

	now = now.Add(defaultRefetchIssuerCooldown + time.Second)
	// Issuer window cleared, but the same kid's 60s window still blocks it.
	assert.False(t, l.allow("iss", "same-kid"))
	// A different new kid now passes.
	assert.True(t, l.allow("iss", "other-kid"))
}

// TestCrossValidator_CloseIsIdempotentAndRejectsValidation proves the lifecycle
// seam: Close drains an idle validator, is safe to repeat, and flips the
// closed gate that validateWith checks before any parsing/fetch.
func TestCrossValidator_CloseIsIdempotentAndRejectsValidation(t *testing.T) {
	cfg := &config.Config{AllowInsecureIssuers: true}
	v := NewTokenValidator(config.NewStaticProvider(cfg), cache.NewMemoryCache())

	require.False(t, v.isClosed())
	require.NoError(t, v.Close())
	require.True(t, v.isClosed())
	require.NoError(t, v.Close(), "Close must be idempotent")

	_, err := v.Validate(context.Background(), "not-a-jwt")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrValidatorClosed), "got %v", err)

	// A fetch on a closed validator is rejected at admission (or by the
	// closed gate inside validateWith for the public path).
	_, err = v.fetchJWKS(context.Background(), newIssuerSpec(&config.IssuerConfig{
		Issuer: "https://issuer.example",
	}), false)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrValidatorClosed), "got %v", err)
}
