// Package tier2_v3 — wpool_test.go
package tier2_v3

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// TestBorrowTab_CancelledBeforeAcquire_ReturnsCancelledWithoutConsumingTab
// verifies that a cancelled caller never receives (or steals) a tab.
func TestBorrowTab_CancelledBeforeAcquire_ReturnsCancelledWithoutConsumingTab(t *testing.T) {
	pool := make(chan string, 1)
	pool <- "tab-A"

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	item, outcome := BorrowTab(ctx, pool)
	if outcome != TabBorrowCancelled {
		t.Fatalf("expected TabBorrowCancelled, got %v", outcome)
	}
	if item != "" {
		t.Fatalf("cancelled borrow must not hand out a tab, got %q", item)
	}

	// The tab must still be in the pool for the next borrower.
	if got := <-pool; got != "tab-A" {
		t.Fatalf("expected tab-A to remain in pool, got %q", got)
	}
}

// TestBorrowTab_CancelDuringWait_LeavesPoolIntact verifies cancellation while
// blocked on an empty pool returns promptly and does not consume a tab that
// another goroutine returns afterwards.
func TestBorrowTab_CancelDuringWait_LeavesPoolIntact(t *testing.T) {
	pool := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan BorrowOutcome, 1)
	go func() {
		_, outcome := BorrowTab(ctx, pool)
		done <- outcome
	}()

	// Give the goroutine time to block, then cancel.
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case outcome := <-done:
		if outcome != TabBorrowCancelled {
			t.Fatalf("expected TabBorrowCancelled, got %v", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("BorrowTab did not return promptly after cancellation")
	}

	// Pool returns a tab later — the cancelled borrow must not have taken it.
	pool <- "tab-B"
	if got := <-pool; got != "tab-B" {
		t.Fatalf("expected tab-B in pool, got %q", got)
	}
}

// TestBorrowTab_Deadline_ReportsTimeout verifies deadline expiry maps to a
// distinct timed-out outcome rather than a cancellation.
func TestBorrowTab_Deadline_ReportsTimeout(t *testing.T) {
	pool := make(chan string, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, outcome := BorrowTab(ctx, pool)
	if outcome != TabBorrowTimedOut {
		t.Fatalf("expected TabBorrowTimedOut, got %v", outcome)
	}
}

// TestBorrowTab_CancelWinsOverDelivery_RepoolsTab covers the race where a tab
// is delivered at the same moment the caller is cancelled: the tab must be
// returned to the pool, not held by the cancelled caller.
func TestBorrowTab_CancelWinsOverDelivery_RepoolsTab(t *testing.T) {
	pool := make(chan string, 1)
	pool <- "tab-C"

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	item, outcome := BorrowTab(ctx, pool)
	if outcome != TabBorrowCancelled || item != "" {
		t.Fatalf("expected cancelled with no tab, got outcome=%v item=%q", outcome, item)
	}

	if got := <-pool; got != "tab-C" {
		t.Fatalf("expected tab-C to be returned, got %q", got)
	}
}

// TestScanSession_CandidatesAreIsolatedPerScan is the core regression: two
// sessions scanning concurrently must never see each other's candidates.
func TestScanSession_CandidatesAreIsolatedPerScan(t *testing.T) {
	a := NewScanSession(earlyExitConfidence)
	b := NewScanSession(earlyExitConfidence)

	a.BeginNavigation()
	b.BeginNavigation()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			a.Add(&NetworkHit{URL: "https://a.example/jobs", Confidence: 0.70})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			b.Add(&NetworkHit{URL: "https://b.example/careers", Confidence: 0.72})
		}
	}()
	wg.Wait()

	if got := a.Best(); got == nil || got.URL != "https://a.example/jobs" {
		t.Fatalf("session A leaked candidates: %+v", got)
	}
	if got := b.Best(); got == nil || got.URL != "https://b.example/careers" {
		t.Fatalf("session B leaked candidates: %+v", got)
	}
}

// TestScanSession_EarlyExitSignalIsIsolated: a high-confidence candidate in
// one scan must not trigger the early-exit signal of another scan.
func TestScanSession_EarlyExitSignalIsIsolated(t *testing.T) {
	a := NewScanSession(earlyExitConfidence)
	b := NewScanSession(earlyExitConfidence)
	a.BeginNavigation()
	b.BeginNavigation()

	if triggered := a.Add(&NetworkHit{URL: "https://a.example/jobs", Confidence: 0.95}); !triggered {
		t.Fatal("session A should trigger its own early exit")
	}

	select {
	case <-a.EarlyExit():
		// expected
	default:
		t.Fatal("session A early-exit channel should be closed")
	}

	select {
	case <-b.EarlyExit():
		t.Fatal("session B early-exit must not fire from session A's candidate")
	default:
		// expected: B is untouched
	}

	// B can still accept candidates and pick its own best.
	b.Add(&NetworkHit{URL: "https://b.example/jobs", Confidence: 0.66})
	if got := b.Best(); got == nil || got.URL != "https://b.example/jobs" {
		t.Fatalf("session B lost its own candidate: %+v", got)
	}
}

// TestScanSession_PreNavigationRequestsIgnored ensures only requests issued
// after this navigation began can become candidates.
func TestScanSession_PreNavigationRequestsIgnored(t *testing.T) {
	s := NewScanSession(earlyExitConfidence)

	// Before BeginNavigation (i.e. a request left over from a previous document
	// or a previous scan on the same tab).
	if s.Accepting() {
		t.Fatal("session must not accept candidates before navigation begins")
	}
	s.Add(&NetworkHit{URL: "https://stale.example/jobs", Confidence: 0.99})
	if s.Len() != 0 {
		t.Fatal("pre-navigation candidate must be ignored")
	}

	s.BeginNavigation()
	s.Add(&NetworkHit{URL: "https://fresh.example/jobs", Confidence: 0.70})

	if got := s.Best(); got == nil || got.URL != "https://fresh.example/jobs" {
		t.Fatalf("expected only the post-navigation candidate, got %+v", got)
	}
}

// TestScanSession_StopClosesInterceptionSwitch: after Stop (tab cleanup), no
// further candidates are recorded, and a stopped session cannot early-exit.
func TestScanSession_StopClosesInterceptionSwitch(t *testing.T) {
	s := NewScanSession(earlyExitConfidence)
	s.BeginNavigation()

	s.Add(&NetworkHit{URL: "https://example/jobs", Confidence: 0.70})
	s.Stop()

	if s.Accepting() {
		t.Fatal("session must not accept candidates after Stop")
	}
	if triggered := s.Add(&NetworkHit{URL: "https://example/late", Confidence: 0.99}); triggered {
		t.Fatal("a stopped session must not fire an early exit")
	}

	select {
	case <-s.EarlyExit():
		t.Fatal("no early exit should have fired")
	default:
	}
}

// TestScanSession_EarlyExitNeverEmpty is the empty-buffer regression: when an
// early-exit fires, the buffer must already contain the triggering candidate,
// so Best() is never nil at the moment the waiter wakes.
func TestScanSession_EarlyExitNeverEmpty(t *testing.T) {
	s := NewScanSession(earlyExitConfidence)
	s.BeginNavigation()

	triggered := s.Add(&NetworkHit{URL: "https://example/jobs", Confidence: 0.95})
	if !triggered {
		t.Fatal("candidate at/above threshold should trigger early exit")
	}

	select {
	case <-s.EarlyExit():
		if hit := s.Best(); hit == nil {
			t.Fatal("early exit observed with an empty candidate buffer")
		} else if hit.URL != "https://example/jobs" {
			t.Fatalf("early exit best = %q, want the triggering candidate", hit.URL)
		}
	default:
		t.Fatal("early-exit channel should be closed")
	}
}

// TestPickBest_HighestConfidenceAndDeterministicTies verifies the early-exit
// result is the max-confidence candidate and ties resolve to the earliest one.
func TestPickBest_HighestConfidenceAndDeterministicTies(t *testing.T) {
	hits := []NetworkHit{
		{URL: "https://a", Confidence: 0.70},
		{URL: "https://b", Confidence: 0.90},
		{URL: "https://c", Confidence: 0.90},
		{URL: "https://d", Confidence: 0.80},
	}
	if got := PickBest(hits); got == nil || got.URL != "https://b" {
		t.Fatalf("expected https://b as best, got %+v", got)
	}

	if got := PickBest(nil); got != nil {
		t.Fatalf("PickBest(empty) must be nil, got %+v", got)
	}

	// Same input repeated must yield the same winner.
	for i := 0; i < 20; i++ {
		if got := PickBest(hits); got == nil || got.URL != "https://b" {
			t.Fatalf("non-deterministic PickBest: %+v", got)
		}
	}
}

// TestScanSession_RepeatedScanSameOutcome simulates two scans of the same
// domain on a reused tab: a stale candidate recorded for the first scan must
// not affect the second scan's conclusion.
func TestScanSession_RepeatedScanSameOutcome(t *testing.T) {
	// First scan finds a hit.
	first := NewScanSession(earlyExitConfidence)
	first.BeginNavigation()
	first.Add(&NetworkHit{URL: "https://acme.example/jobs", Confidence: 0.90})
	firstBest := first.Best()
	first.Stop()

	// The tab is reused; a late in-flight request from the first scan fires
	// after the second scan started but before it navigated.
	second := NewScanSession(earlyExitConfidence)
	second.Add(&NetworkHit{URL: "https://acme.example/late", Confidence: 0.95})
	// Second scan navigates and genuinely finds nothing.
	second.BeginNavigation()
	second.Stop()

	if firstBest == nil || firstBest.URL != "https://acme.example/jobs" {
		t.Fatalf("first scan lost its result: %+v", firstBest)
	}
	if second.Best() != nil {
		t.Fatalf("second scan must start clean, got candidate %+v", second.Best())
	}
}

// TestAwaitScan_ReturnsBestCandidateOnWindowEnd drives awaitScan without a real
// browser: candidates and a closed nav channel produce the best result.
func TestAwaitScan_ReturnsBestCandidateOnWindowEnd(t *testing.T) {
	wp := &WorkerPool{log: zap.NewNop()}
	s := NewScanSession(earlyExitConfidence)
	s.BeginNavigation()
	s.Add(&NetworkHit{URL: "https://acme.example/jobs", Confidence: 0.70})

	navCh := make(chan error, 1)
	navCh <- nil

	res, _ := wp.awaitScan(context.Background(), context.Background(), s, navCh, 10*time.Millisecond,
		CDPResult{Domain: "acme.example", RawURL: "https://acme.example/careers"})
	if !res.Success {
		t.Fatalf("expected success, got error=%q", res.Error)
	}
	if res.APIURL != "https://acme.example/jobs" {
		t.Fatalf("unexpected APIURL %q", res.APIURL)
	}
}

// TestAwaitScan_CancelledContextIsRecognizable verifies a cancelled scan is a
// distinguishable failure (Cancelled=true), not a plain "no hit".
func TestAwaitScan_CancelledContextIsRecognizable(t *testing.T) {
	wp := &WorkerPool{log: zap.NewNop()}
	s := NewScanSession(earlyExitConfidence)
	s.BeginNavigation()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	navCh := make(chan error, 1) // never delivers
	res, _ := wp.awaitScan(ctx, ctx, s, navCh, time.Minute, CDPResult{Domain: "acme.example"})
	if !res.Cancelled {
		t.Fatalf("expected Cancelled=true, got %+v", res)
	}
	if res.Success {
		t.Fatal("cancelled scan must not be a success")
	}
}

// TestAwaitScan_NavErrorWithoutHitIsFailure ensures a navigation failure with
// no candidates still reports failure (so callers escalate to the next tier).
func TestAwaitScan_NavErrorWithoutHitIsFailure(t *testing.T) {
	wp := &WorkerPool{log: zap.NewNop()}
	s := NewScanSession(earlyExitConfidence)
	s.BeginNavigation()

	navCh := make(chan error, 1)
	navCh <- errors.New("connection refused")

	res, _ := wp.awaitScan(context.Background(), context.Background(), s, navCh, 10*time.Millisecond, CDPResult{Domain: "acme.example"})
	if res.Success {
		t.Fatal("nav error with no candidates must not be a success")
	}
	if res.Error == "" {
		t.Fatal("failure must carry an error string")
	}
}

// TestScanSession_HandlersDrainBeforeReset exercises the cleanup handshake:
// Stop refuses new handler registrations; already-registered handlers keep
// the drain pending until LeaveHandler is called.
func TestScanSession_HandlersDrainBeforeReset(t *testing.T) {
	s := NewScanSession(earlyExitConfidence)
	s.BeginNavigation()

	if !s.EnterHandler() {
		t.Fatal("handler should register while the scan is live")
	}

	// Simulate the scan owner finishing and starting cleanup while the handler
	// is still scoring a response.
	s.Stop()

	if s.EnterHandler() {
		t.Fatal("no handler may register after Stop")
	}

	drained := make(chan bool, 1)
	go func() { drained <- s.WaitHandlersDrained(2 * time.Second) }()

	select {
	case ok := <-drained:
		t.Fatalf("drain returned (%v) before the in-flight handler finished", ok)
	case <-time.After(50 * time.Millisecond):
		// Still waiting as it should be.
	}

	s.LeaveHandler()

	select {
	case ok := <-drained:
		if !ok {
			t.Fatal("drain should have completed once the handler left")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not observe the handler leaving")
	}
}

// TestScanSession_HandlersRegisteredAfterCleanupCancelAreNotLost makes sure a
// late handler registering right as Stop lands is either refused or counted;
// it can never slip past the drain uncounted.
func TestScanSession_ConcurrentEnterStop(t *testing.T) {
	for i := 0; i < 200; i++ {
		s := NewScanSession(earlyExitConfidence)
		s.BeginNavigation()

		var wg sync.WaitGroup
		wg.Add(2)
		registered := make(chan bool, 1)
		go func() {
			defer wg.Done()
			registered <- s.EnterHandler()
		}()
		go func() {
			defer wg.Done()
			s.Stop()
		}()
		wg.Wait()

		if ok := <-registered; ok {
			// Registered before Stop: the drain must wait for it.
			s.LeaveHandler()
		}
		if !s.WaitHandlersDrained(time.Second) {
			t.Fatalf("iteration %d: drain stuck after concurrent Enter/Stop", i)
		}
	}
}

// TestAwaitScan_InternalDeadlineIsFailureNotCancellation distinguishes the
// scan's own 20s processing deadline from a caller cancellation: the former
// must still be a plain failure (so the domain escalates), the latter is
// Cancelled.
func TestAwaitScan_InternalDeadlineIsFailureNotCancellation(t *testing.T) {
	wp := &WorkerPool{log: zap.NewNop()}
	s := NewScanSession(earlyExitConfidence)
	s.BeginNavigation()

	callerCtx := context.Background()
	workCtx, cancelWork := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelWork()

	navCh := make(chan error, 1) // never delivers

	res, _ := wp.awaitScan(callerCtx, workCtx, s, navCh, time.Minute, CDPResult{Domain: "acme.example"})
	if res.Cancelled {
		t.Fatalf("internal deadline must not be reported as caller cancellation: %+v", res)
	}
	if res.Success {
		t.Fatal("internal deadline with no candidate must be a failure")
	}
	if res.Error == "" {
		t.Fatal("internal deadline failure must carry an error string")
	}
}

// TestOriginOf normalises the navigation URL to a storage origin. Only a
// valid scheme+host yields an origin; cleanup must not target a bogus origin.
func TestOriginOf(t *testing.T) {
	cases := map[string]string{
		"https://acme.example/careers":        "https://acme.example",
		"https://acme.example:8443/jobs?x=1":  "https://acme.example:8443",
		"http://sub.acme.example/jobs/123":    "http://sub.acme.example",
		"about:blank":                         "",
		"":                                    "",
		"::not a url":                         "",
	}
	for in, want := range cases {
		if got := originOf(in); got != want {
			t.Errorf("originOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestScanSession_NavigationGatePerScan: only the scan that began its own
// navigation accepts candidates; two concurrent sessions gate independently.
func TestScanSession_NavigationGatePerScan(t *testing.T) {
	a := NewScanSession(earlyExitConfidence)
	b := NewScanSession(earlyExitConfidence)

	// A navigated; B has not (still showing the previous document).
	a.BeginNavigation()

	a.Add(&NetworkHit{URL: "https://a/jobs", Confidence: 0.70})
	b.Add(&NetworkHit{URL: "https://b/stale", Confidence: 0.70})

	if a.Len() != 1 {
		t.Fatalf("session A should accept its post-navigation hit, len=%d", a.Len())
	}
	if b.Len() != 0 {
		t.Fatalf("session B accepted a pre-navigation hit, len=%d", b.Len())
	}
}

// TestBorrowTab_CancelledScanDoesNotBlockBatch verifies that a cancelled
// caller waiting for a tab does not consume the next tab or delay another
// scan in the same batch.
func TestBorrowTab_CancelledScanDoesNotBlockBatch(t *testing.T) {
	pool := make(chan string, 1)

	ctxA, cancelA := context.WithCancel(context.Background())
	cancelA()

	// A returns immediately as cancelled.
	if _, outcome := BorrowTab(ctxA, pool); outcome != TabBorrowCancelled {
		t.Fatalf("A: expected TabBorrowCancelled, got %v", outcome)
	}

	// B is a healthy scan in the same batch: it gets the tab as soon as one
	// is available, unaffected by A.
	type got struct {
		item    string
		outcome BorrowOutcome
	}
	resCh := make(chan got, 1)
	go func() {
		item, outcome := BorrowTab(context.Background(), pool)
		resCh <- got{item, outcome}
	}()

	// No tab yet: B waits, it is not spuriously cancelled by A.
	select {
	case <-resCh:
		t.Fatal("B got a result before a tab was returned")
	case <-time.After(30 * time.Millisecond):
	}

	pool <- "tab-B"

	select {
	case r := <-resCh:
		if r.outcome != TabBorrowed || r.item != "tab-B" {
			t.Fatalf("B: expected tab-B borrowed, got item=%q outcome=%v", r.item, r.outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("B did not receive the tab")
	}
}
