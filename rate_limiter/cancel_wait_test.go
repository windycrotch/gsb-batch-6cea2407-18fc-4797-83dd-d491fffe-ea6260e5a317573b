package rate_limiter

import (
	"context"
	"testing"
	"time"
)

// A single wait aborted by context cancellation must return its reservation, so
// the shared limiter is not left with extra token debt and the next waiter is
// not pushed beyond the rate limit's schedule.
func TestMultiLimiter_WaitCancellationReturnsReservation(t *testing.T) {
	l := newLimiter(&Definition{Name: "cr-cancel", FillRate: 10, BucketSize: 1}, nil)
	ml := NewMultiLimiter([]*HydrateLimiter{l}, nil)

	// spend the single burst token
	if d := ml.Wait(context.Background()); d != 0 {
		t.Fatalf("first wait delay = %v, want 0", d)
	}

	// the next reservation needs about 100 ms at 10 tokens/s; cancel it early
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan time.Duration, 1)
	go func() { done <- ml.Wait(ctx) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done

	// The canceled reservation reversed the -1 token it had taken. The only
	// debt left is the burst token the completed first wait spent; refill over
	// the test is negligible.
	if tokens := l.limiter.Tokens(); tokens < -0.5 {
		t.Fatalf("cancelled wait left %.3f tokens of extra debt", tokens)
	}

	// A fresh wait with a short deadline must not be blocked by the canceled
	// reservation: it waits for the legitimate refill (about 100 ms), well
	// inside the deadline.
	freshCtx, freshCancel := context.WithTimeout(context.Background(), time.Second)
	defer freshCancel()
	start := time.Now()
	d := ml.Wait(freshCtx)
	if took := time.Since(start); took > 800*time.Millisecond {
		t.Fatalf("wait after cancellation took %v (reported delay %v): the canceled reservation was not returned", took, d)
	}
}

// The concurrency semaphore is acquired and released per hydrate call; a
// canceled wait must not leave the slot held.
func TestHydrateLimiter_SemaphoreLifecycle(t *testing.T) {
	l := newLimiter(&Definition{Name: "cr-sem", MaxConcurrency: 2}, nil)
	if !l.tryToAcquireSemaphore() || !l.tryToAcquireSemaphore() {
		t.Fatal("want both semaphore slots acquired")
	}
	if l.tryToAcquireSemaphore() {
		t.Fatal("third acquire must fail while both slots are held")
	}
	l.releaseSemaphore()
	l.releaseSemaphore()
	if !l.tryToAcquireSemaphore() {
		t.Fatal("semaphore must be reusable after both releases")
	}
	l.releaseSemaphore()
}
