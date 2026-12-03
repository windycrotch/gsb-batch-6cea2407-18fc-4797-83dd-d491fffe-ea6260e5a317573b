package reconciler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	mnp "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
	mr "github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

func strPtr(s string) *string { return &s }

// testCompressBrotli compresses data using brotli for test message construction.
func testCompressBrotli(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, 1)
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// withFastStreamTiming shrinks the package-level stream timing knobs so the
// redelivery/loop tests run in milliseconds. The read block stays large
// enough (50ms) for local miniredis round-trips under -race.
func withFastStreamTiming(t *testing.T) {
	t.Helper()
	prevReadBlock := streamReadBlock
	prevBase := streamRetryBaseDelay
	prevMax := streamRetryMaxDelay
	prevIdle := streamOrphanReclaimMinIdle
	prevAttempts := streamCleanupAttempts
	prevCleanupDelay := streamCleanupRetryDelay
	streamReadBlock = 50 * time.Millisecond
	streamRetryBaseDelay = time.Millisecond
	streamRetryMaxDelay = 10 * time.Millisecond
	streamOrphanReclaimMinIdle = time.Millisecond
	streamCleanupAttempts = 2
	streamCleanupRetryDelay = time.Millisecond
	t.Cleanup(func() {
		streamReadBlock = prevReadBlock
		streamRetryBaseDelay = prevBase
		streamRetryMaxDelay = prevMax
		streamOrphanReclaimMinIdle = prevIdle
		streamCleanupAttempts = prevAttempts
		streamCleanupRetryDelay = prevCleanupDelay
	})
}

func siteEntity(name string) *diodepb.Entity {
	return &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: name}}}
}

func compressedSiteMessage(t *testing.T, id, siteName string) redis.XMessage {
	t.Helper()
	reqBytes, err := proto.Marshal(&diodepb.IngestRequest{
		Id:       id,
		Entities: []*diodepb.Entity{siteEntity(siteName)},
	})
	require.NoError(t, err)
	return redis.XMessage{
		ID: "1700000000000-0",
		Values: map[string]interface{}{
			"request":      string(testCompressBrotli(t, reqBytes)),
			"encoding":     "br",
			"ingestion_ts": "1720425600",
		},
	}
}

// TestHandleStreamMessageOutcomes verifies the explicit correspondence between
// processing outcome and ACK/DELETE: terminal outcomes (success and permanent
// poison) are acked+deleted; the disposition is reported to the loop.
func TestHandleStreamMessageOutcomes(t *testing.T) {
	tests := []struct {
		name              string
		msg               redis.XMessage
		setupRepo         bool
		expectDisposition messageDisposition
		expectHandleOK    bool
		expectAckDel      bool
		expectPermanent   int64
		expectRetryable   int64
	}{
		{
			name:              "successful processing settles ack+delete",
			msg:               compressedSiteMessage(t, "req123", "test-site-name"),
			setupRepo:         true,
			expectDisposition: dispositionTerminal,
			expectHandleOK:    true,
			expectAckDel:      true,
		},
		{
			name: "unmarshal error is permanent poison and is acked+deleted",
			msg: redis.XMessage{
				ID:     "2",
				Values: map[string]interface{}{"request": "invalid-request", "ingestion_ts": "1720425600"},
			},
			expectDisposition: dispositionTerminal,
			expectHandleOK:    false,
			expectAckDel:      true,
			expectPermanent:   1,
		},
		{
			name: "brotli decompress error is permanent poison and is acked+deleted",
			msg: redis.XMessage{
				ID: "3",
				Values: map[string]interface{}{
					"request":      "not-a-brotli-payload",
					"encoding":     "br",
					"ingestion_ts": "1720425600",
				},
			},
			expectDisposition: dispositionTerminal,
			expectHandleOK:    false,
			expectAckDel:      true,
			expectPermanent:   1,
		},
		{
			name: "request field missing is permanent poison and is acked+deleted",
			msg: redis.XMessage{
				ID:     "4",
				Values: map[string]interface{}{"ingestion_ts": "1720425600"},
			},
			expectDisposition: dispositionTerminal,
			expectHandleOK:    false,
			expectAckDel:      true,
			expectPermanent:   1,
		},
		{
			name: "all entities invalid is permanent and is acked+deleted",
			msg: func() redis.XMessage {
				reqBytes, err := proto.Marshal(&diodepb.IngestRequest{
					Id:       "req-no-entities",
					Entities: []*diodepb.Entity{{Entity: nil}},
				})
				require.NoError(t, err)
				return redis.XMessage{
					ID: "5",
					Values: map[string]interface{}{
						"request":      string(testCompressBrotli(t, reqBytes)),
						"encoding":     "br",
						"ingestion_ts": "1720425600",
					},
				}
			}(),
			expectDisposition: dispositionTerminal,
			expectHandleOK:    false,
			expectAckDel:      true,
			expectPermanent:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			mockRedisStreamClient := new(mr.RedisClient)
			mockNbClient := new(mnp.NetBoxAPI)
			mockRepository := new(mr.Repository)
			mockMetrics := mr.NewMetrics(t)
			logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

			p := &IngestionProcessor{
				redisClient:        new(mr.RedisClient),
				redisStreamClient:  mockRedisStreamClient,
				redisStreamID:      "test-stream",
				redisConsumerGroup: "test-group",
				logger:             logger,
				Config:             Config{},
				ops:                NewOps(mockRepository, mockNbClient, logger, nil),
				metrics:            mockMetrics,
				retry:              newStreamRetryTracker(),
			}

			if tt.setupRepo {
				mockRepository.EXPECT().WithDedupLocks(mock.Anything, mock.Anything, mock.Anything).
					RunAndReturn(func(_ context.Context, _ []string, fn func(ops.DedupRepository) error) error {
						return fn(mockRepository)
					})
				mockRepository.On("FindPriorIngestionLogsByEntityHashes", mock.Anything, mock.Anything).Return(map[string]*ops.PriorIngestionLog{}, nil)
				mockRepository.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
					func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) map[string]int32 {
						result := make(map[string]int32, len(logs))
						for _, log := range logs {
							result[log.Id] = 1
						}
						return result
					}, nil)
				mockMetrics.On("RecordHandleMessage", mock.Anything, true).Return()
				mockMetrics.On("RecordIngestionLogCreate", mock.Anything, true).Return()
			} else {
				mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return()
			}

			if tt.expectAckDel {
				okCmd := redis.NewIntCmd(ctx)
				mockRedisStreamClient.On("XAck", mock.Anything, "test-stream", "test-group", tt.msg.ID).Return(okCmd)
				mockRedisStreamClient.On("XDel", mock.Anything, "test-stream", tt.msg.ID).Return(okCmd)
			}

			disp, err := p.handleStreamMessage(ctx, tt.msg, false)
			require.Equal(t, tt.expectDisposition, disp)
			if tt.expectDisposition == dispositionRetryable {
				require.Error(t, err)
			}

			stats := p.StreamMessageStats()
			require.Equal(t, tt.expectPermanent, stats.PermanentFailures)
			require.Equal(t, tt.expectRetryable, stats.RetryableFailures)

			if tt.expectAckDel {
				mockRedisStreamClient.AssertCalled(t, "XAck", mock.Anything, "test-stream", "test-group", tt.msg.ID)
				mockRedisStreamClient.AssertCalled(t, "XDel", mock.Anything, "test-stream", tt.msg.ID)
			}
			if tt.expectHandleOK {
				mockMetrics.AssertCalled(t, "RecordHandleMessage", mock.Anything, true)
			} else {
				mockMetrics.AssertCalled(t, "RecordHandleMessage", mock.Anything, false)
			}
		})
	}
}

// A recoverable batch-write failure must NOT ack/delete the entry: it stays in
// the group PEL as the re-delivery trace and the retry tracker schedules a
// backoff. The loop's deliver() wrapper is what marks the tracker.
func TestHandleStreamMessageRetryableFailureRetainsEntry(t *testing.T) {
	withFastStreamTiming(t)
	ctx := context.Background()
	mockRedisStreamClient := new(mr.RedisClient)
	mockOps := mr.NewIngestionProcessorOps(t)
	mockMetrics := mr.NewMetrics(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	tracker := newStreamRetryTracker()
	p := &IngestionProcessor{
		redisStreamClient:  mockRedisStreamClient,
		redisStreamID:      "test-stream",
		redisConsumerGroup: "test-group",
		logger:             logger,
		ops:                mockOps,
		metrics:            mockMetrics,
		retry:              tracker,
	}

	msg := compressedSiteMessage(t, "req-fail", "site")
	mockOps.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	mockOps.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(nil, errors.New("connection refused"))
	mockMetrics.On("RecordHandleMessage", mock.Anything, false).Return()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, false).Return()

	// No XAck/XDel expectations: any settlement call is an unexpected mock call
	// (and would fail the test).
	p.deliver(ctx, msg, false, tracker)

	require.Equal(t, 1, tracker.attempts[msg.ID])
	require.False(t, tracker.due(msg.ID), "backoff must delay the next redelivery")

	stats := p.StreamMessageStats()
	require.Equal(t, int64(1), stats.RetryableFailures)
	require.Equal(t, int64(1), stats.DeliveryAttempts)
	require.Equal(t, int64(0), stats.PermanentFailures)

	mockRedisStreamClient.AssertNotCalled(t, "XAck")
	mockRedisStreamClient.AssertNotCalled(t, "XDel")
	mockOps.AssertExpectations(t)
	mockMetrics.AssertExpectations(t)
}

// When XAck fails the entry must not be XDeled: it remains pending so the
// pending scan redelivers it (dedup makes reprocessing idempotent).
func TestSettleTerminalAckFailureSkipsDelete(t *testing.T) {
	withFastStreamTiming(t)
	ctx := context.Background()
	mockRedisStreamClient := new(mr.RedisClient)
	mockMetrics := mr.NewMetrics(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	p := &IngestionProcessor{
		redisStreamClient:  mockRedisStreamClient,
		redisStreamID:      "test-stream",
		redisConsumerGroup: "test-group",
		logger:             logger,
		metrics:            mockMetrics,
	}

	msg := redis.XMessage{ID: "1700000000000-0", Values: map[string]interface{}{}}

	failedAck := redis.NewIntCmd(ctx)
	failedAck.SetErr(errors.New("redis connection reset"))
	mockRedisStreamClient.On("XAck", mock.Anything, "test-stream", "test-group", msg.ID).Return(failedAck)

	p.settleTerminal(ctx, msg)

	require.Equal(t, int64(1), p.StreamMessageStats().AckFailures)
	mockRedisStreamClient.AssertNotCalled(t, "XDel")
}

// A failed XDel after a successful XAck is retried/bounded and counted; the
// failure is logged with the message id instead of being silent.
func TestSettleTerminalDeleteFailureLoggedAndCounted(t *testing.T) {
	withFastStreamTiming(t)
	ctx := context.Background()
	mockRedisStreamClient := new(mr.RedisClient)
	mockMetrics := mr.NewMetrics(t)

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	p := &IngestionProcessor{
		redisStreamClient:  mockRedisStreamClient,
		redisStreamID:      "test-stream",
		redisConsumerGroup: "test-group",
		logger:             logger,
		metrics:            mockMetrics,
	}

	msg := redis.XMessage{ID: "1700000000001-0", Values: map[string]interface{}{}}

	okAck := redis.NewIntCmd(ctx)
	failedDel := redis.NewIntCmd(ctx)
	failedDel.SetErr(errors.New("NOPERM no permission to run xdel"))
	mockRedisStreamClient.On("XAck", mock.Anything, "test-stream", "test-group", msg.ID).Return(okAck)
	mockRedisStreamClient.On("XDel", mock.Anything, "test-stream", msg.ID).Return(failedDel)

	p.settleTerminal(ctx, msg)

	require.Equal(t, int64(1), p.StreamMessageStats().DeleteFailures)
	require.Contains(t, logs.String(), "failed to delete acknowledged stream entry")
	require.Contains(t, logs.String(), msg.ID)
}

// Legacy uncompressed messages (no encoding field) follow the same terminal
// ack+delete contract as compressed ones.
func TestHandleStreamMessageLegacyUncompressed(t *testing.T) {
	ctx := context.Background()
	mockRedisStreamClient := new(mr.RedisClient)
	mockNbClient := new(mnp.NetBoxAPI)
	mockRepository := new(mr.Repository)
	mockMetrics := mr.NewMetrics(t)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	p := &IngestionProcessor{
		redisClient:        new(mr.RedisClient),
		redisStreamClient:  mockRedisStreamClient,
		redisStreamID:      "test-stream",
		redisConsumerGroup: "test-group",
		logger:             logger,
		Config:             Config{},
		ops:                NewOps(mockRepository, mockNbClient, logger, nil),
		metrics:            mockMetrics,
		retry:              newStreamRetryTracker(),
	}

	reqBytes, err := proto.Marshal(&diodepb.IngestRequest{
		Id: "legacy-req",
		Entities: []*diodepb.Entity{
			{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "legacy-site"}}},
		},
	})
	require.NoError(t, err)

	request := redis.XMessage{
		ID: "1",
		Values: map[string]interface{}{
			"request":      string(reqBytes),
			"ingestion_ts": "1720425600",
		},
	}

	mockRepository.EXPECT().WithDedupLocks(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []string, fn func(ops.DedupRepository) error) error {
			return fn(mockRepository)
		})
	mockRepository.On("FindPriorIngestionLogsByEntityHashes", mock.Anything, mock.Anything).Return(map[string]*ops.PriorIngestionLog{}, nil)
	mockRepository.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) map[string]int32 {
			result := make(map[string]int32, len(logs))
			for _, log := range logs {
				result[log.Id] = 1
			}
			return result
		}, nil)
	okCmd := redis.NewIntCmd(ctx)
	mockRedisStreamClient.On("XAck", mock.Anything, "test-stream", "test-group", "1").Return(okCmd)
	mockRedisStreamClient.On("XDel", mock.Anything, "test-stream", "1").Return(okCmd)
	mockMetrics.On("RecordHandleMessage", mock.Anything, true).Return()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, true).Return()

	disp, err := p.handleStreamMessage(ctx, request, false)
	require.NoError(t, err)
	require.Equal(t, dispositionTerminal, disp)

	mockRepository.AssertExpectations(t)
	mockRedisStreamClient.AssertCalled(t, "XAck", mock.Anything, "test-stream", "test-group", "1")
	mockRedisStreamClient.AssertCalled(t, "XDel", mock.Anything, "test-stream", "1")
}

// A fatal consumer-group creation error surfaces from the loop (Start fails
// fast rather than spinning without a group).
func TestConsumeIngestionStreamGroupCreateError(t *testing.T) {
	ctx := context.Background()
	mockRedisClient := new(mr.RedisClient)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	status := redis.NewStatusCmd(ctx)
	status.SetErr(errors.New("group create error"))
	mockRedisClient.On("XGroupCreateMkStream", ctx, "test-stream", "test-group", "$").Return(status)

	mockMetrics := mr.NewMetrics(t)
	p := &IngestionProcessor{
		redisStreamClient: mockRedisClient,
		logger:            logger,
		metrics:           mockMetrics,
	}

	err := p.consumeIngestionStream(ctx, ctx, "test-stream", "test-group", "test-consumer")
	require.Error(t, err)
	mockRedisClient.AssertExpectations(t)
}

// The loop keeps cycling through the three read phases and exits promptly when
// the loop context is canceled (shutdown signal) without processing messages.
func TestConsumeIngestionStreamExitsOnCancel(t *testing.T) {
	withFastStreamTiming(t)
	loopCtx, cancel := context.WithCancel(context.Background())
	workCtx := context.Background()
	mockRedisClient := new(mr.RedisClient)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	mockMetrics := mr.NewMetrics(t)

	groupStatus := redis.NewStatusCmd(loopCtx)
	mockRedisClient.On("XGroupCreateMkStream", mock.Anything, "test-stream", "test-group", "$").Return(groupStatus)

	autoClaimCmd := redis.NewXAutoClaimCmd(loopCtx)
	mockRedisClient.On("XAutoClaim", mock.Anything, mock.Anything).Return(autoClaimCmd)

	emptyReadCmd := redis.NewXStreamSliceCmd(loopCtx)
	emptyReadCmd.SetErr(redis.Nil)
	var readOnce sync.Once
	readStarted := make(chan struct{})
	mockRedisClient.On("XReadGroup", mock.Anything, mock.Anything).
		Return(emptyReadCmd).
		Run(func(mock.Arguments) { readOnce.Do(func() { close(readStarted) }) })

	p := &IngestionProcessor{
		redisStreamClient: mockRedisClient,
		logger:            logger,
		metrics:           mockMetrics,
		retry:             newStreamRetryTracker(),
	}

	done := make(chan error, 1)
	go func() {
		done <- p.consumeIngestionStream(loopCtx, workCtx, "test-stream", "test-group", "test-consumer")
	}()

	select {
	case <-readStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("loop never issued an XReadGroup")
	}

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("consume loop did not exit after context cancellation")
	}
}

func TestCompressChangeSet(t *testing.T) {
	cs := changeset.ChangeSet{
		ID: "5663a77e-9bad-4981-afe9-778d8a9f2b8b5",
		Changes: []changeset.Change{
			{
				ID:            "5663a77e-9bad-4981-afe9-778d8a9f2b8b6",
				ChangeType:    changeset.ChangeTypeCreate,
				ObjectType:    "extras.tag",
				ObjectID:      nil,
				ObjectVersion: nil,
				After:         json.RawMessage(`{"name": "tag 2", "slug": "tag-2"}`),
			},
			{
				ID:            "5663a77e-9bad-4981-afe9-778d8a9f2b8b5",
				ChangeType:    changeset.ChangeTypeUpdate,
				ObjectType:    "dcim.site",
				ObjectID:      nil,
				ObjectVersion: nil,
				After:         json.RawMessage(`{"name": "Site A", "slug": "site-a", "status": "active", "tags": [{"id": 1, "name": "tag 1", "slug": "tag-1"}, {"id": 2, "name": "tag 2", "slug": "tag-2"}]}`),
			},
		},
	}
	compressed, err := changeset.CompressChangeSet(&cs)
	require.NoError(t, err)

	r := brotli.NewReader(bytes.NewReader(compressed))
	var decodedOutput bytes.Buffer
	n, err := io.Copy(&decodedOutput, r)
	require.NoError(t, err)

	csJSON, err := json.Marshal(cs)
	require.NoError(t, err)

	require.Equal(t, int64(len(csJSON)), n)
	require.Equal(t, csJSON, decodedOutput.Bytes())
	require.Contains(t, decodedOutput.String(), "5663a77e-9bad-4981-afe9-778d8a9f2b8b5")
}
