package reconciler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/entityhash"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	mnp "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// countingStreamMetrics is a Metrics sink that records every counter so the
// acceptance scenarios can observe metric changes directly. It also implements
// the optional streamOutcomeRecorder used by the processor for the classified
// outcome counter.
type countingStreamMetrics struct {
	handleOK       atomic.Int64
	handleFail     atomic.Int64
	logCreateOK    atomic.Int64
	logCreateFail  atomic.Int64
	requeue        atomic.Int64
	graphOK        atomic.Int64
	graphFail      atomic.Int64
	startupAttempt atomic.Int64

	outcomeMu sync.Mutex
	outcomes  map[string]int64
}

func (m *countingStreamMetrics) SetServiceInfo(context.Context, string) {}
func (m *countingStreamMetrics) RecordServiceStartupAttempt(context.Context, bool) {
	m.startupAttempt.Add(1)
}
func (m *countingStreamMetrics) RecordHandleMessage(_ context.Context, success bool) {
	if success {
		m.handleOK.Add(1)
	} else {
		m.handleFail.Add(1)
	}
}
func (m *countingStreamMetrics) RecordIngestionLogCreate(_ context.Context, success bool) {
	if success {
		m.logCreateOK.Add(1)
	} else {
		m.logCreateFail.Add(1)
	}
}
func (m *countingStreamMetrics) RecordIngestionLogRequeue(context.Context)          { m.requeue.Add(1) }
func (m *countingStreamMetrics) RecordChangeSetCreate(context.Context, bool, int64) {}
func (m *countingStreamMetrics) RecordChangeSetApply(context.Context, bool, int64)  {}
func (m *countingStreamMetrics) RecordGraphUpsert(_ context.Context, success bool, _ string, _ float64) {
	if success {
		m.graphOK.Add(1)
	} else {
		m.graphFail.Add(1)
	}
}

func (m *countingStreamMetrics) RecordStreamMessageOutcome(_ context.Context, outcome, reason string) {
	key := outcome + "|" + reason
	m.outcomeMu.Lock()
	defer m.outcomeMu.Unlock()
	if m.outcomes == nil {
		m.outcomes = make(map[string]int64)
	}
	m.outcomes[key]++
}

func (m *countingStreamMetrics) OutcomeCount(outcome, reason string) int64 {
	m.outcomeMu.Lock()
	defer m.outcomeMu.Unlock()
	return m.outcomes[outcome+"|"+reason]
}

// acceptanceHarness wires the REAL IngestionProcessor consume path against a
// local miniredis (default stream name + default consumer group) with mock
// Ops and counting metrics. The inspector client is separate from the client
// the processor owns and closes on Stop, so stream state stays observable
// after shutdown.
type acceptanceHarness struct {
	t         *testing.T
	server    *miniredis.Miniredis
	inspect   *redis.Client
	ops       *mocks.IngestionProcessorOps
	metrics   *countingStreamMetrics
	proc      *IngestionProcessor
	ctx       context.Context
	cancel    context.CancelFunc
	startDone chan error
}

func newAcceptanceHarness(t *testing.T, hostname string) *acceptanceHarness {
	t.Helper()
	server := miniredis.RunT(t)
	server.DB(1)

	inspect := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 1})
	streamClient := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 1})
	redisClient := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 0})
	t.Cleanup(func() { _ = inspect.Close() })

	opsMock := mocks.NewIngestionProcessorOps(t)
	metrics := &countingStreamMetrics{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	proc, err := NewIngestionProcessor(context.Background(), logger, Config{}, redisClient, streamClient,
		DefaultRedisStreamID, DefaultRedisConsumerGroup, opsMock, metrics)
	require.NoError(t, err)
	// Deterministic consumer identity so a second harness on the same server
	// acts as a restarted instance with the same PEL ownership.
	proc.hostname = hostname

	// Pre-create the group at "0" so entries added before the processor's own
	// "$" creation are delivered. BUSYGROUP is tolerated.
	require.NoError(t, inspect.XGroupCreateMkStream(context.Background(),
		DefaultRedisStreamID, DefaultRedisConsumerGroup, "0").Err())

	h := &acceptanceHarness{
		t:       t,
		server:  server,
		inspect: inspect,
		ops:     opsMock,
		metrics: metrics,
		proc:    proc,
	}
	t.Cleanup(func() { _ = proc.Stop() })
	return h
}

func (h *acceptanceHarness) start() {
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.startDone = make(chan error, 1)
	go func() { h.startDone <- h.proc.Start(h.ctx) }()
}

// stopDrain calls Stop and waits for Start to return (graceful drain done).
func (h *acceptanceHarness) stopDrain() {
	h.t.Helper()
	require.NoError(h.t, h.proc.Stop())
	select {
	case err := <-h.startDone:
		require.NoError(h.t, err)
	case <-time.After(10 * time.Second):
		h.t.Fatal("Start did not return after Stop")
	}
}

func (h *acceptanceHarness) addRequest(req *diodepb.IngestRequest) string {
	h.t.Helper()
	data, err := proto.Marshal(req)
	require.NoError(h.t, err)
	compressed := testCompressBrotli(h.t, data)
	id, err := h.inspect.XAdd(context.Background(), &redis.XAddArgs{
		Stream: DefaultRedisStreamID,
		Values: map[string]any{
			"request":      string(compressed),
			"encoding":     "br",
			"ingestion_ts": strconv.FormatInt(time.Now().UnixNano(), 10),
		},
	}).Result()
	require.NoError(h.t, err)
	return id
}

func (h *acceptanceHarness) xlen() int64 {
	n, err := h.inspect.XLen(context.Background(), DefaultRedisStreamID).Result()
	require.NoError(h.t, err)
	return n
}

func (h *acceptanceHarness) pendingCount() int64 {
	pending, err := h.inspect.XPending(context.Background(), DefaultRedisStreamID, DefaultRedisConsumerGroup).Result()
	require.NoError(h.t, err)
	return pending.Count
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s: %s", timeout, msg)
}

func acceptanceRequest(id string, entities []*diodepb.Entity) *diodepb.IngestRequest {
	return &diodepb.IngestRequest{
		Id:                 id,
		ProducerAppName:    "acceptance-app",
		ProducerAppVersion: "1.0",
		SdkName:            "acceptance-sdk",
		SdkVersion:         "1.0",
		Entities:           entities,
	}
}

func successBulkResults(logs []*reconcilerpb.IngestionLog) []*ops.CreateIngestionLogResult {
	results := make([]*ops.CreateIngestionLogResult, len(logs))
	for i, l := range logs {
		results[i] = &ops.CreateIngestionLogResult{ID: int32(i + 1), IngestionLog: l}
	}
	return results
}

// TestAcceptance_RecoverableBatchFailureRedelivers is scenario 1: a batch
// create failure (transient dependency outage) must leave the stream entry in
// the consumer PEL as a re-delivery trace (XLEN and XPENDING both 1), be
// retried with backoff, and drain exactly once after the dependency recovers.
func TestAcceptance_RecoverableBatchCreateFailureRedelivers(t *testing.T) {
	withFastStreamTiming(t)
	withShortGracefulShutdown(t, 5*time.Second)

	h := newAcceptanceHarness(t, "acceptance-retry")
	var bulkCalls atomic.Int32
	var failGate atomic.Bool
	failGate.Store(true)

	h.ops.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	h.ops.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { bulkCalls.Add(1) }).
		Return(func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) ([]*ops.CreateIngestionLogResult, error) {
			if failGate.Load() {
				return nil, errors.New("postgres: connection refused")
			}
			return successBulkResults(logs), nil
		})

	h.start()
	h.addRequest(acceptanceRequest("req-retry", []*diodepb.Entity{siteEntity("site-retry")}))

	waitForCondition(t, 5*time.Second, func() bool { return h.metrics.handleFail.Load() >= 1 }, "failure metric after batch create error")

	// While the dependency is down every attempt is recoverable; the single
	// stream element must be retained exactly once in both XLEN and the PEL.
	require.Equal(t, int64(1), h.xlen(), "recoverable failure must not delete the entry")
	require.Equal(t, int64(1), h.pendingCount(), "recoverable failure must keep the entry pending for redelivery")
	st := h.proc.StreamMessageStats()
	require.GreaterOrEqual(t, st.RetryableFailures, int64(1))
	require.Equal(t, int64(0), st.PermanentFailures)

	// Dependency recovers: the retained entry is redelivered and fully drained.
	failGate.Store(false)
	waitForCondition(t, 10*time.Second, func() bool { return h.xlen() == 0 && h.pendingCount() == 0 }, "stream and PEL drained after recovery")
	waitForCondition(t, 2*time.Second, func() bool { return h.metrics.handleOK.Load() >= 1 }, "success metric after redelivery")

	st = h.proc.StreamMessageStats()
	require.Equal(t, int64(1), st.Processed)
	require.GreaterOrEqual(t, st.Redeliveries, int64(1), "the successful attempt must be a PEL redelivery")
	require.Equal(t, int64(0), st.PermanentFailures)
	require.Equal(t, int64(0), st.AckFailures)
	require.Equal(t, int64(0), st.DeleteFailures)
	// One bulk call per failed attempt plus the single successful attempt:
	// the stream entry was never duplicated.
	require.Equal(t, int64(bulkCalls.Load()), st.RetryableFailures+st.Processed)
	require.GreaterOrEqual(t, h.metrics.OutcomeCount(streamOutcomeRetryable, streamReasonBulkCreate), int64(1))
	require.Equal(t, int64(1), h.metrics.OutcomeCount(streamOutcomeProcessed, ""))

	h.stopDrain()
	require.Equal(t, int64(0), h.xlen())
	require.Equal(t, int64(0), h.pendingCount())
}

// TestAcceptance_DuplicateEntitiesStableAndIsolated is scenario 2 at the
// processor boundary: one request mixes a duplicate of an IGNORED log (must be
// ignored, no requeue), a duplicate of a FAILED log (must requeue exactly
// once), and a brand-new entity. Repeating the same report reproduces the
// same deterministic decisions; per-entity results never contaminate each
// other or inflate the requeue count.
func TestAcceptance_DuplicateEntitiesStableAndIsolated(t *testing.T) {
	withFastStreamTiming(t)
	withShortGracefulShutdown(t, 5*time.Second)

	h := newAcceptanceHarness(t, "acceptance-dup")
	var bulkCalls atomic.Int32

	h.ops.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	h.ops.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { bulkCalls.Add(1) }).
		Return(func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) ([]*ops.CreateIngestionLogResult, error) {
			require.Len(t, logs, 3)
			results := make([]*ops.CreateIngestionLogResult, 3)
			// Existing rule (see BulkMarkDuplicates SQL): IGNORED(6) keeps state;
			// FAILED(4) is drift-eligible and is requeued to QUEUED(1).
			results[0] = &ops.CreateIngestionLogResult{
				ID: 101, IngestionLog: &reconcilerpb.IngestionLog{Id: "prior-ignored", State: reconcilerpb.State_IGNORED}, WasDuplicate: true,
			}
			results[1] = &ops.CreateIngestionLogResult{
				ID: 102, IngestionLog: &reconcilerpb.IngestionLog{Id: "prior-failed", State: reconcilerpb.State_QUEUED}, WasDuplicate: true, Requeued: true,
			}
			results[2] = &ops.CreateIngestionLogResult{
				ID: 103, IngestionLog: logs[2], WasDuplicate: false,
			}
			return results, nil
		})

	entities := []*diodepb.Entity{siteEntity("site-ignored"), siteEntity("site-failed"), siteEntity("site-new")}
	h.start()
	h.addRequest(acceptanceRequest("req-dup-mixed", entities))

	waitForCondition(t, 5*time.Second, func() bool { return h.xlen() == 0 && h.pendingCount() == 0 }, "mixed duplicate request drained")
	waitForCondition(t, 2*time.Second, func() bool { return h.metrics.requeue.Load() == 1 }, "exactly the FAILED duplicate requeued")

	require.Equal(t, int64(3), h.metrics.logCreateOK.Load(), "one create metric per entity result")
	require.Equal(t, int64(1), h.metrics.handleOK.Load())
	require.Equal(t, int64(1), h.proc.StreamMessageStats().Processed)
	require.Equal(t, int64(0), h.proc.StreamMessageStats().RetryableFailures)

	// Same entities reported again: identical state-rule outcome, stable count.
	h.addRequest(acceptanceRequest("req-dup-mixed-again", entities))
	waitForCondition(t, 5*time.Second, func() bool {
		return h.xlen() == 0 && h.pendingCount() == 0 && h.metrics.requeue.Load() == 2
	}, "second identical report drained with one more deterministic requeue")

	require.Equal(t, int64(6), h.metrics.logCreateOK.Load())
	require.Equal(t, int64(2), h.metrics.handleOK.Load())
	require.Equal(t, int32(2), bulkCalls.Load())

	h.stopDrain()
}

// TestAcceptance_DuplicateStateRulesWithRealOps wires the real Ops dedup
// transaction against a mock Repository whose BulkMarkDuplicates answers with
// the same state rule as the production SQL (APPLIED/FAILED/NO_CHANGES ->
// requeue; QUEUED/OPEN/IGNORED/APPLYING -> keep). It proves the processor's
// per-entity result handling is correctly correlated through the bulk path.
func TestAcceptance_DuplicateStateRulesWithRealOps(t *testing.T) {
	withFastStreamTiming(t)
	withShortGracefulShutdown(t, 5*time.Second)

	server := miniredis.RunT(t)
	server.DB(1)
	inspect := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 1})
	streamClient := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 1})
	redisClient := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 0})
	t.Cleanup(func() { _ = inspect.Close() })

	repo := mocks.NewRepository(t)
	nbClient := mnp.NewNetBoxAPI(t)
	metrics := &countingStreamMetrics{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	realOps := NewOps(repo, nbClient, logger, nil)

	proc, err := NewIngestionProcessor(context.Background(), logger, Config{}, redisClient, streamClient,
		DefaultRedisStreamID, DefaultRedisConsumerGroup, realOps, metrics)
	require.NoError(t, err)
	proc.hostname = "acceptance-real-ops"
	t.Cleanup(func() { _ = proc.Stop() })

	require.NoError(t, inspect.XGroupCreateMkStream(context.Background(),
		DefaultRedisStreamID, DefaultRedisConsumerGroup, "0").Err())

	ignoredEntity := siteEntity("site-ignored-rule")
	failedEntity := siteEntity("site-failed-rule")
	fp := entityhash.NewEntityFingerprinter()
	hashIgnored, err := fp.GenerateEntityHash(ignoredEntity)
	require.NoError(t, err)
	hashFailed, err := fp.GenerateEntityHash(failedEntity)
	require.NoError(t, err)

	priors := map[string]*ops.PriorIngestionLog{
		hashIgnored: {ID: 201, IngestionLog: &reconcilerpb.IngestionLog{Id: "prior-ignored", State: reconcilerpb.State_IGNORED, Entity: ignoredEntity}},
		hashFailed:  {ID: 202, IngestionLog: &reconcilerpb.IngestionLog{Id: "prior-failed", State: reconcilerpb.State_FAILED, Entity: failedEntity}},
	}

	repo.EXPECT().WithDedupLocks(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []string, fn func(ops.DedupRepository) error) error {
			return fn(repo)
		})
	repo.On("FindPriorIngestionLogsByEntityHashes", mock.Anything, mock.Anything).Return(priors, nil)
	// Mirror BulkMarkDuplicates SQL RETURNING requeued: id 201 IGNORED -> false,
	// id 202 FAILED -> true.
	repo.On("BulkMarkDuplicates", mock.Anything, mock.MatchedBy(func(increments map[int32]int32) bool {
		return increments[201] == 1 && increments[202] == 1
	})).Return(map[int32]bool{201: false, 202: true}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startDone := make(chan error, 1)
	go func() { startDone <- proc.Start(ctx) }()

	id, err := inspect.XAdd(context.Background(), &redis.XAddArgs{
		Stream: DefaultRedisStreamID,
		Values: map[string]any{
			"request":      string(testCompressBrotli(t, mustMarshalAcceptance(t, acceptanceRequest("req-real-rules", []*diodepb.Entity{ignoredEntity, failedEntity})))),
			"encoding":     "br",
			"ingestion_ts": strconv.FormatInt(time.Now().UnixNano(), 10),
		},
	}).Result()
	require.NoError(t, err)
	_ = id

	waitForCondition(t, 5*time.Second, func() bool {
		n, err := inspect.XLen(context.Background(), DefaultRedisStreamID).Result()
		return err == nil && n == 0
	}, "real-ops duplicate request drained")
	waitForCondition(t, 2*time.Second, func() bool { return metrics.requeue.Load() == 1 }, "only FAILED prior requeued through real ops")

	require.Equal(t, int64(2), metrics.logCreateOK.Load())
	require.Equal(t, int64(1), metrics.handleOK.Load())
	repo.AssertCalled(t, "BulkMarkDuplicates", mock.Anything, mock.MatchedBy(func(increments map[int32]int32) bool {
		return increments[201] == 1 && increments[202] == 1
	}))

	require.NoError(t, proc.Stop())
	select {
	case err := <-startDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after Stop")
	}
}

func mustMarshalAcceptance(t *testing.T, req *diodepb.IngestRequest) []byte {
	t.Helper()
	data, err := proto.Marshal(req)
	require.NoError(t, err)
	return data
}

// TestAcceptance_ShutdownDrainsInFlightBatch is scenario 3: when the shutdown
// signal arrives while the fetched batch is in flight, Stop must wait for the
// whole batch to finish processing and ack/delete cleanup; the loop must not
// fetch new messages after signaling; a repeated Stop is safe; and the stream
// ends with zero entries and zero pending entries (no leak, no double count).
func TestAcceptance_ShutdownDrainsInFlightBatch(t *testing.T) {
	withFastStreamTiming(t)
	withShortGracefulShutdown(t, 5*time.Second)

	h := newAcceptanceHarness(t, "acceptance-shutdown")

	var bulkCalls atomic.Int32
	var bulkStarted sync.Once
	bulkStartedCh := make(chan struct{})
	releaseBulk := make(chan struct{})

	h.ops.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	h.ops.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			bulkCalls.Add(1)
			bulkStarted.Do(func() { close(bulkStartedCh) })
			// The work context must survive the shutdown signal: drain uses a
			// detached work context, not the canceled loop context.
			workCtx := args.Get(0).(context.Context)
			select {
			case <-workCtx.Done():
				t.Errorf("work context was canceled while batch was in flight: %v", workCtx.Err())
			default:
			}
			select {
			case <-releaseBulk:
			case <-time.After(15 * time.Second):
				t.Errorf("timed out waiting for test to release in-flight batch")
			}
		}).
		Return(func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) ([]*ops.CreateIngestionLogResult, error) {
			return successBulkResults(logs), nil
		})

	// All three entries are added before Start so the first read fetches the
	// whole batch (Count 100) and they share one drain unit.
	for i := 0; i < 3; i++ {
		h.addRequest(acceptanceRequest("req-shutdown-"+strconv.Itoa(i),
			[]*diodepb.Entity{siteEntity("site-shutdown-" + strconv.Itoa(i))}))
	}

	h.start()

	select {
	case <-bulkStartedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("BulkCreate never started")
	}
	waitForCondition(t, 2*time.Second, func() bool { return h.pendingCount() == 3 }, "all three batch entries delivered to the PEL")

	stopReturned := make(chan struct{})
	go func() {
		_ = h.proc.Stop()
		close(stopReturned)
	}()

	// Stop must not return while the batch is blocked.
	select {
	case <-stopReturned:
		t.Fatal("Stop returned before the in-flight batch completed")
	case <-time.After(200 * time.Millisecond):
	}

	close(releaseBulk)

	select {
	case <-stopReturned:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return after the in-flight batch was released")
	}
	select {
	case err := <-h.startDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after graceful shutdown")
	}

	waitForCondition(t, 5*time.Second, func() bool { return h.xlen() == 0 && h.pendingCount() == 0 }, "no residual stream/PEL entries after shutdown")

	require.Equal(t, int32(3), bulkCalls.Load(), "every fetched message in the batch was processed")
	st := h.proc.StreamMessageStats()
	require.Equal(t, int64(3), st.Processed)
	require.Equal(t, int64(3), st.DeliveryAttempts)
	require.Equal(t, int64(0), st.RetryableFailures)
	require.Equal(t, int64(0), st.AckFailures)
	require.Equal(t, int64(0), st.DeleteFailures)

	// Repeated shutdown must be idempotent and must not close clients twice
	// in a way that surfaces errors or creates entries.
	require.NoError(t, h.proc.Stop())
	require.Equal(t, int64(0), h.xlen())
	require.Equal(t, int64(0), h.pendingCount())
}

// TestAcceptance_RestartRecoversRetainedEntry verifies restart consistency:
// an entry retained after a recoverable failure under one processor instance
// is redelivered by a fresh instance with the same consumer identity (the
// stable consumer name is group-hostname), drains once, and leaves no residue.
func TestAcceptance_RestartRecoversRetainedEntry(t *testing.T) {
	withFastStreamTiming(t)
	withShortGracefulShutdown(t, 5*time.Second)

	h := newAcceptanceHarness(t, "acceptance-restart")
	var down atomic.Bool
	down.Store(true)
	h.ops.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	h.ops.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) ([]*ops.CreateIngestionLogResult, error) {
			if down.Load() {
				return nil, errors.New("postgres: connection refused")
			}
			return successBulkResults(logs), nil
		})

	h.start()
	h.addRequest(acceptanceRequest("req-restart", []*diodepb.Entity{siteEntity("site-restart")}))
	waitForCondition(t, 5*time.Second, func() bool { return h.metrics.handleFail.Load() >= 1 }, "retained failure before restart")
	require.Equal(t, int64(1), h.xlen())
	require.Equal(t, int64(1), h.pendingCount())

	// Graceful stop of instance 1: the retained entry is intentionally still
	// in the PEL (a recoverable trace), not deleted.
	h.stopDrain()
	require.Equal(t, int64(1), h.xlen(), "retained trace survives processor stop")
	require.Equal(t, int64(1), h.pendingCount())

	// Instance 2: fresh clients/metrics/ops on the same miniredis and the same
	// consumer name (hostname override) -> it owns the PEL entry via the
	// pending scan and redelivers it.
	h2 := newAcceptanceHarnessOnServer(t, h.server, "acceptance-restart")
	h2.ops.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	h2.ops.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) ([]*ops.CreateIngestionLogResult, error) {
			return successBulkResults(logs), nil
		})
	h2.start()

	waitForCondition(t, 10*time.Second, func() bool { return h2.xlen() == 0 && h2.pendingCount() == 0 }, "restarted processor redelivers and drains retained entry")
	require.GreaterOrEqual(t, h2.proc.StreamMessageStats().Redeliveries, int64(1))
	require.Equal(t, int64(1), h2.metrics.handleOK.Load())
	require.Equal(t, int64(0), h2.proc.StreamMessageStats().RetryableFailures)

	h2.stopDrain()
	require.Equal(t, int64(0), h2.xlen())
	require.Equal(t, int64(0), h2.pendingCount())
}

// newAcceptanceHarnessOnServer builds a harness attached to an existing
// miniredis server (used by the restart scenario). The group already exists;
// group creation tolerates BUSYGROUP.
func newAcceptanceHarnessOnServer(t *testing.T, server *miniredis.Miniredis, hostname string) *acceptanceHarness {
	t.Helper()
	inspect := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 1})
	streamClient := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 1})
	redisClient := redis.NewClient(&redis.Options{Addr: server.Addr(), DB: 0})
	t.Cleanup(func() { _ = inspect.Close() })

	opsMock := mocks.NewIngestionProcessorOps(t)
	metrics := &countingStreamMetrics{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	proc, err := NewIngestionProcessor(context.Background(), logger, Config{}, redisClient, streamClient,
		DefaultRedisStreamID, DefaultRedisConsumerGroup, opsMock, metrics)
	require.NoError(t, err)
	proc.hostname = hostname
	t.Cleanup(func() { _ = proc.Stop() })

	err = inspect.XGroupCreateMkStream(context.Background(),
		DefaultRedisStreamID, DefaultRedisConsumerGroup, "0").Err()
	if err != nil && err.Error() != RedisConsumerGroupExistsErrMsg {
		require.NoError(t, err)
	}

	return &acceptanceHarness{
		t:       t,
		server:  server,
		inspect: inspect,
		ops:     opsMock,
		metrics: metrics,
		proc:    proc,
	}
}
