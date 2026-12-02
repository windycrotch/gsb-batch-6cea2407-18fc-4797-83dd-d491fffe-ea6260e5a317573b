package hybrid

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// ---- fakes ----------------------------------------------------------------

type fakeRecord struct {
	key   string
	block uint64
}

func rec(block uint64) Record {
	return Record{Key: fmt.Sprintf("log-%d", block), Block: block}
}

type fakeSub struct {
	records chan Record
	errCh   chan error
	closeN  int
	mu      sync.Mutex
}

func newFakeSub() *fakeSub {
	return &fakeSub{
		records: make(chan Record, 256),
		errCh:   make(chan error, 4),
	}
}

func (s *fakeSub) Records() <-chan Record { return s.records }
func (s *fakeSub) Err() <-chan error      { return s.errCh }

func (s *fakeSub) Close() error {
	s.mu.Lock()
	s.closeN++
	s.mu.Unlock()
	return nil
}

func (s *fakeSub) closedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeN
}

type rangeCall struct {
	target string
	from   uint64
	to     uint64
}

type fakeSource struct {
	mu sync.Mutex

	targets []Target

	// headQueue is consumed one value per Head call; if exhausted the last
	// value is reused.
	headQueue []uint64
	headCalls int

	fetchFn func(t Target, from, to uint64) ([]Record, error)

	subFn func(ctx context.Context, t Target, fromBlock uint64) (Subscription, error)

	fetchCalls []rangeCall
	subCalls   []uint64
	subs       []*fakeSub
}

func (f *fakeSource) Targets() []Target { return f.targets }

func (f *fakeSource) Head(_ context.Context, _ Target) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headCalls++
	if len(f.headQueue) == 0 {
		return 0, errors.New("no head scripted")
	}
	idx := f.headCalls - 1
	if idx >= len(f.headQueue) {
		idx = len(f.headQueue) - 1
	}
	return f.headQueue[idx], nil
}

func (f *fakeSource) Backfill(_ context.Context, t Target, from, to uint64) ([]Record, error) {
	f.mu.Lock()
	f.fetchCalls = append(f.fetchCalls, rangeCall{t.ID, from, to})
	fn := f.fetchFn
	f.mu.Unlock()
	return fn(t, from, to)
}

func (f *fakeSource) Subscribe(ctx context.Context, t Target, fromBlock uint64) (Subscription, error) {
	f.mu.Lock()
	f.subCalls = append(f.subCalls, fromBlock)
	var fn func(context.Context, Target, uint64) (Subscription, error)
	if f.subFn != nil {
		fn = f.subFn
	}
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, t, fromBlock)
	}

	sub := newFakeSub()
	f.mu.Lock()
	f.subs = append(f.subs, sub)
	f.mu.Unlock()
	return sub, nil
}

func (f *fakeSource) snapshot() ([]rangeCall, []uint64, []*fakeSub) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fc := append([]rangeCall(nil), f.fetchCalls...)
	sc := append([]uint64(nil), f.subCalls...)
	ss := append([]*fakeSub(nil), f.subs...)
	return fc, sc, ss
}

type fakeCommitter struct {
	mu        sync.Mutex
	committed []Record
	success   map[string]int // key -> number of successful commits
	failKeys  map[string]int // key -> number of attempts that fail
}

func newFakeCommitter() *fakeCommitter {
	return &fakeCommitter{success: map[string]int{}, failKeys: map[string]int{}}
}

func (c *fakeCommitter) Commit(_ context.Context, r Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.committed = append(c.committed, r)
	if c.failKeys[r.Key] > 0 {
		c.failKeys[r.Key]--
		return fmt.Errorf("simulated commit failure for %s", r.Key)
	}
	c.success[r.Key]++
	return nil
}

func (c *fakeCommitter) hasKey(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.success[key] > 0
}

func (c *fakeCommitter) successCount(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.success[key]
}

func (c *fakeCommitter) totalCommits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.committed)
}

// ---- helpers --------------------------------------------------------------

func testOptions() Options {
	return Options{
		ShardBlocks:       10,
		MaxShardRetries:   3,
		ShardRetryBackoff: time.Millisecond,
		MaxReconnects:     2,
		ReconnectBackoff:  time.Millisecond,
		DedupSize:         1024,
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

func startRunner(t *testing.T, r *QueryRunner) (context.Context, context.CancelFunc, chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- r.Run(ctx)
	}()
	return ctx, cancel, errCh
}

func rangeRecords(from, to uint64) []Record {
	out := make([]Record, 0, to-from+1)
	for b := from; b <= to; b++ {
		out = append(out, rec(b))
	}
	return out
}

// ---- tests ----------------------------------------------------------------

// TestHappySwitchNoGapNoDuplicate verifies the full backfill → bridge →
// subscription handoff: overlapping bridge/subscription records are deduped
// and every block in the covered range is committed exactly once.
func TestHappySwitchNoGapNoDuplicate(t *testing.T) {
	src := &fakeSource{
		targets:   []Target{{ID: "q/ev"}},
		headQueue: []uint64{100, 110}, // phase-1 head, then bridge head
		fetchFn: func(_ Target, from, to uint64) ([]Record, error) {
			return rangeRecords(from, to), nil
		},
	}
	cm := newFakeCommitter()
	r := NewQueryRunner("q", 10, 0, src, cm, testOptions(), nil)

	_, cancel, errCh := startRunner(t, r)
	defer cancel()

	// Wait for the live subscription to exist, then push records that overlap
	// the bridge ([101,110]) and extend past it ([111,120]).
	waitUntil(t, 2*time.Second, func() bool {
		_, _, subs := src.snapshot()
		return len(subs) == 1
	}, "subscription created")

	_, _, subs := src.snapshot()
	sub := subs[0]
	for b := uint64(105); b <= 120; b++ {
		sub.records <- rec(b)
	}

	waitUntil(t, 2*time.Second, func() bool { return cm.hasKey("log-120") }, "block 120 committed")

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after cancel, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not stop after cancel")
	}

	// Every block 10..120 must have exactly one successful commit.
	for b := uint64(10); b <= 120; b++ {
		key := fmt.Sprintf("log-%d", b)
		if n := cm.successCount(key); n != 1 {
			t.Errorf("key %s committed %d times, want 1", key, n)
		}
	}
	if cm.totalCommits() != 111 { // blocks 10..120 inclusive
		t.Errorf("total commit calls = %d, want 111 (duplicate records must be suppressed before Commit)", cm.totalCommits())
	}

	fetchCalls, subCalls, _ := src.snapshot()
	if len(subCalls) != 1 || subCalls[0] != 101 {
		t.Errorf("subscribe calls = %v, want one with fromBlock=101", subCalls)
	}

	// The bridge must have fetched [101,110] as a shard.
	foundBridge := false
	for _, c := range fetchCalls {
		if c.from == 101 && c.to == 110 {
			foundBridge = true
		}
	}
	if !foundBridge {
		t.Errorf("bridge shard [101,110] not fetched; calls: %+v", fetchCalls)
	}
}

// TestShardRetryOnlyFailedShard verifies a failing shard is retried in place
// without replaying earlier shards.
func TestShardRetryOnlyFailedShard(t *testing.T) {
	var mu sync.Mutex
	failAttempts := 0

	src := &fakeSource{
		targets:   []Target{{ID: "q/ev"}},
		headQueue: []uint64{109, 109},
		fetchFn: func(_ Target, from, to uint64) ([]Record, error) {
			if from == 100 && to == 104 {
				mu.Lock()
				failAttempts++
				attempt := failAttempts
				mu.Unlock()
				if attempt < 3 {
					return nil, errors.New("node timeout")
				}
			}
			return rangeRecords(from, to), nil
		},
	}
	cm := newFakeCommitter()
	opts := testOptions()
	opts.ShardBlocks = 5
	opts.MaxShardRetries = 3
	r := NewQueryRunner("q", 100, 109, src, cm, opts, nil)

	_, cancel, errCh := startRunner(t, r)
	defer cancel()

	waitUntil(t, 2*time.Second, func() bool {
		_, _, subs := src.snapshot()
		return len(subs) == 1
	}, "live subscription created after backfill")
	waitUntil(t, 2*time.Second, func() bool { return cm.hasKey("log-109") }, "last shard committed")

	cancel()
	<-errCh

	waitUntil(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return failAttempts == 3
	}, "failed shard retried until success")

	calls, _, _ := src.snapshot()
	var firstShardCalls, secondShardCalls int
	for _, c := range calls {
		if c.from == 100 && c.to == 104 {
			firstShardCalls++
		}
		if c.from == 105 && c.to == 109 {
			secondShardCalls++
		}
	}
	if firstShardCalls != 3 {
		t.Errorf("failed shard fetch attempts = %d, want 3", firstShardCalls)
	}
	if secondShardCalls != 1 {
		t.Errorf("completed shard refetched %d times, want 1 (no restart from scratch)", secondShardCalls)
	}
	for b := uint64(100); b <= 109; b++ {
		if n := cm.successCount(fmt.Sprintf("log-%d", b)); n != 1 {
			t.Errorf("block %d committed %d times, want 1", b, n)
		}
	}
}

// TestShardRetryAfterCommitFailureNoDuplicate verifies that a commit failure
// inside a shard causes a shard replay but already-committed rows are not
// committed again (runner key gate), while the failed row is retried.
func TestShardRetryAfterCommitFailureNoDuplicate(t *testing.T) {
	cm := newFakeCommitter()
	cm.failKeys["log-102"] = 1 // fail the first commit of block 102

	src := &fakeSource{
		targets:   []Target{{ID: "q/ev"}},
		headQueue: []uint64{104, 104},
		fetchFn:   func(_ Target, from, to uint64) ([]Record, error) { return rangeRecords(from, to), nil },
	}
	opts := testOptions()
	opts.ShardBlocks = 100 // single shard [100,104]
	r := NewQueryRunner("q", 100, 104, src, cm, opts, nil)

	_, cancel, errCh := startRunner(t, r)
	defer cancel()

	waitUntil(t, 2*time.Second, func() bool {
		_, _, subs := src.snapshot()
		return len(subs) == 1
	}, "subscription created")
	waitUntil(t, 2*time.Second, func() bool { return cm.successCount("log-104") == 1 }, "shard committed after retry")

	cancel()
	<-errCh

	for b := uint64(100); b <= 104; b++ {
		key := fmt.Sprintf("log-%d", b)
		if n := cm.successCount(key); n != 1 {
			t.Errorf("key %s successful commits = %d, want exactly 1", key, n)
		}
	}
	// log-102 was attempted twice (first failed), but succeeded once.
	if cm.totalCommits() < 6 { // 5 records + 1 failed retry of log-102
		t.Errorf("expected at least 6 commit attempts (incl. failed one), got %d", cm.totalCommits())
	}
}

// TestReconnectCatchUpAndBudget verifies subscription drops trigger catch-up
// from the last confirmed block and that exhausting the reconnect budget
// returns ErrMaxReconnectsExceeded.
func TestReconnectCatchUpAndBudget(t *testing.T) {
	src := &fakeSource{
		targets:   []Target{{ID: "q/ev"}},
		headQueue: []uint64{10, 10, 15}, // phase1 head; round0 bridge head; round1 bridge head
		fetchFn:   func(_ Target, from, to uint64) ([]Record, error) { return rangeRecords(from, to), nil },
	}
	cm := newFakeCommitter()
	opts := testOptions()
	opts.MaxReconnects = 1 // one reconnect round allowed
	r := NewQueryRunner("q", 1, 10, src, cm, opts, nil)

	_, cancel, errCh := startRunner(t, r)
	defer cancel()

	// Round 0 subscription: deliver blocks 11,12 then drop.
	waitUntil(t, 2*time.Second, func() bool {
		_, _, subs := src.snapshot()
		return len(subs) == 1
	}, "sub0 created")
	_, _, subs := src.snapshot()
	sub0 := subs[0]
	sub0.records <- rec(11)
	sub0.records <- rec(12)
	waitUntil(t, 2*time.Second, func() bool { return cm.hasKey("log-12") }, "live block 12 committed")
	sub0.errCh <- errors.New("websocket closed by peer")

	// Reconnect round 1: bridge catches up [12,15] (12 duplicates suppressed),
	// then sub1 delivers 16 and drops again -> budget exhausted.
	waitUntil(t, 2*time.Second, func() bool {
		_, _, subs := src.snapshot()
		return len(subs) == 2
	}, "sub1 created after reconnect")
	_, _, subs = src.snapshot()
	sub1 := subs[1]
	sub1.records <- rec(16)
	waitUntil(t, 2*time.Second, func() bool { return cm.hasKey("log-16") }, "reconnected block 16 committed")
	sub1.errCh <- errors.New("connection reset")

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrMaxReconnectsExceeded) {
			t.Fatalf("want ErrMaxReconnectsExceeded, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runner did not exit after reconnect budget exhaustion")
	}

	// Catch-up must start at the last confirmed block inclusive (12).
	var catchUp *rangeCall
	calls, _, _ := src.snapshot()
	for i := range calls {
		if calls[i].from == 12 && calls[i].to == 15 {
			catchUp = &calls[i]
		}
	}
	if catchUp == nil {
		t.Errorf("catch-up shard [12,15] not found in calls: %+v", calls)
	}

	// Every key 1..16 exactly one successful commit.
	for b := uint64(1); b <= 16; b++ {
		key := fmt.Sprintf("log-%d", b)
		if n := cm.successCount(key); n != 1 {
			t.Errorf("key %s committed %d times, want 1 (reconnect replay must dedup)", key, n)
		}
	}

	// Both subscriptions were closed.
	if sub0.closedCount() == 0 || sub1.closedCount() == 0 {
		t.Errorf("subscriptions not closed on reconnect/fatal: sub0=%d sub1=%d", sub0.closedCount(), sub1.closedCount())
	}
}

// TestReconnectSuccessThenCancel verifies that a reconnect round recovers and
// the run continues until cancellation.
func TestReconnectSuccessThenCancel(t *testing.T) {
	src := &fakeSource{
		targets:   []Target{{ID: "q/ev"}},
		headQueue: []uint64{10, 10, 12},
		fetchFn:   func(_ Target, from, to uint64) ([]Record, error) { return rangeRecords(from, to), nil },
	}
	cm := newFakeCommitter()
	opts := testOptions()
	opts.MaxReconnects = 5
	r := NewQueryRunner("q", 1, 10, src, cm, opts, nil)

	_, cancel, errCh := startRunner(t, r)

	waitUntil(t, 2*time.Second, func() bool {
		_, _, subs := src.snapshot()
		return len(subs) == 1
	}, "sub0")
	_, _, subs := src.snapshot()
	subs[0].records <- rec(11)
	waitUntil(t, 2*time.Second, func() bool { return cm.hasKey("log-11") }, "block 11")
	subs[0].errCh <- errors.New("boom")

	waitUntil(t, 2*time.Second, func() bool {
		_, _, s := src.snapshot()
		return len(s) == 2
	}, "sub1 recovered")
	_, _, subs = src.snapshot()
	subs[1].records <- rec(12) // bridge covers [11? ...] head=12 fromBlock=11 -> [11,12]
	waitUntil(t, 2*time.Second, func() bool { return cm.hasKey("log-12") }, "block 12 after recovery")

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not stop")
	}
}

// TestCheckpointResumeStartsAtCursor verifies a compatible checkpoint skips
// already-completed shards.
func TestCheckpointResumeStartsAtCursor(t *testing.T) {
	store := NewMemoryCheckpointStore()
	if err := store.Save(context.Background(), &Checkpoint{
		QueryName:   "q",
		StartBlock:  10,
		ShardBlocks: 10,
		NextBlock:   50,
	}); err != nil {
		t.Fatal(err)
	}

	var firstFetch uint64 = ^uint64(0)
	src := &fakeSource{
		targets:   []Target{{ID: "q/ev"}},
		headQueue: []uint64{100, 100},
		fetchFn: func(_ Target, from, to uint64) ([]Record, error) {
			if from < firstFetch {
				firstFetch = from
			}
			return rangeRecords(from, to), nil
		},
	}
	cm := newFakeCommitter()
	r := NewQueryRunner("q", 10, 0, src, cm, testOptions(), store)

	_, cancel, errCh := startRunner(t, r)
	defer cancel()

	waitUntil(t, 2*time.Second, func() bool {
		_, _, subs := src.snapshot()
		return len(subs) == 1
	}, "live sub")
	cancel()
	<-errCh

	if firstFetch != 50 {
		t.Errorf("resumed first fetch from block %d, want 50", firstFetch)
	}
}

// TestRunJobsSupervision verifies fatal job errors cancel siblings and are
// returned, while pure cancellation yields nil.
func TestRunJobsSupervision(t *testing.T) {
	// Fatal sibling.
	siblingCtx := make(chan context.Context, 1)
	jobs := []Job{
		func(ctx context.Context) error {
			siblingCtx <- ctx
			<-ctx.Done()
			return ctx.Err()
		},
		func(_ context.Context) error { return ErrMaxReconnectsExceeded },
	}
	err := RunJobs(context.Background(), jobs)
	if !errors.Is(err, ErrMaxReconnectsExceeded) {
		t.Fatalf("RunJobs returned %v, want ErrMaxReconnectsExceeded", err)
	}
	select {
	case ctx := <-siblingCtx:
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("sibling context was not canceled after fatal job")
		}
	case <-time.After(time.Second):
		t.Fatal("sibling job never started")
	}

	// Parent cancellation => graceful nil.
	parent, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunJobs(parent, []Job{
			func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		})
	}()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled RunJobs should return nil, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunJobs did not return after parent cancel")
	}
}

// TestKeySetDedup verifies the bounded key set semantics.
func TestKeySetDedup(t *testing.T) {
	ks := NewKeySet(4)
	if ks.Add("a") {
		t.Fatal("first add should not be duplicate")
	}
	if !ks.Add("a") {
		t.Fatal("second add must report duplicate")
	}
	if ks.Contains("b") {
		t.Fatal("b should not exist")
	}
	for i := 0; i < 10; i++ {
		ks.Add(fmt.Sprintf("k%d", i))
	}
	// "a" may have been evicted by the tiny LRU; the important guarantee is that
	// a live key reports duplicate consistently.
	if !ks.Add("k9") {
		t.Fatal("recent key k9 must be present")
	}
}

// TestTwoQueriesIsolation verifies that one query's terminal shard failure is
// reported by the supervisor while the other query's already-dispatched work
// is fully committed exactly once and its job is allowed to drain/stop rather
// than having its channels torn down under it.
func TestTwoQueriesIsolation(t *testing.T) {
	// Healthy query: instant backfill of blocks 1..10, then lives on a fake sub.
	goodSrc := &fakeSource{
		targets:   []Target{{ID: "good/ev"}},
		headQueue: []uint64{10, 10},
		fetchFn:   func(_ Target, from, to uint64) ([]Record, error) { return rangeRecords(from, to), nil },
	}
	goodCm := newFakeCommitter()
	goodOpts := testOptions()
	goodRunner := NewQueryRunner("good", 1, 10, goodSrc, goodCm, goodOpts, nil)

	// Failing query: its only shard fails (after a short delay so the healthy
	// query reaches its live phase first) with zero retries.
	badSrc := &fakeSource{
		targets:   []Target{{ID: "bad/ev"}},
		headQueue: []uint64{10},
		fetchFn: func(_ Target, _, _ uint64) ([]Record, error) {
			time.Sleep(300 * time.Millisecond)
			return nil, errors.New("shard permanently unavailable")
		},
	}
	badCm := newFakeCommitter()
	badOpts := testOptions()
	badOpts.MaxShardRetries = 0
	badRunner := NewQueryRunner("bad", 1, 10, badSrc, badCm, badOpts, nil)

	err := RunJobs(context.Background(), []Job{goodRunner.Run, badRunner.Run})
	if !errors.Is(err, ErrMaxShardRetries) {
		t.Fatalf("RunJobs error = %v, want ErrMaxShardRetries from the failing query", err)
	}

	// The healthy query must have committed every backfill block exactly once
	// before the coordinated shutdown.
	for b := uint64(1); b <= 10; b++ {
		key := fmt.Sprintf("log-%d", b)
		if n := goodCm.successCount(key); n != 1 {
			t.Errorf("healthy query key %s committed %d times, want 1", key, n)
		}
	}
	if goodCm.totalCommits() != 10 {
		t.Errorf("healthy query commit calls = %d, want 10", goodCm.totalCommits())
	}

	// The failing query never committed anything.
	if badCm.totalCommits() != 0 {
		t.Errorf("failing query should have no successful commits, got %d", badCm.totalCommits())
	}
}
