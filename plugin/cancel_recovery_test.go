package plugin

// End-to-end cancellation and recovery tests for an Execute call.
//
// The tests drive [Plugin.execute] directly with a fake row stream whose context
// the test cancels, exactly as the gRPC handler's stream context is cancelled
// when the client cancels the query or the stream breaks. They observe the
// behaviour the task requires:
//
//   - after cancellation no new rows are delivered and no not-yet-started
//     hydrate function runs;
//   - rate limit tokens held by waits aborted by cancellation are returned and
//     the hydrate concurrency slots are released, in both SDK-waits and
//     [Plugin.ClientWaitsForHydrateRateLimit] modes;
//   - a query started immediately after a cancelled one on the same connection
//     and the same shared limiter completes within the rate limit's allowance,
//     instead of blocking forever on leaked tokens or slots;
//   - several queries cancelled concurrently all tear down and the shared
//     concurrency slots are reusable by later queries;
//   - a cache hit runs no hydrate and therefore takes no rate limiter token.
//
// All hydrate/list functions here are top-level named functions: the SDK names
// a hydrate call after the final dot-segment of the Go function name, and
// closures returned by methods all share the name "func1", which would collide
// with the list call and make the column resolve to the list result.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/turbot/steampipe-plugin-sdk/v6/grpc"
	"github.com/turbot/steampipe-plugin-sdk/v6/grpc/proto"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/transform"
	"github.com/turbot/steampipe-plugin-sdk/v6/rate_limiter"
	"golang.org/x/time/rate"
)

const (
	crConnection = "cr_cancel_connection"
	crTable      = "cr_cancel_widget"
	crGateTable  = "cr_cancel_gate"
	crFastTable  = "cr_cancel_fast"
	crLimiter    = "cr_cancel_limiter"

	crStartTimeout   = 5 * time.Second
	crTeardownBound  = 3 * time.Second
	crStopTimeout    = 10 * time.Second
	crRecoverTimeout = 12 * time.Second
	crSettle         = 250 * time.Millisecond
)

type crWidget struct {
	ID int
}

// crActive holds the state of the currently running cancellation test so the
// top-level hydrate functions can reach its counters. Tests in this file are
// sequential (none calls t.Parallel); an atomic pointer keeps any straggler
// hydrate goroutine race-free with the subtest cleanup that clears it.
var crActive atomic.Pointer[crState]

type crState struct {
	// rows is the number of list items the list function streams; tests change
	// it between the cancelled query and the recovery query.
	rows atomic.Int32

	limitedStarted atomic.Int64 // entries of the tagged limited hydrate
	fastStarted    atomic.Int64 // entries of the instant recovery hydrate
	gateStarted    atomic.Int64 // entries of the gated concurrency hydrate

	inFlight    atomic.Int64
	maxInFlight atomic.Int64

	// releaseGate unblocks gated hydrates still waiting when a test ends;
	// cancellation already unblocks them through their context.
	releaseGate chan struct{}
}

func newCrState(rows int) *crState {
	s := &crState{releaseGate: make(chan struct{})}
	s.rows.Store(int32(rows))
	return s
}

func crTags() map[string]string {
	return map[string]string{"service": "cr-widget"}
}

// crListHydrate is the list call shared by every fixture table.
func crListHydrate(ctx context.Context, d *QueryData, _ *HydrateData) (any, error) {
	st := crActive.Load()
	n := 0
	if st != nil {
		n = int(st.rows.Load())
	}
	for i := 0; i < n; i++ {
		d.StreamListItem(ctx, crWidget{ID: i})
	}
	return nil, nil
}

// crLimitedSDKHydrate is the SDK-waits hydrate: the SDK has already waited for
// the rate limiter before calling it, so an entry means a token wait completed.
func crLimitedSDKHydrate(_ context.Context, _ *QueryData, h *HydrateData) (any, error) {
	if st := crActive.Load(); st != nil {
		st.limitedStarted.Add(1)
	}
	return h.Item.(crWidget).ID, nil
}

// crLimitedClientHydrate is the ClientWaitsForHydrateRateLimit hydrate: it calls
// [WaitForHydrateRateLimit] where the plugin's API client would, immediately
// before its first request.
func crLimitedClientHydrate(ctx context.Context, _ *QueryData, h *HydrateData) (any, error) {
	if st := crActive.Load(); st != nil {
		st.limitedStarted.Add(1)
	}
	WaitForHydrateRateLimit(ctx)
	return h.Item.(crWidget).ID, nil
}

// crFastHydrate is an instant hydrate used by the concurrent recovery queries.
func crFastHydrate(_ context.Context, _ *QueryData, h *HydrateData) (any, error) {
	if st := crActive.Load(); st != nil {
		st.fastStarted.Add(1)
	}
	return h.Item.(crWidget).ID, nil
}

// crGateHydrate simulates an in-flight request that respects cancellation: it
// holds a concurrency slot until its context is cancelled (or the test releases
// the gate).
func crGateHydrate(ctx context.Context, _ *QueryData, h *HydrateData) (any, error) {
	st := crActive.Load()
	if st == nil {
		return h.Item.(crWidget).ID, nil
	}
	st.gateStarted.Add(1)
	n := st.inFlight.Add(1)
	for {
		m := st.maxInFlight.Load()
		if n <= m || st.maxInFlight.CompareAndSwap(m, n) {
			break
		}
	}
	defer st.inFlight.Add(-1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-st.releaseGate:
		return h.Item.(crWidget).ID, nil
	}
}

// crSender is a [row_stream.Sender] whose context the test cancels. It records
// the rows actually delivered while the context was alive.
type crSender struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	rows      []*proto.Row
	delivered atomic.Int64
	rejected  atomic.Int64 // row sends attempted after cancellation
}

func newCrSender() *crSender {
	ctx, cancel := context.WithCancel(context.Background())
	return &crSender{ctx: ctx, cancel: cancel}
}

func (s *crSender) Context() context.Context { return s.ctx }

func (s *crSender) Send(r *proto.ExecuteResponse) error {
	if r == nil || r.Row == nil {
		return nil
	}
	if s.ctx.Err() != nil {
		s.rejected.Add(1)
		return s.ctx.Err()
	}
	s.mu.Lock()
	s.rows = append(s.rows, r.Row)
	s.mu.Unlock()
	s.delivered.Add(1)
	return nil
}

func (s *crSender) rowCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

type crQuery struct {
	sender *crSender
	done   chan error
}

func crExecute(t *testing.T, p *Plugin, table string, columns []string, cacheEnabled bool) *crQuery {
	t.Helper()
	sender := newCrSender()
	req := &proto.ExecuteRequest{
		Table:        table,
		QueryContext: proto.NewQueryContext(columns, nil, -1, nil),
		CallId:       grpc.BuildCallId(),
		Connection:   crConnection,
		ExecuteConnectionData: map[string]*proto.ExecuteConnectionData{
			crConnection: {CacheEnabled: cacheEnabled, CacheTtl: 3600},
		},
		CacheEnabled: cacheEnabled,
		CacheTtl:     3600,
	}
	q := &crQuery{sender: sender, done: make(chan error, 1)}
	go func() {
		q.done <- p.execute(req, sender)
	}()
	return q
}

func (q *crQuery) cancel() { q.sender.cancel() }

// waitDone waits for Execute to return. A timeout is a test failure: a cancelled
// query must wind down instead of leaking its goroutines and slots.
func (q *crQuery) waitDone(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-q.done:
		return err
	case <-time.After(timeout):
		t.Fatalf("Execute did not return within %s", timeout)
		return nil
	}
}

func crWaitUntil(t *testing.T, what string, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func crSlowRateLimiter(bucket int64, fill rate.Limit) *rate_limiter.Definition {
	return &rate_limiter.Definition{
		Name:       crLimiter,
		FillRate:   fill,
		BucketSize: bucket,
		Scope:      []string{"connection"},
		Where:      "service = 'cr-widget'",
	}
}

type crPluginOpts struct {
	clientWaits bool
	cache       bool
	limiter     *rate_limiter.Definition
	gateTable   bool
	fastTable   bool
}

func crNewPlugin(t *testing.T, st *crState, opts crPluginOpts) *Plugin {
	t.Helper()
	crActive.Store(st)
	t.Cleanup(func() { crActive.Store(nil) })

	logger := setupLogger()
	limitedFunc := crLimitedSDKHydrate
	if opts.clientWaits {
		limitedFunc = crLimitedClientHydrate
	}

	p := &Plugin{
		Name:                           "cr-cancel-fixture",
		Logger:                         logger,
		RateLimiters:                   []*rate_limiter.Definition{opts.limiter},
		ClientWaitsForHydrateRateLimit: opts.clientWaits,
		SchemaMode:                     SchemaModeStatic,
	}

	p.TableMap = map[string]*Table{
		crTable: {
			Name: crTable,
			List: &ListConfig{Hydrate: crListHydrate},
			Columns: []*Column{
				{Name: "id", Type: proto.ColumnType_INT, Transform: transform.FromField("ID")},
				{Name: "value", Type: proto.ColumnType_INT, Hydrate: limitedFunc, Transform: transform.FromValue()},
			},
			HydrateConfig: []HydrateConfig{{Func: limitedFunc, Tags: crTags()}},
		},
	}

	if opts.gateTable {
		p.TableMap[crGateTable] = &Table{
			Name: crGateTable,
			List: &ListConfig{Hydrate: crListHydrate},
			Columns: []*Column{
				{Name: "id", Type: proto.ColumnType_INT, Transform: transform.FromField("ID")},
				{Name: "value", Type: proto.ColumnType_INT, Hydrate: crGateHydrate, Transform: transform.FromValue()},
			},
			HydrateConfig: []HydrateConfig{{Func: crGateHydrate, Tags: crTags()}},
		}
	}

	if opts.fastTable {
		p.TableMap[crFastTable] = &Table{
			Name: crFastTable,
			List: &ListConfig{Hydrate: crListHydrate},
			Columns: []*Column{
				{Name: "id", Type: proto.ColumnType_INT, Transform: transform.FromField("ID")},
				{Name: "value", Type: proto.ColumnType_INT, Hydrate: crFastHydrate, Transform: transform.FromValue()},
			},
			HydrateConfig: []HydrateConfig{{Func: crFastHydrate, Tags: crTags()}},
		}
	}

	p.initialise(logger)

	cfg := &proto.ConnectionConfig{
		Connection:      crConnection,
		Plugin:          p.Name,
		PluginShortName: "cr-fixture",
		PluginInstance:  p.Name,
	}
	failed, err := p.setAllConnectionConfigs([]*proto.ConnectionConfig{cfg}, 32)
	if err != nil || len(failed) > 0 {
		t.Fatalf("setAllConnectionConfigs: err=%v failed=%v", err, failed)
	}
	if opts.cache {
		if err := p.setCacheOptions(&proto.SetCacheOptionsRequest{Enabled: true, Ttl: 3600, MaxSizeMb: 64}); err != nil {
			t.Fatalf("setCacheOptions(enabled): %v", err)
		}
	} else {
		if err := p.setCacheOptions(&proto.SetCacheOptionsRequest{Enabled: false, MaxSizeMb: 32}); err != nil {
			t.Fatalf("setCacheOptions(disabled): %v", err)
		}
	}
	return p
}

// crAssertQuiet waits a short window and confirms the cancelled stream receives
// no further rows after Execute has returned.
func crAssertQuiet(t *testing.T, q *crQuery, before int) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	if got := q.sender.rowCount(); got != before {
		t.Fatalf("the cancelled stream delivered %d more rows after teardown (before=%d)", got-before, before)
	}
}

// TestCancel_RateLimitWait_TeardownAndRecovery covers the cache-disabled path in
// both rate-limit modes: a query blocked behind a one-token slow limiter is
// cancelled while its second call waits, tears down promptly, and a same
// connection query right after completes within the rate allowance.
func TestCancel_RateLimitWait_TeardownAndRecovery(t *testing.T) {
	for _, clientWaits := range []bool{false, true} {
		t.Run(fmt.Sprintf("clientWaits=%v", clientWaits), func(t *testing.T) {
			st := newCrState(2)
			// one burst token, one token per second: the first call takes the
			// burst token at once, the second waits about a second.
			p := crNewPlugin(t, st, crPluginOpts{
				clientWaits: clientWaits,
				cache:       false,
				limiter:     crSlowRateLimiter(1, 1),
			})

			q1 := crExecute(t, p, crTable, []string{"id", "value"}, false)

			if clientWaits {
				// every hydrate function is entered immediately; the queued one
				// is blocked inside WaitForHydrateRateLimit.
				crWaitUntil(t, "all client-wait hydrate calls entered", crStartTimeout,
					func() bool { return st.limitedStarted.Load() == 2 })
			} else {
				// the SDK calls the first hydrate only after its immediate token wait.
				crWaitUntil(t, "the immediate SDK-wait hydrate started", crStartTimeout,
					func() bool { return st.limitedStarted.Load() == 1 })
			}
			// give the queued wait time to register its reservation
			time.Sleep(crSettle)

			startedAtCancel := st.limitedStarted.Load()
			cancelAt := time.Now()
			q1.cancel()

			if err := q1.waitDone(t, crStopTimeout); err != nil {
				t.Logf("cancelled Execute returned error (expected on cancellation): %v", err)
			}
			if teardown := time.Since(cancelAt); teardown > crTeardownBound {
				t.Fatalf("cancelled Execute took %s to return, want under %s", teardown, crTeardownBound)
			}
			crAssertQuiet(t, q1, q1.sender.rowCount())

			// No hydrate function may start after cancellation. In SDK mode the
			// queued call is still inside its token wait when cancelled, so the
			// SDK must not invoke the function once the wait is aborted.
			if !clientWaits {
				if got := st.limitedStarted.Load(); got != 1 {
					t.Fatalf("SDK-waits hydrate started %d times after cancel, want 1 (the call that had its token)", got)
				}
			} else if got := st.limitedStarted.Load(); got != 2 {
				t.Fatalf("client-waits hydrate entries = %d, want 2", got)
			}

			// Recovery: the same connection and the same shared limiter. The
			// cancelled second reservation was returned; with the burst token
			// already spent by Q1's first call the recovery query's one call
			// waits at most the one-second refill.
			st.rows.Store(1)
			q2 := crExecute(t, p, crTable, []string{"id", "value"}, false)
			recStart := time.Now()
			if err := q2.waitDone(t, crRecoverTimeout); err != nil {
				t.Fatalf("recovery query returned error: %v", err)
			}
			if took := time.Since(recStart); took > 5*time.Second {
				t.Fatalf("recovery query took %s, beyond the rate allowance (~1s refill): tokens or slots leaked", took)
			}
			if rows := q2.sender.rowCount(); rows != 1 {
				t.Fatalf("recovery query delivered %d rows, want 1", rows)
			}
			if got := st.limitedStarted.Load(); got != startedAtCancel+1 {
				t.Fatalf("recovery hydrate runs = %d total starts, want %d (Q1=%d plus one recovery call)",
					got, startedAtCancel+1, startedAtCancel)
			}
		})
	}
}

// TestCancel_CacheEnabled_ReachesScanAndRecovers is the regression test for the
// cache path: with caching enabled Execute builds its own cancellable context
// detached from the stream context; cancelling the stream must cancel that
// context too (when no joined subscriber remains), so a scan blocked on a slow
// token wait tears down instead of running to completion and holding the shared
// limiter for tens of seconds.
func TestCancel_CacheEnabled_ReachesScanAndRecovers(t *testing.T) {
	for _, clientWaits := range []bool{false, true} {
		t.Run(fmt.Sprintf("clientWaits=%v", clientWaits), func(t *testing.T) {
			st := newCrState(2)
			// one token every four seconds: the second call's wait is long, so a
			// context that does not follow the stream cancellation is still
			// blocked well past the teardown bound.
			p := crNewPlugin(t, st, crPluginOpts{
				clientWaits: clientWaits,
				cache:       true,
				limiter:     crSlowRateLimiter(1, 0.25),
			})
			if p.queryCache == nil || !p.queryCache.Enabled {
				t.Fatal("test fixture cache is not enabled")
			}

			q1 := crExecute(t, p, crTable, []string{"id", "value"}, true)
			if clientWaits {
				crWaitUntil(t, "all client-wait hydrate calls entered", crStartTimeout,
					func() bool { return st.limitedStarted.Load() == 2 })
			} else {
				crWaitUntil(t, "the immediate SDK-wait hydrate started", crStartTimeout,
					func() bool { return st.limitedStarted.Load() == 1 })
			}
			time.Sleep(crSettle)

			cancelAt := time.Now()
			q1.cancel()
			if err := q1.waitDone(t, crTeardownBound+2*time.Second); err != nil {
				t.Logf("cancelled cached Execute returned error (expected on cancellation): %v", err)
			}
			if teardown := time.Since(cancelAt); teardown > crTeardownBound {
				t.Fatalf("cached Execute took %s to return after stream cancel, want under %s: the cancel signal did not reach the scan",
					teardown, crTeardownBound)
			}
			crAssertQuiet(t, q1, q1.sender.rowCount())

			if !clientWaits && st.limitedStarted.Load() != 1 {
				t.Fatalf("SDK-waits hydrate started %d times after cancel, want 1", st.limitedStarted.Load())
			}

			// The cancelled scan must not leave the shared limiter exhausted:
			// a same-table same-connection query now completes after at most the
			// four-second refill, well inside the recovery timeout.
			st.rows.Store(1)
			q2 := crExecute(t, p, crTable, []string{"id", "value"}, true)
			recStart := time.Now()
			if err := q2.waitDone(t, crRecoverTimeout); err != nil {
				t.Fatalf("recovery cached query returned error: %v", err)
			}
			if took := time.Since(recStart); took > 8*time.Second {
				t.Fatalf("recovery cached query took %s, beyond the slow limiter's allowance (~4s): token leaked", took)
			}
			if rows := q2.sender.rowCount(); rows != 1 {
				t.Fatalf("recovery cached query delivered %d rows, want 1", rows)
			}

			// The recovery query populated the cache; a further identical query
			// must be a cache hit and run no hydrate.
			q3 := crExecute(t, p, crTable, []string{"id", "value"}, true)
			if err := q3.waitDone(t, crRecoverTimeout); err != nil {
				t.Fatalf("cache-hit query returned error: %v", err)
			}
			if rows := q3.sender.rowCount(); rows != 1 {
				t.Fatalf("cache-hit query delivered %d rows, want 1", rows)
			}
			if hits := p.queryCache.Stats.Hits.Load(); hits < 1 {
				t.Fatalf("cache stats Hits = %d, want at least 1", hits)
			}
		})
	}
}

// TestCancel_ConcurrentQueries_ReleaseSlotsAndRecover cancels four Executes at
// once while their hydrate calls share a concurrency-limited limiter (max 4
// slots). Every cancelled query must return, all in-flight calls must finish
// and release the slots, and later concurrent queries must run.
func TestCancel_ConcurrentQueries_ReleaseSlotsAndRecover(t *testing.T) {
	st := newCrState(5)
	p := crNewPlugin(t, st, crPluginOpts{
		clientWaits: false,
		cache:       false,
		limiter: &rate_limiter.Definition{
			Name:           crLimiter,
			MaxConcurrency: 4,
			Scope:          []string{"connection"},
			Where:          "service = 'cr-widget'",
		},
		gateTable: true,
		fastTable: true,
	})

	const nQueries = 4
	queries := make([]*crQuery, nQueries)
	for i := 0; i < nQueries; i++ {
		queries[i] = crExecute(t, p, crGateTable, []string{"id", "value"}, false)
	}

	// wait until the shared semaphore is saturated by gated in-flight calls
	crWaitUntil(t, "4 gated hydrate calls in flight", crStartTimeout,
		func() bool { return st.inFlight.Load() == 4 })
	if got := st.maxInFlight.Load(); got > 4 {
		t.Fatalf("max concurrent hydrate calls = %d, want at most 4", got)
	}
	startedAtCancel := st.gateStarted.Load()

	// cancel all queries concurrently
	var cancelWg sync.WaitGroup
	for _, q := range queries {
		cancelWg.Add(1)
		go func(q *crQuery) { defer cancelWg.Done(); q.cancel() }(q)
	}
	cancelWg.Wait()

	for i, q := range queries {
		if err := q.waitDone(t, crStopTimeout); err != nil {
			t.Logf("concurrent cancelled query %d returned: %v", i, err)
		}
		crAssertQuiet(t, q, q.sender.rowCount())
	}

	crWaitUntil(t, "all gated calls released their slots", crStopTimeout,
		func() bool { return st.inFlight.Load() == 0 })
	// give late start loops a moment to churn through the released slots
	time.Sleep(500 * time.Millisecond)
	if got := st.inFlight.Load(); got != 0 {
		t.Fatalf("in-flight hydrate calls after cancellation: %d, want 0 (semaphore leak)", got)
	}
	if got := st.gateStarted.Load(); got > startedAtCancel {
		t.Fatalf("%d gate hydrate(s) started after the cancel wave (started at cancel=%d, now=%d): unstarted hydrates were launched",
			got-startedAtCancel, startedAtCancel, got)
	}

	// Recovery: two concurrent queries on the instant-hydrate table share the
	// same limiter instance and its four slots. Both Executes run concurrently;
	// waiting on their done channels sequentially lets both progress.
	const recoveryRows = 3
	st.rows.Store(recoveryRows)
	const nRecover = 2
	recQueries := make([]*crQuery, nRecover)
	for i := 0; i < nRecover; i++ {
		recQueries[i] = crExecute(t, p, crFastTable, []string{"id", "value"}, false)
	}
	for i, q := range recQueries {
		if err := q.waitDone(t, crRecoverTimeout); err != nil {
			t.Fatalf("concurrent recovery query %d failed: %v", i, err)
		}
	}
	for _, q := range recQueries {
		if rows := q.sender.rowCount(); rows != recoveryRows {
			t.Fatalf("recovery query delivered %d rows, want %d", rows, recoveryRows)
		}
	}
	if got := st.fastStarted.Load(); got != int64(nRecover*recoveryRows) {
		t.Fatalf("fast hydrate runs = %d, want %d", got, nRecover*recoveryRows)
	}
}

// TestCacheHit_DoesNotAcquireRateLimitToken proves the cache-hit path does not
// touch the hydrate rate limiter: the single slow token is spent by the
// miss query, so a second identical query that wrongly ran hydrates would
// block for the refill interval instead of returning the cached row at once.
func TestCacheHit_DoesNotAcquireRateLimitToken(t *testing.T) {
	st := newCrState(1)
	p := crNewPlugin(t, st, crPluginOpts{
		clientWaits: false,
		cache:       true,
		limiter:     crSlowRateLimiter(1, 0.01), // one token per 100s
	})

	q1 := crExecute(t, p, crTable, []string{"id", "value"}, true)
	if err := q1.waitDone(t, crRecoverTimeout); err != nil {
		t.Fatalf("cache-miss query failed: %v", err)
	}
	if rows := q1.sender.rowCount(); rows != 1 {
		t.Fatalf("miss query delivered %d rows, want 1", rows)
	}
	if got := st.limitedStarted.Load(); got != 1 {
		t.Fatalf("miss hydrate runs = %d, want 1", got)
	}

	q2 := crExecute(t, p, crTable, []string{"id", "value"}, true)
	start := time.Now()
	if err := q2.waitDone(t, 5*time.Second); err != nil {
		t.Fatalf("cache-hit query failed or blocked on a rate limiter token: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("cache-hit query took %s: it ran hydrates and waited for a token", took)
	}
	if rows := q2.sender.rowCount(); rows != 1 {
		t.Fatalf("cache-hit query delivered %d rows, want 1", rows)
	}
	if got := st.limitedStarted.Load(); got != 1 {
		t.Fatalf("hydrate ran %d times total after cache hit, want 1 (cache hit must not run hydrates)", got)
	}
	if hits := p.queryCache.Stats.Hits.Load(); hits < 1 {
		t.Fatalf("cache stats Hits = %d, want >= 1", hits)
	}
}
