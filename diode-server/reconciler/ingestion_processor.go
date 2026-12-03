package reconciler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/entityhash"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/gen/netbox"
	"github.com/netboxlabs/diode/diode-server/graph"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
	"github.com/netboxlabs/diode/diode-server/sentry"
	"github.com/netboxlabs/diode/diode-server/telemetry"
)

const (
	// DefaultRedisStreamID is the default redis stream id for ingestion
	DefaultRedisStreamID = "diode.v1.ingest-stream"

	// DefaultRedisConsumerGroup is the default redis consumer group for ingestion
	DefaultRedisConsumerGroup = "diode-reconciler"

	// RedisIngestEntityIndexName is the name of the redis index for ingest entities
	RedisIngestEntityIndexName = "ingest-entity"

	// RedisConsumerGroupExistsErrMsg is the error message returned by the redis client when the consumer group already exists
	RedisConsumerGroupExistsErrMsg = "BUSYGROUP Consumer Group name already exists"
)

// Stream delivery outcome classifications. The outcome drives the explicit
// correspondence between processing result and the stream's ACK/DELETE actions:
//
//   - processed/partial/permanent are terminal: the entry is XAcked and XDeled.
//     "permanent" marks a poison entry (undecodable envelope / no valid entity)
//     that identical redelivery could never fix, so it is counted separately
//     and removed instead of looping forever.
//   - retryable is transient (e.g. the ingestion-log batch write failed): the
//     entry is deliberately left unacked in the consumer group PEL, which is
//     the re-delivery trace. The pending scan and stale-claim path redeliver it.
const (
	streamOutcomeProcessed = "processed"
	streamOutcomePartial   = "partial"
	streamOutcomeRetryable = "retryable"
	streamOutcomePermanent = "permanent"
	streamOutcomeCleanup   = "cleanup_error"
)

// Stable machine-readable reason tags attached to outcome metrics/logs.
const (
	streamReasonMissingRequest   = "missing_request_field"
	streamReasonDecompress       = "brotli_decompress_failed"
	streamReasonUnmarshal        = "protobuf_unmarshal_failed"
	streamReasonNoValidEntities  = "no_valid_entities"
	streamReasonEntityValidation = "entity_validation_errors"
	streamReasonBulkCreate       = "bulk_create_ingestion_logs"
	streamReasonAck              = "xack_failed"
	streamReasonDelete           = "xdel_failed"
)

// Timing knobs. Vars (not consts) so package-internal tests can shrink them
// instead of waiting on production cadence.
var (
	// streamReadBlock is the BLOCK duration for each XREADGROUP cycle. It must
	// be finite: the loop interleaves new-entry reads (">") with pending-PEL
	// redelivery scans ("0"), so an infinite block on ">" would starve the
	// retry phase. The blocked read also paces idle cycles and is interrupted
	// immediately by ctx cancellation during shutdown.
	streamReadBlock = 250 * time.Millisecond

	// streamRetryBaseDelay is the first redelivery backoff for an entry whose
	// handling failed with a recoverable error.
	streamRetryBaseDelay = 200 * time.Millisecond

	// streamRetryMaxDelay caps the exponential redelivery backoff per entry.
	streamRetryMaxDelay = 10 * time.Second

	// streamOrphanReclaimMinIdle is how long a PEL entry must have been idle
	// before XAUTOCLAIM steals it from its current consumer. This recovers
	// entries left by a crashed/restarted consumer (the consumer name embeds the
	// hostname, so a rescheduled pod is a different consumer) without stealing
	// entries this processor is already pacing itself.
	streamOrphanReclaimMinIdle = 30 * time.Second

	// streamCleanupAttempts bounds retries of the terminal XACK/XDEL housekeeping.
	streamCleanupAttempts = 5

	// streamCleanupRetryDelay is the initial delay between cleanup retries
	// (doubled per attempt, capped by the attempt count).
	streamCleanupRetryDelay = 100 * time.Millisecond
)

// messageDisposition is the ACK/DELETE decision for one delivery attempt.
type messageDisposition int

const (
	// dispositionTerminal settles the entry: XACK then XDEL.
	dispositionTerminal messageDisposition = iota
	// dispositionRetryable retains the entry in the group PEL for redelivery.
	dispositionRetryable
)

// StreamMessageStats is a point-in-time snapshot of the processor's stream
// delivery counters. Counters are per delivery ATTEMPT, so a redelivered
// entry contributes one attempt per try while the stream itself holds exactly
// one entry — the two never double-count the same stream element.
type StreamMessageStats struct {
	DeliveryAttempts       int64
	Redeliveries           int64
	Processed              int64
	Partial                int64
	PermanentFailures      int64
	RetryableFailures      int64
	EntityValidationErrors int64
	AckFailures            int64
	DeleteFailures         int64
}

// streamStats holds the atomic counters behind StreamMessageStats.
type streamStats struct {
	deliveryAttempts       atomic.Int64
	redeliveries           atomic.Int64
	processed              atomic.Int64
	partial                atomic.Int64
	permanentFailures      atomic.Int64
	retryableFailures      atomic.Int64
	entityValidationErrors atomic.Int64
	ackFailures            atomic.Int64
	deleteFailures         atomic.Int64
}

func (s *streamStats) snapshot() StreamMessageStats {
	return StreamMessageStats{
		DeliveryAttempts:       s.deliveryAttempts.Load(),
		Redeliveries:           s.redeliveries.Load(),
		Processed:              s.processed.Load(),
		Partial:                s.partial.Load(),
		PermanentFailures:      s.permanentFailures.Load(),
		RetryableFailures:      s.retryableFailures.Load(),
		EntityValidationErrors: s.entityValidationErrors.Load(),
		AckFailures:            s.ackFailures.Load(),
		DeleteFailures:         s.deleteFailures.Load(),
	}
}

// streamOutcomeRecorder is the optional classification metric sink. The
// concrete *MetricRecorder implements it; test doubles that only implement the
// Metrics interface simply skip the extra counter.
type streamOutcomeRecorder interface {
	RecordStreamMessageOutcome(ctx context.Context, outcome, reason string)
}

// streamRetryTracker keeps per-entry redelivery backoff state for the single
// consume goroutine. It is not safe for concurrent use; all access happens on
// the consume loop goroutine (direct handleStreamMessage tests construct their
// own tracker or leave the processor's lazily-initialized one).
type streamRetryTracker struct {
	attempts  map[string]int
	notBefore map[string]time.Time
	baseDelay time.Duration
	maxDelay  time.Duration
}

func newStreamRetryTracker() *streamRetryTracker {
	return &streamRetryTracker{
		attempts:  make(map[string]int),
		notBefore: make(map[string]time.Time),
		baseDelay: streamRetryBaseDelay,
		maxDelay:  streamRetryMaxDelay,
	}
}

// due reports whether the entry's backoff has elapsed (or it has no schedule).
func (t *streamRetryTracker) due(id string) bool {
	notBefore, ok := t.notBefore[id]
	if !ok {
		return true
	}
	return !time.Now().Before(notBefore)
}

// markFailed schedules the next redelivery with exponential backoff capped at
// maxDelay.
func (t *streamRetryTracker) markFailed(id string) {
	attempt := t.attempts[id] + 1
	t.attempts[id] = attempt

	delay := t.baseDelay
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= t.maxDelay {
			delay = t.maxDelay
			break
		}
	}
	if delay > t.maxDelay {
		delay = t.maxDelay
	}
	t.notBefore[id] = time.Now().Add(delay)
}

// forget clears backoff state once an entry reaches a terminal disposition.
func (t *streamRetryTracker) forget(id string) {
	delete(t.attempts, id)
	delete(t.notBefore, id)
}

// RedisClient is an interface that represents the methods used from redis.Client
type RedisClient interface {
	Ping(ctx context.Context) *redis.StatusCmd
	Close() error
	XGroupCreateMkStream(ctx context.Context, stream, group, start string) *redis.StatusCmd
	XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd
	XAutoClaim(ctx context.Context, a *redis.XAutoClaimArgs) *redis.XAutoClaimCmd
	XAck(ctx context.Context, stream, group string, ids ...string) *redis.IntCmd
	XDel(ctx context.Context, stream string, ids ...string) *redis.IntCmd
	Do(ctx context.Context, args ...interface{}) *redis.Cmd
	Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
	Pipeline() redis.Pipeliner
}

// IngestionProcessor processes ingested data
type IngestionProcessor struct {
	Config             Config
	logger             *slog.Logger
	hostname           string
	redisClient        RedisClient
	redisStreamClient  RedisClient
	redisStreamID      string
	redisConsumerGroup string
	ops                IngestionProcessorOps
	metrics            Metrics
	stats              streamStats
	retry              *streamRetryTracker

	// Lifecycle fields are guarded by mx and set by Start. workCtx is detached
	// from the parent so an in-flight batch keeps its DB/Redis calls alive
	// across shutdown signaling; loopCtx is the graceful-shutdown signal that
	// stops new fetches. done closes when the consume loop has fully exited,
	// i.e. every fetched delivery has reached its ack/delete disposition.
	mx         sync.Mutex
	workCancel context.CancelFunc
	loopCancel context.CancelFunc
	done       chan struct{}
	stopOnce   sync.Once
	stopErr    error

	graphService *graph.Service // nil when ENABLE_GRAPH_DB is false
}

// IngestionProcessorOps represents the basic operations that the ingestion processor performs
type IngestionProcessorOps interface {
	CreateIngestionLog(ctx context.Context, ingestionLog *reconcilerpb.IngestionLog, sourceMetadata []byte) (*ops.CreateIngestionLogResult, error)
	BulkCreateIngestionLogs(ctx context.Context, ingestionLogs []*reconcilerpb.IngestionLog, sourceMetadata [][]byte, entityHashes []string) ([]*ops.CreateIngestionLogResult, error)
	BulkPlan(ctx context.Context, items []ops.QueuedIngestionLog, branchID string) []ops.BulkGenerateChangeSetResult
	BulkPlanApply(ctx context.Context, items []ops.QueuedIngestionLog, branchID string) []ops.BulkPlanApplyResult
	DefaultBranch(ctx context.Context) (*netboxdiodeplugin.Branch, error)
	RefreshDefaultBranch(ctx context.Context) (*netboxdiodeplugin.Branch, error)
	HasBranchLoaded() bool
}

// ProcessorOption is a functional option for configuring IngestionProcessor
type ProcessorOption func(*IngestionProcessor)

// WithGraphService sets the graph.Service for graph-based entity extraction.
// When set, entities are also stored in the graph database for relationship tracking.
// Pass nil to disable graph extraction.
func WithGraphService(svc *graph.Service) ProcessorOption {
	return func(p *IngestionProcessor) {
		p.graphService = svc
	}
}

// NewIngestionProcessor creates a new ingestion processor
func NewIngestionProcessor(_ context.Context, logger *slog.Logger, cfg Config, redisClient, redisStreamClient RedisClient, redisStreamID string, redisConsumerGroup string, ops IngestionProcessorOps, metrics Metrics, opts ...ProcessorOption) (*IngestionProcessor, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed to get hostname: %v", err)
	}

	component := &IngestionProcessor{
		Config:             cfg,
		logger:             logger,
		hostname:           hostname,
		redisClient:        redisClient,
		redisStreamClient:  redisStreamClient,
		redisStreamID:      redisStreamID,
		redisConsumerGroup: redisConsumerGroup,
		ops:                ops,
		metrics:            metrics,
		retry:              newStreamRetryTracker(),
	}

	// Apply functional options
	for _, opt := range opts {
		opt(component)
	}

	return component, nil
}

// Name returns the name of the component
func (p *IngestionProcessor) Name() string {
	return "reconciler-ingestion-processor"
}

// consumerName is the stable per-process consumer identity used with the
// Redis consumer group.
func (p *IngestionProcessor) consumerName() string {
	return fmt.Sprintf("%s-%s", p.redisConsumerGroup, p.hostname)
}

// StreamMessageStats returns a snapshot of the stream delivery counters.
func (p *IngestionProcessor) StreamMessageStats() StreamMessageStats {
	return p.stats.snapshot()
}

// Start starts the component. It blocks until the consume loop exits (via
// Stop or parent-ctx cancellation) and all already-fetched deliveries have
// been settled.
func (p *IngestionProcessor) Start(ctx context.Context) error {
	p.logger.Info("starting component", "name", p.Name())

	// Detach the work context from the caller's cancellation: an in-flight
	// batch must finish its persistence and ack/delete even when the shutdown
	// signal cancels the component context. Only the drain timeout force-cancels
	// workCtx.
	workCtx, workCancel := context.WithCancel(context.WithoutCancel(ctx))
	loopCtx, loopCancel := context.WithCancel(workCtx)
	done := make(chan struct{})

	p.mx.Lock()
	p.workCancel = workCancel
	p.loopCancel = loopCancel
	p.done = done
	p.mx.Unlock()

	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		p.watchParent(ctx, done)
	}()

	err := p.consumeIngestionStream(loopCtx, workCtx, p.redisStreamID, p.redisConsumerGroup, p.consumerName())

	workCancel()
	close(done)
	watchWG.Wait()
	return err
}

// Stop gracefully stops the component. It signals the consume loop to stop
// fetching new entries, waits for the already-started batch to complete its
// processing and ack/delete cleanup (up to the shared graceful-shutdown
// timeout, then force-cancels the work context), and only then closes the
// Redis clients. It is safe to call multiple times and before Start.
func (p *IngestionProcessor) Stop() error {
	return p.shutdown()
}

// shutdown is the idempotent graceful-drain path shared by explicit Stop() and
// parent-ctx cancellation (orchestrator-driven restarts).
func (p *IngestionProcessor) shutdown() error {
	p.stopOnce.Do(func() {
		p.mx.Lock()
		loopCancel := p.loopCancel
		workCancel := p.workCancel
		done := p.done
		p.mx.Unlock()

		if loopCancel != nil {
			// Signal "no new fetches" immediately. The loop finishes the
			// deliveries already in hand before observing this at its next
			// iteration boundary.
			loopCancel()

			if done != nil {
				select {
				case <-done:
					p.logger.Debug("ingestion processor consumer loop drained before shutdown timeout")
				case <-time.After(defaultProcessorGracefulShutdownTimeout):
					p.logger.Warn("ingestion processor did not drain in time, force-canceling in-flight handling",
						"name", p.Name(), "timeout", defaultProcessorGracefulShutdownTimeout)
					if workCancel != nil {
						workCancel()
					}
					<-done
				}
			}
		}

		p.stopErr = p.closeRedisClients()
	})
	return p.stopErr
}

// watchParent mirrors parent-context cancellation onto the same graceful
// drain path as Stop so a signal-driven restart is treated identically.
func (p *IngestionProcessor) watchParent(parentCtx context.Context, done <-chan struct{}) {
	select {
	case <-parentCtx.Done():
		p.shutdown()
	case <-done:
	}
}

func (p *IngestionProcessor) closeRedisClients() error {
	redisStreamErr := error(nil)
	redisClientErr := error(nil)
	if p.redisStreamClient != nil {
		redisStreamErr = p.redisStreamClient.Close()
	}
	if p.redisClient != nil {
		redisClientErr = p.redisClient.Close()
	}
	return errors.Join(redisStreamErr, redisClientErr)
}

func (p *IngestionProcessor) consumeIngestionStream(loopCtx, workCtx context.Context, redisStreamID, redisConsumerGroup, redisConsumer string) error {
	if err := p.ensureConsumerGroup(loopCtx, redisStreamID, redisConsumerGroup); err != nil {
		return err
	}

	if p.retry == nil {
		p.retry = newStreamRetryTracker()
	}
	tracker := p.retry

	p.logger.Info("ingestion stream consumer started",
		"stream", redisStreamID, "group", redisConsumerGroup, "consumer", redisConsumer)

	for {
		select {
		case <-loopCtx.Done():
			p.logger.Debug("ingestion processor exiting consumer loop on shutdown")
			return nil
		default:
		}

		// Phase 1: reclaim PEL entries that have been idle long enough to
		// belong to a dead/restarted consumer (or whose owner stalled). These
		// are re-deliveries and go through the same outcome/settlement path.
		p.reclaimOrphanedEntries(loopCtx, workCtx, redisStreamID, redisConsumerGroup, redisConsumer, tracker)

		// Phase 2: redeliver this consumer's own pending entries — the trace
		// left by recoverable failures. Entries whose backoff has not elapsed
		// are skipped without counting a new attempt.
		p.drainOwnPending(loopCtx, workCtx, redisStreamID, redisConsumerGroup, redisConsumer, tracker)

		// Phase 3: fetch brand-new entries (never delivered to the group).
		p.readNewMessages(loopCtx, workCtx, redisStreamID, redisConsumerGroup, redisConsumer, tracker)

		// The finite BLOCK in the reads above paces idle cycles; cancellation
		// of loopCtx aborts a blocked read and the top-of-loop select exits.
	}
}

// ensureConsumerGroup creates the consumer group (and the stream) at the
// beginning so entries added later are delivered. A pre-existing group is
// expected (another reconciler replica or a prior run).
func (p *IngestionProcessor) ensureConsumerGroup(ctx context.Context, streamID, group string) error {
	err := p.redisStreamClient.XGroupCreateMkStream(ctx, streamID, group, "$").Err()
	if err != nil && err.Error() != RedisConsumerGroupExistsErrMsg {
		return fmt.Errorf("create consumer group %s on stream %s: %w", group, streamID, err)
	}
	return nil
}

func isNoGroupErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "NOGROUP")
}

// maybeRecreateGroup recreates a missing consumer group after a NOGROUP read
// failure (e.g. the stream was evicted/flushed in Redis).
func (p *IngestionProcessor) maybeRecreateGroup(ctx context.Context, streamID, group string) {
	err := p.redisStreamClient.XGroupCreateMkStream(ctx, streamID, group, "$").Err()
	if err != nil && err.Error() != RedisConsumerGroupExistsErrMsg {
		p.logger.Debug("failed to recreate Redis consumer group", "error", err)
	}
}

// reclaimOrphanedEntries claims up to 100 idle PEL entries from any consumer in
// the group and processes them. It is best-effort: a failure here is logged and
// the owning-consumer pending scan still covers this processor's own entries.
func (p *IngestionProcessor) reclaimOrphanedEntries(loopCtx, workCtx context.Context, streamID, group, consumer string, tracker *streamRetryTracker) {
	cmd := p.redisStreamClient.XAutoClaim(loopCtx, &redis.XAutoClaimArgs{
		Stream:   streamID,
		Group:    group,
		Consumer: consumer,
		MinIdle:  streamOrphanReclaimMinIdle,
		Start:    "0-0",
		Count:    100,
	})
	messages, _, err := cmd.Result()
	if err != nil {
		if loopCtx.Err() != nil {
			return
		}
		if isNoGroupErr(err) {
			p.maybeRecreateGroup(loopCtx, streamID, group)
			return
		}
		// redis.Nil / empty is not an error from XAUTOCLAIM in practice;
		// anything else is a transient Redis issue worth a debug line.
		if !errors.Is(err, redis.Nil) {
			p.logger.Warn("failed to auto-claim stale stream entries", "error", err, "stream", streamID, "group", group)
		}
		return
	}

	for i := range messages {
		p.deliver(workCtx, messages[i], true, tracker)
	}
}

// drainOwnPending reads entries already delivered to this consumer that were
// not acknowledged (recoverable failures retained their PEL trace).
func (p *IngestionProcessor) drainOwnPending(loopCtx, workCtx context.Context, streamID, group, consumer string, tracker *streamRetryTracker) {
	streams, err := p.redisStreamClient.XReadGroup(loopCtx, &redis.XReadGroupArgs{
		Group:    group,
		Consumer: consumer,
		Streams:  []string{streamID, "0"},
		Count:    100,
		Block:    streamReadBlock,
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) || loopCtx.Err() != nil {
			return
		}
		if isNoGroupErr(err) {
			p.maybeRecreateGroup(loopCtx, streamID, group)
			return
		}
		p.logger.Warn("failed to read pending stream entries", "error", err, "stream", streamID, "group", group)
		return
	}
	if len(streams) == 0 || len(streams[0].Messages) == 0 {
		return
	}

	for _, msg := range streams[0].Messages {
		if !tracker.due(msg.ID) {
			continue
		}
		p.deliver(workCtx, msg, true, tracker)
	}
}

// readNewMessages reads entries never before delivered to the group.
func (p *IngestionProcessor) readNewMessages(loopCtx, workCtx context.Context, streamID, group, consumer string, tracker *streamRetryTracker) {
	streams, err := p.redisStreamClient.XReadGroup(loopCtx, &redis.XReadGroupArgs{
		Group:    group,
		Consumer: consumer,
		Streams:  []string{streamID, ">"},
		Count:    100,
		Block:    streamReadBlock,
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) || loopCtx.Err() != nil {
			return
		}
		if isNoGroupErr(err) {
			p.maybeRecreateGroup(loopCtx, streamID, group)
			return
		}
		p.logger.Warn("failed to read new stream entries", "error", err, "stream", streamID, "group", group)
		return
	}
	if len(streams) == 0 || len(streams[0].Messages) == 0 {
		return
	}

	for _, msg := range streams[0].Messages {
		p.deliver(workCtx, msg, false, tracker)
	}
}

// deliver runs one delivery attempt and updates the retry tracker according to
// the resulting disposition.
func (p *IngestionProcessor) deliver(ctx context.Context, msg redis.XMessage, redelivered bool, tracker *streamRetryTracker) {
	disp, _ := p.handleStreamMessage(ctx, msg, redelivered)
	if tracker == nil {
		return
	}
	if disp == dispositionRetryable {
		tracker.markFailed(msg.ID)
	} else {
		tracker.forget(msg.ID)
	}
}

// handleStreamMessage processes one stream entry and settles its Redis
// acknowledgment/delete exactly once per attempt, with the outcome mapping:
//
//   - terminal success/partial/poison -> XACK then XDEL;
//   - recoverable failure             -> no XACK/XDEL; the entry stays in the
//     PEL and is redelivered by the pending/claim phases.
//
// It returns the disposition so the loop can drive backoff. Classified
// outcomes are logged/metric'd here and never abort the consume loop.
func (p *IngestionProcessor) handleStreamMessage(ctx context.Context, msg redis.XMessage, redelivered bool) (disp messageDisposition, cause error) {
	ctx, span := telemetry.StartSpan(ctx, telemetry.SpanIngestionHandleStreamMessage,
		attribute.String(telemetry.AttributeHostname, p.hostname),
	)
	defer func() { telemetry.End(span, cause) }()

	attrs := []attribute.KeyValue{
		attribute.String(telemetry.AttributeHostname, p.hostname),
	}
	ctx = telemetry.ContextWithMetricAttributes(ctx, attrs...)

	p.stats.deliveryAttempts.Add(1)
	if redelivered {
		p.stats.redeliveries.Add(1)
	}

	contextMap := map[string]any{
		"redis_stream_msg_id": msg.ID,
		"consumer":            p.consumerName(),
		"hostname":            p.hostname,
	}

	// --- Envelope decoding: any failure here is non-recoverable for this
	// exact payload (same bytes would fail again), so classify as permanent
	// and let the terminal path ack+remove the poison entry. ---
	rawRequest, ok := msg.Values["request"].(string)
	if !ok {
		cause = fmt.Errorf("stream entry %s is missing the string \"request\" field", msg.ID)
		return p.classifyPermanent(ctx, msg, streamReasonMissingRequest, cause, contextMap)
	}
	reqBytes := []byte(rawRequest)
	if enc, _ := msg.Values["encoding"].(string); enc == "br" {
		decompressed, err := decompressBrotli(reqBytes)
		if err != nil {
			cause = fmt.Errorf("decompressing request: %w", err)
			return p.classifyPermanent(ctx, msg, streamReasonDecompress, cause, contextMap)
		}
		reqBytes = decompressed
	}

	ingestReq := &diodepb.IngestRequest{}
	if err := proto.Unmarshal(reqBytes, ingestReq); err != nil {
		cause = fmt.Errorf("unmarshaling ingest request: %w", err)
		return p.classifyPermanent(ctx, msg, streamReasonUnmarshal, cause, contextMap)
	}

	attrs = append(attrs,
		attribute.String(telemetry.AttributeSDKName, ingestReq.SdkName),
		attribute.String(telemetry.AttributeSDKVersion, ingestReq.SdkVersion),
		attribute.String(telemetry.AttributeProducerAppName, ingestReq.ProducerAppName),
		attribute.String(telemetry.AttributeProducerAppVersion, ingestReq.ProducerAppVersion),
	)
	ctx = telemetry.ContextWithMetricAttributes(ctx, attrs...)

	ingestionTs := parseIngestionTimestamp(p.logger, msg)
	if ingestionTs > 0 {
		streamLag := int64(time.Since(time.Unix(0, int64(ingestionTs))).Seconds())
		span.SetAttributes(attribute.Int64(telemetry.AttributeStreamLag, streamLag))
	}

	span.SetAttributes(
		attribute.String(telemetry.AttributeRequestID, ingestReq.GetId()),
		attribute.Int(telemetry.AttributeEntityCount, len(ingestReq.GetEntities())),
	)

	p.logger.Debug("handling ingest request", "request", ingestReq, "redis_stream_msg_id", msg.ID, "redelivered", redelivered)

	outcome := p.createIngestionLogsOutcome(ctx, ingestReq, ingestionTs)

	// --- Recoverable failure: the batch write (and its dedup transaction) did
	// not commit. Retain the entry as the redelivery trace; do NOT ack/del.
	if outcome.hardErr != nil {
		cause = outcome.hardErr
		p.stats.retryableFailures.Add(1)
		p.metrics.RecordHandleMessage(ctx, false)
		p.recordOutcome(ctx, streamOutcomeRetryable, streamReasonBulkCreate)
		p.logger.Error("recoverable ingestion failure; stream entry retained for redelivery",
			"error", outcome.hardErr,
			"redis_stream_msg_id", msg.ID,
			"request_id", ingestReq.GetId(),
			"redelivered", redelivered,
		)
		sentry.CaptureError(fmt.Errorf("failed to handle ingest request (retryable): %v", outcome.hardErr), nil, "Ingestion request", contextMap)
		return dispositionRetryable, cause
	}

	// --- Terminal path: persistence committed (or every entity was invalid). ---
	entityErrCount := len(outcome.entityErrs)
	if entityErrCount > 0 {
		p.stats.entityValidationErrors.Add(int64(entityErrCount))
		for _, entityErr := range outcome.entityErrs {
			p.logger.Warn("entity rejected while creating ingestion logs",
				"error", entityErr,
				"redis_stream_msg_id", msg.ID,
				"request_id", ingestReq.GetId(),
			)
		}
		sentry.CaptureError(fmt.Errorf("failed to handle ingest request: %v", outcome.entityErrs), nil, "Ingestion request", contextMap)
	}

	switch {
	case outcome.validCount == 0:
		// The request decoded but contained no persistable entity: identical
		// redelivery can never succeed. Count as permanent and remove.
		p.stats.permanentFailures.Add(1)
		p.metrics.RecordHandleMessage(ctx, false)
		p.recordOutcome(ctx, streamOutcomePermanent, streamReasonNoValidEntities)
		p.logger.Error("non-recoverable ingest request: no valid entities; acknowledging and removing entry",
			"redis_stream_msg_id", msg.ID, "request_id", ingestReq.GetId(),
			"entity_errors", entityErrCount,
		)
	case entityErrCount > 0:
		// Valid siblings were persisted; the invalid ones are content errors
		// that redelivery would reproduce. The message as a whole is settled.
		p.stats.partial.Add(1)
		p.metrics.RecordHandleMessage(ctx, false)
		p.recordOutcome(ctx, streamOutcomePartial, streamReasonEntityValidation)
		p.logger.Warn("ingest request settled with per-entity validation errors",
			"redis_stream_msg_id", msg.ID, "request_id", ingestReq.GetId(), "entity_errors", entityErrCount)
	default:
		p.stats.processed.Add(1)
		p.metrics.RecordHandleMessage(ctx, true)
		p.recordOutcome(ctx, streamOutcomeProcessed, "")
	}

	// Explicit result -> ACK/DELETE correspondence for a terminal outcome.
	p.settleTerminal(ctx, msg)
	return dispositionTerminal, nil
}

// classifyPermanent records a non-recoverable envelope failure and settles the
// entry (ack+delete) so a poison payload cannot block or loop forever.
func (p *IngestionProcessor) classifyPermanent(ctx context.Context, msg redis.XMessage, reason string, cause error, contextMap map[string]any) (messageDisposition, error) {
	p.stats.permanentFailures.Add(1)
	p.metrics.RecordHandleMessage(ctx, false)
	p.recordOutcome(ctx, streamOutcomePermanent, reason)
	p.logger.Error("non-recoverable stream message; acknowledging and removing entry",
		"error", cause, "reason", reason, "redis_stream_msg_id", msg.ID, "consumer", p.consumerName(),
	)
	sentry.CaptureError(fmt.Errorf("failed to handle stream message (%s): %v", reason, cause), nil, "Ingestion stream", contextMap)
	p.settleTerminal(ctx, msg)
	return dispositionTerminal, cause
}

// settleTerminal applies the terminal ACK/DELETE correspondence. ACK happens
// first: only an acknowledged entry is removed from the group PEL. If ACK
// fails the entry stays pending (and is redelivered idempotently via dedup);
// we must not XDEL an entry we could not acknowledge. If ACK succeeds but
// XDEL fails, the entry is no longer pending but still counts toward XLEN;
// bounded retries below handle transient Redis failures, and the failure is
// counted/logged rather than swallowed.
func (p *IngestionProcessor) settleTerminal(ctx context.Context, msg redis.XMessage) {
	if err := p.retryRedisHousekeeping(ctx, "XAck", func() error {
		return p.redisStreamClient.XAck(ctx, p.redisStreamID, p.redisConsumerGroup, msg.ID).Err()
	}); err != nil {
		p.stats.ackFailures.Add(1)
		p.recordOutcome(ctx, streamOutcomeCleanup, streamReasonAck)
		p.logger.Error("failed to ack stream entry after terminal processing; entry remains pending for redelivery",
			"error", err, "redis_stream_msg_id", msg.ID, "stream", p.redisStreamID, "group", p.redisConsumerGroup,
		)
		return
	}

	if err := p.retryRedisHousekeeping(ctx, "XDel", func() error {
		return p.redisStreamClient.XDel(ctx, p.redisStreamID, msg.ID).Err()
	}); err != nil {
		p.stats.deleteFailures.Add(1)
		p.recordOutcome(ctx, streamOutcomeCleanup, streamReasonDelete)
		p.logger.Error("failed to delete acknowledged stream entry; it stays counted toward the backpressure threshold",
			"error", err, "redis_stream_msg_id", msg.ID, "stream", p.redisStreamID,
		)
	}
}

// retryRedisHousekeeping runs fn with bounded exponential backoff, honoring ctx
// cancellation (during shutdown the work context stays alive until the drain
// timeout, so cleanup of an in-flight batch is not cut short).
func (p *IngestionProcessor) retryRedisHousekeeping(ctx context.Context, op string, fn func() error) error {
	var lastErr error
	for attempt := 1; attempt <= streamCleanupAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if attempt == streamCleanupAttempts {
			break
		}
		delay := streamCleanupRetryDelay * time.Duration(1<<(attempt-1))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return fmt.Errorf("%s failed after %d attempts: %w", op, streamCleanupAttempts, lastErr)
}

// recordOutcome emits the classified outcome counter when the configured
// metrics sink supports it (the production MetricRecorder does).
func (p *IngestionProcessor) recordOutcome(ctx context.Context, outcome, reason string) {
	if recorder, ok := p.metrics.(streamOutcomeRecorder); ok && p.metrics != nil {
		recorder.RecordStreamMessageOutcome(ctx, outcome, reason)
	}
}

// parseIngestionTimestamp extracts the ingestion timestamp from the message
// values. The ingester writes Unix nanoseconds; test fixtures historically
// use second-like values. Parse failures are non-fatal metadata issues.
func parseIngestionTimestamp(logger *slog.Logger, msg redis.XMessage) int {
	raw, ok := msg.Values["ingestion_ts"].(string)
	if !ok {
		return 0
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		if logger != nil {
			logger.Warn("failed to convert ingestion timestamp", "value", raw, "error", err, "redis_stream_msg_id", msg.ID)
		}
		return 0
	}
	return int(ts)
}

// ingestionLogsOutcome separates per-entity content errors from the single
// hard batch-write failure that makes the whole message retryable.
type ingestionLogsOutcome struct {
	entityErrs []error
	hardErr    error
	// validCount is the number of entities that passed validation and were
	// handed to the bulk create (and, on hardErr == nil, persisted).
	validCount int
	created    int
	duplicates int
	requeued   int
}

// CreateIngestionLogs creates ingestion logs for an ingest request using bulk operations.
// It is retained as the exported compatibility wrapper around the structured
// outcome used by the stream handler.
func (p *IngestionProcessor) CreateIngestionLogs(ctx context.Context, ingestReq *diodepb.IngestRequest, ingestionTs int) (errs []error) {
	outcome := p.createIngestionLogsOutcome(ctx, ingestReq, ingestionTs)
	errs = make([]error, 0, len(outcome.entityErrs)+1)
	errs = append(errs, outcome.entityErrs...)
	if outcome.hardErr != nil {
		errs = append(errs, outcome.hardErr)
	}
	return errs
}

// createIngestionLogsOutcome validates entities, bulk-persists the valid ones
// with dedup, and performs per-result post-processing (metrics, graph upsert).
// Per-entity validation failures are isolated: one bad entity never prevents
// its siblings from being persisted and never mutates another entity's
// result. The bulk write is one dedup transaction, so a hard failure rolls
// back the entire batch and the message is safely redelivered.
func (p *IngestionProcessor) createIngestionLogsOutcome(ctx context.Context, ingestReq *diodepb.IngestRequest, ingestionTs int) *ingestionLogsOutcome {
	ctx, span := telemetry.StartSpan(ctx, telemetry.SpanIngestionCreateIngestionLogs,
		attribute.String(telemetry.AttributeRequestID, ingestReq.GetId()),
		attribute.Int(telemetry.AttributeEntityCount, len(ingestReq.GetEntities())),
	)
	outcome := &ingestionLogsOutcome{entityErrs: make([]error, 0)}
	defer func() {
		if outcome.hardErr != nil {
			telemetry.End(span, outcome.hardErr)
		} else if len(outcome.entityErrs) > 0 {
			telemetry.End(span, errors.Join(outcome.entityErrs...))
		} else {
			telemetry.End(span, nil)
		}
	}()

	// Resolve the default branch via the 60s LRU cache. A short staleness
	// window on a value that changes rarely is acceptable, and avoids a
	// per-batch NetBox hit that thrashes plugin workers under burst ingest.
	_, _ = p.ops.DefaultBranch(ctx)

	// Phase 1: Pre-validate entities, build ingestion log protos, and generate entity hashes
	fingerprinter := entityhash.NewEntityFingerprinter()

	type validEntity struct {
		index        int
		ingestionLog *reconcilerpb.IngestionLog
		entityHash   string
		entity       *diodepb.Entity
		objectType   string
	}

	valid := make([]validEntity, 0, len(ingestReq.GetEntities()))

	for i, v := range ingestReq.GetEntities() {
		if v.GetEntity() == nil {
			outcome.entityErrs = append(outcome.entityErrs, fmt.Errorf("entity at index %d is nil", i))
			continue
		}

		objectType, err := netbox.GetObjectType(v)
		if err != nil {
			outcome.entityErrs = append(outcome.entityErrs, fmt.Errorf("failed to extract object type for index %d: %v", i, err))
			continue
		}

		hash, err := fingerprinter.GenerateEntityHash(v)
		if err != nil {
			outcome.entityErrs = append(outcome.entityErrs, fmt.Errorf("failed to generate entity hash for index %d: %v", i, err))
			continue
		}

		ingestionLog := &reconcilerpb.IngestionLog{
			Id:                 uuid.NewString(),
			RequestId:          ingestReq.GetId(),
			ProducerAppName:    ingestReq.GetProducerAppName(),
			ProducerAppVersion: ingestReq.GetProducerAppVersion(),
			SdkName:            ingestReq.GetSdkName(),
			SdkVersion:         ingestReq.GetSdkVersion(),
			DataType:           objectType, // backwards compatibility
			ObjectType:         objectType,
			Entity:             v,
			IngestionTs:        int64(ingestionTs),
			State:              reconcilerpb.State_QUEUED,
			SourceTs:           v.GetTimestamp().AsTime().UnixNano(),
		}

		valid = append(valid, validEntity{
			index:        i,
			ingestionLog: ingestionLog,
			entityHash:   hash,
			entity:       v,
			objectType:   objectType,
		})
	}

	outcome.validCount = len(valid)
	if len(valid) == 0 {
		return outcome
	}

	// Phase 2-4: Bulk create via Ops
	logs := make([]*reconcilerpb.IngestionLog, len(valid))
	sourceMetadata := make([][]byte, len(valid))
	entityHashes := make([]string, len(valid))
	for i, v := range valid {
		logs[i] = v.ingestionLog
		sourceMetadata[i] = nil
		entityHashes[i] = v.entityHash
	}

	results, err := p.ops.BulkCreateIngestionLogs(ctx, logs, sourceMetadata, entityHashes)
	if err != nil {
		outcome.hardErr = fmt.Errorf("failed to bulk create ingestion logs: %w", err)
		p.metrics.RecordIngestionLogCreate(ctx, false)
		return outcome
	}

	// Phase 5: Post-processing — metrics, graph upserts, per-result bookkeeping.
	// results[i] correlates with valid[i] by construction in Ops; guard the
	// length so a misbehaving implementation cannot cross-wire entities.
	for i, result := range results {
		if result == nil || i >= len(valid) {
			continue
		}

		v := valid[i]
		ingestionLog := result.IngestionLog
		id := result.ID

		switch {
		case result.WasDuplicate:
			outcome.duplicates++
			p.logger.Debug("ingested duplicate ingestion log", "id", id, "externalID", ingestionLog.GetId())
		default:
			outcome.created++
			p.logger.Debug("created new ingestion log", "id", id, "externalID", ingestionLog.GetId())
		}

		if result.Requeued {
			outcome.requeued++
			p.logger.Debug("requeued duplicate ingestion log for re-plan", "id", id, "externalID", ingestionLog.GetId())
			p.metrics.RecordIngestionLogRequeue(ctx)
		}

		attrs := []attribute.KeyValue{
			attribute.Bool(telemetry.AttributeDuplicate, result.WasDuplicate),
		}
		metricsCtx := telemetry.ContextWithMetricAttributes(ctx, attrs...)
		p.metrics.RecordIngestionLogCreate(metricsCtx, true)

		// Upsert entity into graph if graph DB is enabled (non-blocking, errors logged but not fatal)
		if p.graphService != nil {
			start := time.Now()
			// Pass request-level metadata (e.g. run_id) for graph storage
			var reqMeta map[string]any
			if md := ingestReq.GetMetadata(); md != nil {
				reqMeta = md.AsMap()
			}
			_, graphErr := p.graphService.UpsertEntity(ctx, v.entity, reqMeta)
			duration := time.Since(start).Seconds()
			if graphErr != nil {
				p.logger.Warn("graph upsert entity failed",
					"error", graphErr,
					"ingestion_log_id", id,
					"entity_type", v.objectType)
				p.metrics.RecordGraphUpsert(ctx, false, v.objectType, duration)
			} else {
				p.metrics.RecordGraphUpsert(ctx, true, v.objectType, duration)
			}
		}

		if result.WasDuplicate && result.IngestionLog.State == reconcilerpb.State_IGNORED {
			p.logger.Debug("skipping ingestion log because it is a duplicate of an ignored ingestion log", "id", id, "externalID", ingestionLog.GetId())
		}
	}

	return outcome
}

func decompressBrotli(data []byte) ([]byte, error) {
	r := brotli.NewReader(bytes.NewReader(data))
	out, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("brotli decompress: %w", err)
	}
	return out, nil
}
