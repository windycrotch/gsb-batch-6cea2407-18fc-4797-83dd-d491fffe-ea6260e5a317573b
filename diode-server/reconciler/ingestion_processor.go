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
	"time"

	"github.com/andybalholm/brotli"
	"github.com/cloudflare/backoff"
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

// RedisClient is an interface that represents the methods used from redis.Client
type RedisClient interface {
	Ping(ctx context.Context) *redis.StatusCmd
	Close() error
	XGroupCreateMkStream(ctx context.Context, stream, group, start string) *redis.StatusCmd
	XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd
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
	cancel             context.CancelFunc
	mx                 sync.Mutex
	// handleWG tracks in-flight handleStreamMessage calls (including PEL
	// recovery batches) so Stop can wait for the ack/retain decision before
	// closing the Redis clients.
	handleWG     sync.WaitGroup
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

// Start starts the component
func (p *IngestionProcessor) Start(ctx context.Context) error {
	p.logger.Info("starting component", "name", p.Name())
	p.mx.Lock()
	ctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	p.mx.Unlock()
	return p.consumeIngestionStream(ctx, p.redisStreamID, p.redisConsumerGroup, fmt.Sprintf("%s-%s", p.redisConsumerGroup, p.hostname))
}

// stopDrainTimeout bounds how long Stop waits for an in-flight message to
// reach its ack/retain decision before closing the Redis clients. The handler
// context is derived from the Start context that Stop cancels, so a blocked
// database call is canceled and the message stays unacknowledged for PEL
// recovery instead of being acknowledged against a closed connection.
// Var (not const) so package-internal tests can shrink it.
var stopDrainTimeout = 15 * time.Second

// Stop stops the component.
func (p *IngestionProcessor) Stop() error {
	p.logger.Info("stopping component", "name", p.Name())
	p.mx.Lock()
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	p.mx.Unlock()

	// Wait for in-flight handling to finish its durable write and its
	// ack/retain decision. This is the core of stop/restart safety: a
	// completed write is acknowledged+deleted; an interrupted or failed
	// one remains in the consumer PEL and is reprocessed after restart.
	drained := make(chan struct{})
	go func() {
		p.handleWG.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(stopDrainTimeout):
		p.logger.Warn("timed out waiting for in-flight stream messages to drain; closing Redis clients",
			"timeout", stopDrainTimeout)
	}

	redisClientErr := p.redisClient.Close()
	redisStreamErr := p.redisStreamClient.Close()

	return errors.Join(redisStreamErr, redisClientErr)
}

const (
	// pendingRecoveryBatchSize bounds each PEL recovery read/claim batch.
	pendingRecoveryBatchSize = 100
	// pendingRecoveryInterval is how often a running consumer rescans its
	// group's pending entries for messages that failed processing and were
	// left unacknowledged.
	pendingRecoveryInterval = 2 * time.Second
	// pendingClaimMinIdle guards XAutoClaim against stealing an entry that a
	// live consumer is actively processing.
	pendingClaimMinIdle = time.Second
)

// streamAutoClaimer is the subset of *redis.Client used to reclaim pending
// entries owned by stopped/dead consumers. The RedisClient interface used by
// the processor stays unchanged; the concrete go-redis client implements it.
type streamAutoClaimer interface {
	XAutoClaim(ctx context.Context, a *redis.XAutoClaimArgs) *redis.XAutoClaimCmd
}

// createConsumerGroup creates the consumer group at the stream tip ("$") so a
// fresh group only delivers entries added after startup. An existing group
// (BUSYGROUP) keeps its persisted delivery offset and PEL.
func (p *IngestionProcessor) createConsumerGroup(ctx context.Context, redisStreamID, redisConsumerGroup string) error {
	err := p.redisStreamClient.XGroupCreateMkStream(ctx, redisStreamID, redisConsumerGroup, "$").Err()
	if err != nil && err.Error() != RedisConsumerGroupExistsErrMsg {
		return err
	}
	return nil
}

func (p *IngestionProcessor) consumeIngestionStream(ctx context.Context, redisStreamID string, redisConsumerGroup, redisConsumer string) error {
	if err := p.createConsumerGroup(ctx, redisStreamID, redisConsumerGroup); err != nil {
		return err
	}

	// Recover entries left unacknowledged by a previous process/consumer
	// before reading new entries. This is the stop/restart durability path:
	// a message whose handler was interrupted (or whose persistence failed)
	// stays in the group PEL and is reprocessed here. Reprocessing is safe
	// because ingestion logs dedup on the entity fingerprint inside one
	// transaction with advisory locks.
	p.recoverPendingMessages(ctx, redisStreamID, redisConsumerGroup, redisConsumer)

	recoveryTicker := time.NewTicker(pendingRecoveryInterval)
	defer recoveryTicker.Stop()

	b := backoff.New(10*time.Second, time.Second)
	for {
		select {
		case <-ctx.Done():
			p.logger.Debug("ingestion processor exiting consumer loop on request")
			return nil
		default:
		}

		streams, err := p.redisStreamClient.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    redisConsumerGroup,
			Consumer: redisConsumer,
			Streams:  []string{redisStreamID, ">"},
			Count:    100,
		}).Result()
		if err != nil || len(streams) == 0 {
			if err != nil && strings.Contains(err.Error(), "NOGROUP") {
				if gErr := p.createConsumerGroup(ctx, redisStreamID, redisConsumerGroup); gErr != nil {
					p.logger.Debug("Failed to recreate Redis consumer group.", "error", gErr)
				}
			}
			// Back off on empty/error reads while still servicing shutdown and
			// periodic PEL recovery.
			waitTimer := time.NewTimer(b.Duration())
			select {
			case <-ctx.Done():
				waitTimer.Stop()
				p.logger.Debug("ingestion processor exiting consumer loop on request")
				return nil
			case <-recoveryTicker.C:
				waitTimer.Stop()
				p.recoverPendingMessages(ctx, redisStreamID, redisConsumerGroup, redisConsumer)
			case <-waitTimer.C:
			}
			continue
		}
		b.Reset()

		for _, msg := range streams[0].Messages {
			p.processStreamMessage(ctx, msg, redisStreamID, redisConsumerGroup)
		}

		// Service a recovery tick that elapsed while the batch was handled.
		select {
		case <-recoveryTicker.C:
			p.recoverPendingMessages(ctx, redisStreamID, redisConsumerGroup, redisConsumer)
		default:
		}
	}
}

// processStreamMessage runs one message through the handler with in-flight
// tracking so Stop can wait for the ack/retain decision. Handler errors are
// logged here; the handler records metrics/Sentry and decides whether the
// entry is acknowledged (durably processed) or retained in the PEL
// (retryable failure). The consume loop never dies on a single message.
func (p *IngestionProcessor) processStreamMessage(ctx context.Context, msg redis.XMessage, streamID, group string) {
	p.handleWG.Add(1)
	defer p.handleWG.Done()

	if err := p.handleStreamMessage(ctx, msg); err != nil {
		p.logger.Error("failed to handle stream message; left unacknowledged for pending recovery",
			"error", err, "redis_stream_msg_id", msg.ID, "stream", streamID, "consumer_group", group)
	}
}

// recoverPendingMessages reprocesses the consumer group's pending entries:
// first the entries owned by this consumer (the common restart case with the
// stable hostname-derived consumer name), then stale entries claimable from
// other/dead consumers (replica failover).
func (p *IngestionProcessor) recoverPendingMessages(ctx context.Context, streamID, group, consumer string) {
	// XReadGroup with the special ID "0" returns the PEL entries already
	// delivered to (and still unacknowledged by) this consumer.
	for {
		if ctx.Err() != nil {
			return
		}
		streams, err := p.redisStreamClient.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    group,
			Consumer: consumer,
			Streams:  []string{streamID, "0"},
			Count:    pendingRecoveryBatchSize,
		}).Result()
		if err != nil {
			switch {
			case errors.Is(err, redis.Nil):
				// No entries pending for this consumer; fall through to the
				// XAutoClaim scan for entries owned by other consumers.
				goto claimOrphans
			case strings.Contains(err.Error(), "NOGROUP"):
				if gErr := p.createConsumerGroup(ctx, streamID, group); gErr != nil && gErr.Error() != RedisConsumerGroupExistsErrMsg {
					p.logger.Warn("failed to recreate consumer group during pending recovery", "error", gErr)
				}
				return
			case errors.Is(err, context.Canceled):
				return
			default:
				p.logger.Warn("failed to read pending stream entries for recovery",
					"error", err, "stream", streamID, "consumer", consumer)
				return
			}
		}
		if len(streams) == 0 || len(streams[0].Messages) == 0 {
			break
		}
		p.processPendingMessages(ctx, streams[0].Messages, streamID, group)
		if len(streams[0].Messages) < pendingRecoveryBatchSize {
			break
		}
	}

claimOrphans:
	// XAutoClaim transfers stale PEL entries from other (e.g. killed)
	// consumers to this one. MinIdle avoids stealing an entry a live consumer
	// is actively processing.
	claimer, ok := p.redisStreamClient.(streamAutoClaimer)
	if !ok {
		return
	}
	start := "0"
	for {
		if ctx.Err() != nil {
			return
		}
		messages, nextStart, err := claimer.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream:   streamID,
			Group:    group,
			Consumer: consumer,
			MinIdle:  pendingClaimMinIdle,
			Start:    start,
			Count:    pendingRecoveryBatchSize,
		}).Result()
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				p.logger.Warn("failed to auto-claim pending stream entries",
					"error", err, "stream", streamID, "group", group)
			}
			return
		}
		if len(messages) == 0 {
			break
		}
		p.processPendingMessages(ctx, messages, streamID, group)
		if nextStart == "" || nextStart == start {
			break
		}
		start = nextStart
	}
}

func (p *IngestionProcessor) processPendingMessages(ctx context.Context, msgs []redis.XMessage, streamID, group string) {
	for _, msg := range msgs {
		p.processStreamMessage(ctx, msg, streamID, group)
	}
}

func (p *IngestionProcessor) handleStreamMessage(ctx context.Context, msg redis.XMessage) (err error) {
	ctx, span := telemetry.StartSpan(ctx, telemetry.SpanIngestionHandleStreamMessage,
		attribute.String(telemetry.AttributeHostname, p.hostname),
	)
	defer func() { telemetry.End(span, err) }()

	attrs := []attribute.KeyValue{
		attribute.String(telemetry.AttributeHostname, p.hostname),
	}
	ctx = telemetry.ContextWithMetricAttributes(ctx, attrs...)

	reqBytes := []byte(msg.Values["request"].(string))
	if enc, ok := msg.Values["encoding"].(string); ok && enc == "br" {
		var err error
		reqBytes, err = decompressBrotli(reqBytes)
		if err != nil {
			p.metrics.RecordHandleMessage(ctx, false)
			return fmt.Errorf("decompressing request: %w", err)
		}
	}

	ingestReq := &diodepb.IngestRequest{}
	if err := proto.Unmarshal(reqBytes, ingestReq); err != nil {
		p.metrics.RecordHandleMessage(ctx, false)
		return err
	}

	attrs = append(attrs,
		attribute.String(telemetry.AttributeSDKName, ingestReq.SdkName),
		attribute.String(telemetry.AttributeSDKVersion, ingestReq.SdkVersion),
		attribute.String(telemetry.AttributeProducerAppName, ingestReq.ProducerAppName),
		attribute.String(telemetry.AttributeProducerAppVersion, ingestReq.ProducerAppVersion),
	)
	ctx = telemetry.ContextWithMetricAttributes(ctx, attrs...)

	// messageErrs holds non-persistence problems (bad timestamp, per-entity
	// validation). They are data-level and cannot be fixed by redelivery;
	// the entry is still acknowledged once the valid entities are durable.
	messageErrs := make([]error, 0)

	ingestionTs, tsErr := strconv.Atoi(msg.Values["ingestion_ts"].(string))
	if tsErr != nil {
		messageErrs = append(messageErrs, fmt.Errorf("failed to convert ingestion timestamp: %v", tsErr))
	} else {
		streamLag := int64(time.Since(time.Unix(0, int64(ingestionTs))).Seconds())
		span.SetAttributes(attribute.Int64(telemetry.AttributeStreamLag, streamLag))
	}

	span.SetAttributes(
		attribute.String(telemetry.AttributeRequestID, ingestReq.GetId()),
		attribute.Int(telemetry.AttributeEntityCount, len(ingestReq.GetEntities())),
	)

	p.logger.Debug("handling ingest request", "request", ingestReq)

	persistErr, entityErrs := p.CreateIngestionLogs(ctx, ingestReq, ingestionTs)
	messageErrs = append(messageErrs, entityErrs...)

	// A persistence/transaction failure means nothing from this request is
	// guaranteed committed (the dedup batch is one transaction that rolls back
	// on error). Do NOT ack or delete the entry: it stays in the consumer
	// PEL and startup/periodic PEL recovery reprocesses it after the fault
	// clears or the processor restarts. Fingerprint dedup makes redelivery
	// idempotent. Returning the error keeps the outcome visible to the loop
	// and tests; the loop itself stays alive.
	if persistErr != nil {
		p.logger.Error("failed to persist ingestion logs; stream entry left unacknowledged for PEL recovery",
			"error", persistErr, "request_id", ingestReq.Id, "redis_stream_msg_id", msg.ID)

		contextMap := map[string]any{
			"redis_stream_msg_id": msg.ID,
			"consumer":            fmt.Sprintf("%s-%s", p.redisConsumerGroup, p.hostname),
			"hostname":            p.hostname,
		}
		sentry.CaptureError(fmt.Errorf("failed to persist ingestion request: %v", persistErr), nil, "Ingestion stream", contextMap)
		p.metrics.RecordHandleMessage(ctx, false)
		return fmt.Errorf("persist ingestion logs for request %s: %w", ingestReq.GetId(), persistErr)
	}

	// Durable processing succeeded. Ack and delete the entry. Acknowledged
	// entries are never re-read by the ">" poll; XDel keeps XLEN (and the
	// stream-length backpressure gate) aligned with the unprocessed backlog.
	// A failed ack/delete is logged: the entry then remains in the PEL/stream
	// and recovery redelivers it safely via dedup.
	if ackErr := p.redisStreamClient.XAck(ctx, p.redisStreamID, p.redisConsumerGroup, msg.ID).Err(); ackErr != nil {
		p.logger.Warn("failed to ack stream entry", "error", ackErr, "redis_stream_msg_id", msg.ID)
	}
	if delErr := p.redisStreamClient.XDel(ctx, p.redisStreamID, msg.ID).Err(); delErr != nil {
		p.logger.Warn("failed to delete stream entry, it stays counted toward the backpressure threshold",
			"error", delErr, "redis_stream_msg_id", msg.ID)
	}

	if len(messageErrs) > 0 {
		errsStr := make([]string, 0, len(messageErrs))
		for _, e := range messageErrs {
			errsStr = append(errsStr, e.Error())
		}
		p.logger.Warn("handled ingest request with per-entity errors", slog.String("request_id", ingestReq.Id), slog.Any("errors", errsStr))

		contextMap := map[string]any{
			"redis_stream_msg_id": msg.ID,
			"consumer":            fmt.Sprintf("%s-%s", p.redisConsumerGroup, p.hostname),
			"hostname":            p.hostname,
		}
		sentry.CaptureError(fmt.Errorf("failed to handle ingest request: %v", messageErrs), nil, "Ingestion request", contextMap)
		p.metrics.RecordHandleMessage(ctx, false)
	} else {
		p.metrics.RecordHandleMessage(ctx, true)
	}

	return nil
}

// CreateIngestionLogs creates ingestion logs for an ingest request using bulk
// operations. It returns the persistence error (if the atomic bulk dedup
// transaction failed, in which case nothing is committed and the stream
// message must stay unacknowledged) plus per-entity validation errors for
// entities that were skipped before the bulk write.
func (p *IngestionProcessor) CreateIngestionLogs(ctx context.Context, ingestReq *diodepb.IngestRequest, ingestionTs int) (persistErr error, errs []error) {
	ctx, span := telemetry.StartSpan(ctx, telemetry.SpanIngestionCreateIngestionLogs,
		attribute.String(telemetry.AttributeRequestID, ingestReq.GetId()),
		attribute.Int(telemetry.AttributeEntityCount, len(ingestReq.GetEntities())),
	)
	defer func() {
		switch {
		case persistErr != nil:
			telemetry.End(span, persistErr)
		case len(errs) > 0:
			telemetry.End(span, errors.Join(errs...))
		default:
			telemetry.End(span, nil)
		}
	}()

	errs = make([]error, 0)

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

	var valid []validEntity

	for i, v := range ingestReq.GetEntities() {
		if v.GetEntity() == nil {
			errs = append(errs, fmt.Errorf("entity at index %d is nil", i))
			continue
		}

		objectType, err := netbox.GetObjectType(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to extract object type for index %d: %v", i, err))
			continue
		}

		hash, err := fingerprinter.GenerateEntityHash(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to generate entity hash for index %d: %v", i, err))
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

	if len(valid) == 0 {
		return nil, errs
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
		errs = append(errs, fmt.Errorf("failed to bulk create ingestion logs: %v", err))
		p.metrics.RecordIngestionLogCreate(ctx, false)
		return err, errs
	}

	// Phase 5: Post-processing — metrics, graph upserts, send to channel
	for i, result := range results {
		if result == nil {
			continue
		}

		v := valid[i]
		ingestionLog := result.IngestionLog
		id := result.ID

		if !result.WasDuplicate {
			p.logger.Debug("created new ingestion log", "id", id, "externalID", ingestionLog.GetId())
		} else {
			p.logger.Debug("ingested duplicate ingestion log", "id", id, "externalID", ingestionLog.GetId())
		}

		if result.Requeued {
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

	return nil, errs
}

func decompressBrotli(data []byte) ([]byte, error) {
	r := brotli.NewReader(bytes.NewReader(data))
	out, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("brotli decompress: %w", err)
	}
	return out, nil
}
