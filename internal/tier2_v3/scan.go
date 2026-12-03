// Package tier2_v3 — scan.go
// Per-scan state for a single browser navigation.
//
// A ScanSession owns everything that belongs to exactly one Process call:
//   - the candidate buffer (hits scored during this navigation only)
//   - the "interception open" switch (gated on navigation start and closed on
//     early exit / cleanup)
//   - the early-exit signal (a channel closed when a candidate reaches the
//     early-exit confidence threshold)
//
// None of this is shared with other scans, so concurrent scans for different
// domains can never leak candidates or early-exit signals into each other.
package tier2_v3

import (
	"context"
	"sync"
	"time"
)

// repoolTimeout bounds the attempt to return a tab after a cancelled borrow.
const repoolTimeout = 50 * time.Millisecond

// BorrowOutcome describes how an attempt to take a tab from the pool ended.
type BorrowOutcome int

const (
	// TabBorrowed means the caller owns a tab and must return it.
	TabBorrowed BorrowOutcome = iota
	// TabBorrowCancelled means the context was cancelled before a tab could
	// be acquired. No tab is owned and none was consumed from the pool.
	TabBorrowCancelled
	// TabBorrowTimedOut means the acquire deadline expired before a tab was
	// available. No tab is owned and none was consumed.
	TabBorrowTimedOut
)

// BorrowTab takes one item from pool, honouring context cancellation.
//
// Cancellation wins over acquisition: if ctx is (or becomes) done before an
// item is handed over, the item is not consumed and outcome is
// TabBorrowCancelled / TabBorrowTimedOut. If cancellation races with delivery,
// the received item is put back into the pool before returning, so a cancelled
// caller never holds a tab hostage.
//
// It is generic so the acquisition semantics can be unit-tested with a plain
// channel, without a browser.
func BorrowTab[T any](ctx context.Context, pool chan T) (T, BorrowOutcome) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}

	if err := ctx.Err(); err != nil {
		return zero, borrowOutcomeFromErr(err)
	}

	select {
	case <-ctx.Done():
		return zero, borrowOutcomeFromErr(ctx.Err())
	case item := <-pool:
		// Cancellation may have landed at the same instant as the delivery.
		// Never keep a tab the caller no longer wants: put it straight back.
		if err := ctx.Err(); err != nil {
			repoolWithDeadline(pool, item)
			return zero, borrowOutcomeFromErr(err)
		}
		return item, TabBorrowed
	}
}

// repoolWithDeadline tries to put an item back into pool after a cancelled
// borrow. A plain send could block forever if the pool happens to be full and
// no other borrower is left to drain it, so the attempt is bounded. The
// original ctx is deliberately not consulted: it is already cancelled, and
// returning the item must still be attempted.
func repoolWithDeadline[T any](pool chan T, item T) {
	// Use the pool's own capacity as the only backstop: a very short wait is
	// enough for any concurrently-returning borrower to make room.
	t := time.NewTimer(repoolTimeout)
	defer t.Stop()
	select {
	case pool <- item:
	case <-t.C:
		// Pathological case (all borrowers cancelled at once). Dropping the
		// item is preferable to a permanent goroutine + tab hold.
	}
}

func borrowOutcomeFromErr(err error) BorrowOutcome {
	if err == context.DeadlineExceeded {
		return TabBorrowTimedOut
	}
	return TabBorrowCancelled
}

// ScanSession is the isolated state of one navigation scan.
//
// Lifecycle:
//
//	NewScanSession -> BeginNavigation -> Add(candidates) -> (early exit) -> Stop
//
// Add calls made before BeginNavigation are ignored, which guarantees that
// only requests issued after this scan's navigation started can contribute
// candidates. Add calls made after Stop are ignored as well.
type ScanSession struct {
	mu sync.Mutex

	// accepting is set by BeginNavigation and never reset: once a scan has
	// navigated, the interception switch stays open until Stop/early exit.
	accepting bool

	// stopped closes the interception switch. Set by Stop.
	stopped bool

	// candidates holds every hit recorded for this navigation, in arrival
	// order. Keeping them all (instead of buffering through a bounded
	// channel) means an early exit can never fire with an empty buffer.
	candidates []NetworkHit

	// earlyExitConfidence is the confidence threshold that closes earlyExitCh.
	earlyExitConfidence float64

	earlyExit chan struct{}
	once      sync.Once

	// active counts hijack handlers currently scoring a request for this
	// scan. Cleanup closes the switch, then waits for this count to drain
	// (bounded) so no handler from this scan touches the tab after it is
	// returned to the pool.
	active sync.WaitGroup
}

// NewScanSession creates an idle session. No candidate is accepted until
// BeginNavigation is called.
func NewScanSession(earlyExitConfidence float64) *ScanSession {
	return &ScanSession{
		earlyExitConfidence: earlyExitConfidence,
		earlyExit:           make(chan struct{}),
	}
}

// BeginNavigation opens the interception switch. It is called immediately
// before the page navigation starts, so requests issued by the new document
// are counted while anything still in flight from a previous document is not.
func (s *ScanSession) BeginNavigation() {
	s.mu.Lock()
	if !s.stopped {
		s.accepting = true
	}
	s.mu.Unlock()
}

// Accepting reports whether candidates from this moment should be scored.
func (s *ScanSession) Accepting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepting && !s.stopped
}

// Stopped reports whether the interception switch has been closed.
func (s *ScanSession) Stopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

// Stop closes the interception switch and disables early-exit firing.
// Candidates already buffered are kept so Best can still report them.
func (s *ScanSession) Stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

// Add records a candidate for this scan.
//
// It returns true when this call is the one that closed the early-exit
// channel. The candidate is always buffered before the channel is closed, so a
// waiter woken by the signal always has at least one candidate to pick.
//
// The candidate is kept in the buffer even when it triggers the early exit;
// the scan owner just stops accepting further candidates (Stop) and picks the
// maximum-confidence candidate from the buffer. This means the early-exit
// result is never the first-triggering hit but always the best seen so far.
func (s *ScanSession) Add(hit *NetworkHit) bool {
	if hit == nil {
		return false
	}

	s.mu.Lock()
	accepting := s.accepting && !s.stopped
	if accepting {
		// Copy the hit so later mutation by the caller cannot race with Best.
		s.candidates = append(s.candidates, *hit)
	}
	s.mu.Unlock()

	if !accepting || hit.Confidence < s.earlyExitConfidence {
		return false
	}

	fired := false
	s.once.Do(func() {
		close(s.earlyExit)
		fired = true
	})
	return fired
}

// Best returns the highest-confidence candidate buffered by this scan, or nil
// if none was recorded. Ties keep the earliest candidate, which makes
// repeated scans over the same inputs pick the same winner.
func (s *ScanSession) Best() *NetworkHit {
	s.mu.Lock()
	hits := s.candidates
	s.mu.Unlock()
	return PickBest(hits)
}

// Len returns the number of buffered candidates.
func (s *ScanSession) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.candidates)
}

// EarlyExit is closed once a candidate reaches the early-exit threshold.
func (s *ScanSession) EarlyExit() <-chan struct{} {
	return s.earlyExit
}

// EnterHandler registers an in-flight hijack handler for this scan. It
// returns false when the scan is already stopped, in which case the caller
// must not touch the page. A true return must be paired with LeaveHandler.
func (s *ScanSession) EnterHandler() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return false
	}
	// Add under the same lock that Stop takes: once Stop returns, no new
	// handler can register, so a later WaitHandlersDrained is complete.
	s.active.Add(1)
	return true
}

// LeaveHandler marks a handler registered by EnterHandler as finished.
func (s *ScanSession) LeaveHandler() {
	s.active.Done()
}

// WaitHandlersDrained waits up to timeout for all registered handlers to
// finish. It returns false if the deadline was hit.
func (s *ScanSession) WaitHandlersDrained(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.active.Wait()
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// PickBest returns the highest-confidence hit. The first hit wins ties so the
// result is deterministic for a given arrival order. It returns nil for an
// empty buffer.
func PickBest(hits []NetworkHit) *NetworkHit {
	if len(hits) == 0 {
		return nil
	}

	best := 0
	for i := 1; i < len(hits); i++ {
		if hits[i].Confidence > hits[best].Confidence {
			best = i
		}
	}

	h := hits[best]
	return &h
}
