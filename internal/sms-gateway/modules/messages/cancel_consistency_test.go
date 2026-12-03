//nolint:testpackage // in-package test required to exercise the state machine and unexported models directly.
package messages

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	cacheImpl "github.com/go-core-fx/cachefx/cache"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// Test doubles and harness
// ---------------------------------------------------------------------------

// stubNotifier records cancellation/enqueue notifications instead of publishing
// them through the event/push graph. Notify is invoked from a goroutine by the
// service, so all state is guarded.
type stubNotifier struct {
	mu    sync.Mutex
	calls []stubNotifyCall
	err   error
}

type stubNotifyCall struct {
	UserID   string
	DeviceID string
	Event    events.Event
}

func (n *stubNotifier) Notify(userID string, deviceID *string, event events.Event) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	call := stubNotifyCall{UserID: userID, Event: event}
	if deviceID != nil {
		call.DeviceID = *deviceID
	}
	n.calls = append(n.calls, call)

	return n.err
}

func (n *stubNotifier) Calls() []stubNotifyCall {
	n.mu.Lock()
	defer n.mu.Unlock()

	return append([]stubNotifyCall(nil), n.calls...)
}

// failingCache is a cache.Cache that rejects every operation. It simulates the
// cache backend being unavailable (Redis down, memory store failure, ...).
type failingCache struct{}

var errCacheDown = errors.New("cache backend unavailable")

func (failingCache) Set(context.Context, string, []byte, ...cacheImpl.Option) error {
	return errCacheDown
}
func (failingCache) SetOrFail(context.Context, string, []byte, ...cacheImpl.Option) error {
	return errCacheDown
}
func (failingCache) Get(context.Context, string, ...cacheImpl.GetOption) ([]byte, error) {
	return nil, errCacheDown
}
func (failingCache) GetAndDelete(context.Context, string) ([]byte, error) {
	return nil, errCacheDown
}
func (failingCache) Delete(context.Context, string) error { return errCacheDown }
func (failingCache) Cleanup(context.Context) error        { return errCacheDown }
func (failingCache) Drain(context.Context) (map[string][]byte, error) {
	return nil, errCacheDown
}
func (failingCache) Close() error { return nil }

type cancelEnv struct {
	t   *testing.T
	ctx context.Context

	db      *gorm.DB
	storage cacheImpl.Cache
	svc     *Service
	notif   *stubNotifier

	userID string
	devID  string
	device devices.Device

	phoneA string
	phoneB string
}

func newCancelEnv(t *testing.T, storage cacheImpl.Cache) *cancelEnv {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	// A single connection makes the interleaved sequences deterministic and
	// serializes transactions the way a single MySQL connection would.
	sqlDB.SetMaxOpenConns(1)

	createMessageTables(t, db)

	if storage == nil {
		storage = cacheImpl.NewMemory(time.Minute)
	}

	const userID = "user-cancel-test"
	const devID = "dev-cancel-test-0001"

	cfg := Config{
		CacheTTL:          time.Minute,
		ListCountCacheTTL: time.Minute,
		HashingInterval:   time.Hour,
	}

	repo := NewRepository(db)
	metrics := SharedTestMetrics()
	stateC := newCache(cfg, storage)
	countC := newCountCache(cfg, storage, zap.NewNop())
	worker := newHashingWorker(cfg, repo, zap.NewNop())
	limiter := NewLimiter(cfg.Queue, repo, storage, metrics, zap.NewNop())
	notif := &stubNotifier{}

	var seq int
	idgen := func() string {
		seq++
		return fmt.Sprintf("generated-%03d", seq)
	}

	svc := NewService(
		cfg,
		limiter,
		repo,
		notif,
		metrics,
		stateC,
		countC,
		worker,
		zap.NewNop(),
		idgen,
	)

	device := devices.Device{
		DeviceInput: devices.DeviceInput{
			ID:     devID,
			UserID: userID,
		},
	}

	return &cancelEnv{
		t:       t,
		ctx:     context.Background(),
		db:      db,
		storage: storage,
		svc:     svc,
		notif:   notif,
		userID:  userID,
		devID:   devID,
		device:  device,
		phoneA:  "+79990001234",
		phoneB:  "+79990005678",
	}
}

// createMessageTables creates the messages schema in SQLite with the columns
// the service and repository touch. The production schema is MySQL-specific;
// the shape here mirrors messageModel/messageRecipientModel/messageStateModel.
func createMessageTables(t *testing.T, db *gorm.DB) {
	t.Helper()

	ddls := []string{
		`CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at datetime DEFAULT CURRENT_TIMESTAMP,
			updated_at datetime DEFAULT CURRENT_TIMESTAMP,
			deleted_at datetime,
			user_id varchar(32) NOT NULL,
			device_id varchar(21) NOT NULL,
			ext_id varchar(36) NOT NULL,
			type varchar(10) NOT NULL DEFAULT 'Text',
			content mediumtext NOT NULL,
			state varchar(20) NOT NULL DEFAULT 'Pending',
			valid_until datetime,
			schedule_at datetime,
			sim_number integer,
			with_delivery_report integer NOT NULL DEFAULT 1,
			priority integer NOT NULL DEFAULT 0,
			is_hashed integer NOT NULL DEFAULT 0,
			is_encrypted integer NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE message_recipients (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id BIGINT NOT NULL,
			phone_number varchar(512) NOT NULL,
			state varchar(20) NOT NULL DEFAULT 'Pending',
			error varchar(256)
		)`,
		`CREATE TABLE message_states (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id BIGINT NOT NULL,
			state varchar(20) NOT NULL,
			updated_at datetime NOT NULL
		)`,
	}
	for _, ddl := range ddls {
		require.NoError(t, db.Exec(ddl).Error)
	}
}

func (e *cancelEnv) enqueueText(id, phone string) *MessageState {
	e.t.Helper()

	state, err := e.svc.Enqueue(e.ctx, e.device, MessageInput{
		MessageContent: MessageContent{
			TextContent: &TextContent{Text: "hello " + id},
		},
		ID:           id,
		PhoneNumbers: []string{phone},
	}, EnqueueOptions{SkipPhoneValidation: true})
	require.NoError(e.t, err)
	require.Equal(e.t, id, state.ID)

	return state
}

func (e *cancelEnv) report(id string, state ProcessingState, phone string) BatchItemResult {
	e.t.Helper()

	now := time.Now()
	results := e.svc.ApplyStateBatch(&e.device, []MessageStateInput{{
		ID:    id,
		State: state,
		Recipients: []smsgateway.RecipientState{{
			PhoneNumber: phone,
			State:       smsgateway.ProcessingState(state),
		}},
		States: map[string]time.Time{
			string(ProcessingStateProcessed): now.Add(-time.Second),
			string(state):                    now,
		},
	}})
	require.Len(e.t, results, 1)

	return results[0]
}

func (e *cancelEnv) dbState(extID string) ProcessingState {
	e.t.Helper()

	var m messageModel
	require.NoError(e.t, e.db.Where("ext_id = ? AND user_id = ?", extID, e.userID).First(&m).Error)

	return m.State
}

func (e *cancelEnv) dbStateHistory(extID string) []ProcessingState {
	e.t.Helper()

	var m messageModel
	require.NoError(e.t, e.db.Select("id").Where("ext_id = ? AND user_id = ?", extID, e.userID).First(&m).Error)

	var rows []messageStateModel
	require.NoError(e.t, e.db.Where("message_id = ?", m.ID).Order("id ASC").Find(&rows).Error)

	states := make([]ProcessingState, 0, len(rows))
	for _, row := range rows {
		states = append(states, row.State)
	}

	return states
}

func (e *cancelEnv) dbRecipientState(extID, phone string) ProcessingState {
	e.t.Helper()

	var m messageModel
	require.NoError(e.t, e.db.Select("id").Where("ext_id = ? AND user_id = ?", extID, e.userID).First(&m).Error)

	var r messageRecipientModel
	require.NoError(e.t, e.db.
		Where("message_id = ? AND phone_number = ?", m.ID, phone).
		First(&r).Error)

	return r.State
}

func (e *cancelEnv) pendingIDs() []string {
	e.t.Helper()

	msgs, err := e.svc.SelectPending(e.devID, MessagesOrderLIFO)
	require.NoError(e.t, err)

	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.ID)
	}

	return ids
}

func (e *cancelEnv) countByState(state ProcessingState) int64 {
	e.t.Helper()

	_, total, err := e.svc.SelectStates(
		e.userID,
		*new(SelectFilter).WithState(state),
		SelectOptions{Limit: 100},
	)
	require.NoError(e.t, err)

	return total
}

// ---------------------------------------------------------------------------
// Scenario 1: cancel before the device pulls again, immediate Cancelling view,
// device confirmation converges to Cancelled, late send report is rejected.
// ---------------------------------------------------------------------------

func TestCancelFlow_CancelBlocksPullAndConvergesOnConfirmation(t *testing.T) {
	t.Parallel()

	e := newCancelEnv(t, nil)
	const id = "msg-cancel-happy-01"
	e.enqueueText(id, e.phoneA)

	// The device pulls the message while it is still Pending (the interleaving
	// that makes the race possible).
	require.Equal(t, []string{id}, e.pendingIDs())

	// Populate the Pending list-total cache while the message is still Pending;
	// the second call is a cache hit. The post-cancel read below must prove
	// invalidation instead of relying on a first-time database count.
	require.Equal(t, int64(1), e.countByState(ProcessingStatePending))
	require.Equal(t, int64(1), e.countByState(ProcessingStatePending))

	// User cancels: the response must immediately show the intermediate state.
	cancelled, err := e.svc.CancelMessage(e.userID, id)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, cancelled.State)

	// The single-message query must not return the pre-cancel cached Pending.
	got, err := e.svc.GetState(e.userID, id)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, got.State)

	// Database and its history/recipients reflect the cancellation.
	require.Equal(t, ProcessingStateCancelling, e.dbState(id))
	require.Equal(t,
		[]ProcessingState{ProcessingStatePending, ProcessingStateCancelling},
		e.dbStateHistory(id),
	)
	require.Equal(t, ProcessingStateCancelling, e.dbRecipientState(id, e.phoneA))

	// After the cancel committed, no device may fetch the message as sendable.
	require.Empty(t, e.pendingIDs(), "cancelled message must not be returned by pull")

	// The Pending total cached before the cancel (1) must be invalidated: the
	// next read reloads from the database and reports 0; the Cancelling total
	// is 1.
	require.Equal(t, int64(0), e.countByState(ProcessingStatePending), "total must not be stale after cancel")
	require.Equal(t, int64(1), e.countByState(ProcessingStateCancelling))

	// The service publishes both enqueue and cancellation notifications from
	// detached goroutines, so wait for the cancellation event specifically
	// instead of assuming it is the first/only recorded call.
	var cancelCall stubNotifyCall
	require.Eventually(t, func() bool {
		for _, call := range e.notif.Calls() {
			if call.Event.EventType == smsgateway.PushMessageCancelled &&
				call.Event.Data["messageId"] == id {
				cancelCall = call

				return true
			}
		}

		return false
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, e.devID, cancelCall.DeviceID)

	// Device confirms cancellation -> the intermediate state converges.
	res := e.report(id, ProcessingStateCancelled, e.phoneA)
	require.True(t, res.Accepted, "cancellation confirmation must be accepted: %+v", res)
	require.Equal(t, ProcessingStateCancelled, res.State)

	got, err = e.svc.GetState(e.userID, id)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelled, got.State)
	require.Equal(t, ProcessingStateCancelled, e.dbState(id))
	require.Contains(t, e.dbStateHistory(id), ProcessingStateCancelled)
	require.Equal(t, ProcessingStateCancelled, e.dbRecipientState(id, e.phoneA))

	// A late delivery result (the device actually sent it before/during the
	// cancellation) must not move the message back to Sent.
	late := e.report(id, ProcessingStateSent, e.phoneA)
	require.False(t, late.Accepted)
	require.Equal(t, BatchRejectCancellationLocked, late.Code)
	require.Equal(t, ProcessingStateCancelled, late.State)

	require.Equal(t, ProcessingStateCancelled, e.dbState(id))
	require.NotContains(t, e.dbStateHistory(id), ProcessingStateSent,
		"rejected report must not add a Sent history entry")
	require.Equal(t, ProcessingStateCancelled, e.dbRecipientState(id, e.phoneA))

	got, err = e.svc.GetState(e.userID, id)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelled, got.State)

	// Repeating the Cancelled confirmation is idempotent and accepted.
	again := e.report(id, ProcessingStateCancelled, e.phoneA)
	require.True(t, again.Accepted, "duplicate cancellation confirmation must be accepted")
}

// ---------------------------------------------------------------------------
// Scenario 2: the exact reported incident - device pulled before cancel, then
// reports a mixed batch containing the cancelled message (Sent) and a normal
// message (Sent). The cancelled entry is rejected without overwriting the
// cancellation; the normal entry is persisted; the batch result identifies the
// rejected entry.
// ---------------------------------------------------------------------------

func TestCancelRace_MixedBatchKeepsCancellationAndPersistsOthers(t *testing.T) {
	t.Parallel()

	e := newCancelEnv(t, nil)
	const cancelledID = "msg-race-cancelled"
	const normalID = "msg-race-normal"

	e.enqueueText(cancelledID, e.phoneA)
	e.enqueueText(normalID, e.phoneB)

	// Device pulls the whole queue before the cancellation lands.
	pulled := e.pendingIDs()
	require.ElementsMatch(t, []string{cancelledID, normalID}, pulled)

	// User cancels the first message only.
	cancelled, err := e.svc.CancelMessage(e.userID, cancelledID)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, cancelled.State)

	// Pull after cancel returns only the still-pending normal message.
	require.Equal(t, []string{normalID}, e.pendingIDs())

	// Device reports one mixed batch: cancelled message claims Sent, normal
	// message claims Sent.
	now := time.Now()
	results := e.svc.ApplyStateBatch(&e.device, []MessageStateInput{
		{
			ID:    cancelledID,
			State: ProcessingStateSent,
			Recipients: []smsgateway.RecipientState{{
				PhoneNumber: e.phoneA,
				State:       smsgateway.ProcessingStateSent,
			}},
			States: map[string]time.Time{
				string(ProcessingStateProcessed): now.Add(-2 * time.Second),
				string(ProcessingStateSent):      now,
			},
		},
		{
			ID:    normalID,
			State: ProcessingStateSent,
			Recipients: []smsgateway.RecipientState{{
				PhoneNumber: e.phoneB,
				State:       smsgateway.ProcessingStateSent,
			}},
			States: map[string]time.Time{
				string(ProcessingStateProcessed): now.Add(-2 * time.Second),
				string(ProcessingStateSent):      now,
			},
		},
	})

	require.Len(t, results, 2)

	// First entry: the cancelled message's send result is not accepted.
	require.False(t, results[0].Accepted)
	require.Equal(t, cancelledID, results[0].ID)
	require.Equal(t, BatchRejectCancellationLocked, results[0].Code)
	require.Equal(t, ProcessingStateCancelling, results[0].State)

	// Second entry: the normal message is accepted and persisted.
	require.True(t, results[1].Accepted)
	require.Equal(t, normalID, results[1].ID)
	require.Equal(t, ProcessingStateSent, results[1].State)

	// Database truth matches the batch decision.
	require.Equal(t, ProcessingStateCancelling, e.dbState(cancelledID),
		"cancelled message must not be rewritten to Sent")
	require.Equal(t, ProcessingStateSent, e.dbState(normalID))
	require.NotContains(t, e.dbStateHistory(cancelledID), ProcessingStateSent)
	require.Contains(t, e.dbStateHistory(normalID), ProcessingStateSent)
	require.Equal(t, ProcessingStateCancelling, e.dbRecipientState(cancelledID, e.phoneA))
	require.Equal(t, ProcessingStateSent, e.dbRecipientState(normalID, e.phoneB))

	// User queries see exactly the same states as the database/device outcome.
	gotCancelled, err := e.svc.GetState(e.userID, cancelledID)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, gotCancelled.State)

	gotNormal, err := e.svc.GetState(e.userID, normalID)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateSent, gotNormal.State)

	// List totals are fresh: Sent counts only the normal message; Pending is 0.
	require.Equal(t, int64(1), e.countByState(ProcessingStateSent))
	require.Equal(t, int64(0), e.countByState(ProcessingStatePending))
	require.Equal(t, int64(1), e.countByState(ProcessingStateCancelling))

	// The device then confirms the cancellation; the flow converges.
	confirm := e.report(cancelledID, ProcessingStateCancelled, e.phoneA)
	require.True(t, confirm.Accepted)
	require.Equal(t, ProcessingStateCancelled, e.dbState(cancelledID))

	// A subsequent Delivered report is still rejected.
	delivered := e.report(cancelledID, ProcessingStateDelivered, e.phoneA)
	require.False(t, delivered.Accepted)
	require.Equal(t, BatchRejectCancellationLocked, delivered.Code)
	require.Equal(t, ProcessingStateCancelled, e.dbState(cancelledID))
}

// ---------------------------------------------------------------------------
// Scenario 3: one failing/unknown entry in a batch must not roll back the
// others, and the caller can identify every unaccepted entry.
// ---------------------------------------------------------------------------

func TestBatch_PartialFailureIsolationAndReporting(t *testing.T) {
	t.Parallel()

	e := newCancelEnv(t, nil)
	const good1 = "msg-batch-good-1"
	const good2 = "msg-batch-good-2"
	const cancelled = "msg-batch-cancelled"
	const missing = "msg-batch-missing"

	e.enqueueText(good1, e.phoneA)
	e.enqueueText(good2, e.phoneB)
	e.enqueueText(cancelled, e.phoneA)

	_, err := e.svc.CancelMessage(e.userID, cancelled)
	require.NoError(t, err)

	now := time.Now()
	results := e.svc.ApplyStateBatch(&e.device, []MessageStateInput{
		// 1. normal success -> Sent
		{
			ID: good1, State: ProcessingStateSent,
			Recipients: []smsgateway.RecipientState{{PhoneNumber: e.phoneA, State: smsgateway.ProcessingStateSent}},
			States:     map[string]time.Time{string(ProcessingStateSent): now},
		},
		// 2. unknown message for this device -> not_found, must not abort batch
		{
			ID: missing, State: ProcessingStateSent,
			Recipients: []smsgateway.RecipientState{{PhoneNumber: e.phoneB, State: smsgateway.ProcessingStateSent}},
			States:     map[string]time.Time{string(ProcessingStateSent): now},
		},
		// 3. cancelled message with a delivery result -> cancellation_locked
		{
			ID: cancelled, State: ProcessingStateSent,
			Recipients: []smsgateway.RecipientState{{PhoneNumber: e.phoneA, State: smsgateway.ProcessingStateSent}},
			States:     map[string]time.Time{string(ProcessingStateSent): now},
		},
		// 4. second normal success -> Delivered
		{
			ID: good2, State: ProcessingStateDelivered,
			Recipients: []smsgateway.RecipientState{{PhoneNumber: e.phoneB, State: smsgateway.ProcessingStateDelivered}},
			States:     map[string]time.Time{string(ProcessingStateDelivered): now},
		},
	})

	require.Len(t, results, 4)

	require.True(t, results[0].Accepted, "good1 accepted: %+v", results[0])
	require.Equal(t, good1, results[0].ID)
	require.Equal(t, ProcessingStateSent, results[0].State)

	require.False(t, results[1].Accepted)
	require.Equal(t, missing, results[1].ID)
	require.Equal(t, BatchRejectNotFound, results[1].Code)

	require.False(t, results[2].Accepted)
	require.Equal(t, cancelled, results[2].ID)
	require.Equal(t, BatchRejectCancellationLocked, results[2].Code)
	require.Equal(t, ProcessingStateCancelling, results[2].State)

	require.True(t, results[3].Accepted, "good2 accepted: %+v", results[3])
	require.Equal(t, ProcessingStateDelivered, results[3].State)

	// The entries around the failures were still persisted independently.
	require.Equal(t, ProcessingStateSent, e.dbState(good1))
	require.Equal(t, ProcessingStateDelivered, e.dbState(good2))
	require.Equal(t, ProcessingStateCancelling, e.dbState(cancelled))
}

// ---------------------------------------------------------------------------
// Scenario 4: a state report mutates rows and therefore state-filtered list
// totals; a total cached before the report must not be served afterwards.
// ---------------------------------------------------------------------------

func TestListTotal_InvalidatedAfterStateReport(t *testing.T) {
	t.Parallel()

	e := newCancelEnv(t, nil)
	const id1 = "msg-count-report-1"
	const id2 = "msg-count-report-2"

	e.enqueueText(id1, e.phoneA)
	e.enqueueText(id2, e.phoneB)

	// Populate the Pending total cache (second call is a cache hit).
	require.Equal(t, int64(2), e.countByState(ProcessingStatePending))
	require.Equal(t, int64(2), e.countByState(ProcessingStatePending))

	// Device reports the first message as Sent.
	res := e.report(id1, ProcessingStateSent, e.phoneA)
	require.True(t, res.Accepted)

	// The cached Pending total (2) must not be returned: one message left
	// Pending. The Sent total must already count the reported message.
	require.Equal(t, int64(1), e.countByState(ProcessingStatePending),
		"Pending total must be refreshed after a state report")
	require.Equal(t, int64(1), e.countByState(ProcessingStateSent))
	require.Equal(t, int64(0), e.countByState(ProcessingStateProcessed))
}

// ---------------------------------------------------------------------------
// Scenario 5: cache backend failure degrades to the database for both single
// reads and list totals instead of returning an error.
// ---------------------------------------------------------------------------

func TestCacheUnavailable_DegradesToDatabase(t *testing.T) {
	t.Parallel()

	e := newCancelEnv(t, failingCache{})
	const id = "msg-cache-down-01"
	e.enqueueText(id, e.phoneA)

	// Single-message read works despite every cache operation failing.
	got, err := e.svc.GetState(e.userID, id)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, id, got.ID)
	require.Equal(t, ProcessingStatePending, got.State)

	// List + total work through the count-cache degradation path.
	states, total, err := e.svc.SelectStates(
		e.userID,
		*new(SelectFilter),
		SelectOptions{Limit: 50, WithRecipients: true, WithStates: true},
	)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, states, 1)
	require.Equal(t, id, states[0].ID)

	// A cancel also succeeds and its subsequent reads hit the database.
	cancelled, err := e.svc.CancelMessage(e.userID, id)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, cancelled.State)

	got, err = e.svc.GetState(e.userID, id)
	require.NoError(t, err)
	require.Equal(t, ProcessingStateCancelling, got.State)

	_, total, err = e.svc.SelectStates(
		e.userID,
		*new(SelectFilter).WithState(ProcessingStateCancelling),
		SelectOptions{Limit: 50},
	)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)

	// Missing message still reports not found (from the database), not a cache error.
	_, err = e.svc.GetState(e.userID, "msg-does-not-exist")
	require.ErrorIs(t, err, ErrMessageNotFound)
}

// ---------------------------------------------------------------------------
// Scenario 6: concurrent cancel vs. device report for the same message.
// The invariant: a cancellation that commits is never overwritten by a report;
// if the report commits first, the cancel loses with ErrMessageNotPending.
// ---------------------------------------------------------------------------

func TestCancelAndReport_ConcurrentNeverOverwritesCancellation(t *testing.T) {
	t.Parallel()

	e := newCancelEnv(t, nil)

	const iterations = 12
	for i := range iterations {
		id := fmt.Sprintf("msg-concurrent-%02d", i)
		e.enqueueText(id, e.phoneA)

		var wg sync.WaitGroup
		wg.Add(2)

		var cancelErr error
		var reportResult BatchItemResult

		go func() {
			defer wg.Done()
			_, cancelErr = e.svc.CancelMessage(e.userID, id)
		}()

		go func() {
			defer wg.Done()
			// Call the batch API directly here: the shared report helper uses
			// require, whose FailNow must run on the test goroutine.
			results := e.svc.ApplyStateBatch(&e.device, []MessageStateInput{{
				ID:    id,
				State: ProcessingStateSent,
				Recipients: []smsgateway.RecipientState{{
					PhoneNumber: e.phoneA,
					State:       smsgateway.ProcessingStateSent,
				}},
				States: map[string]time.Time{string(ProcessingStateSent): time.Now()},
			}})
			if len(results) == 1 {
				reportResult = results[0]
			}
		}()

		wg.Wait()

		finalState := e.dbState(id)

		switch {
		case cancelErr == nil:
			// Cancel linearized first (or the conditional report lost the race):
			// the row must be Cancelling and the Sent report must not be accepted.
			require.Equal(t, ProcessingStateCancelling, finalState,
				"iteration %d: successful cancel must leave Cancelling, got %s", i, finalState)
			require.False(t, reportResult.Accepted,
				"iteration %d: Sent report must be rejected after cancel, got %+v", i, reportResult)
			require.NotEqual(t, BatchRejectInternal, reportResult.Code,
				"iteration %d: report failure should be a lock/contention rejection, got %+v", i, reportResult)

			// The device confirmation still converges the message.
			confirm := e.report(id, ProcessingStateCancelled, e.phoneA)
			require.True(t, confirm.Accepted, "iteration %d confirm: %+v", i, confirm)
			require.Equal(t, ProcessingStateCancelled, e.dbState(id))

		case errors.Is(cancelErr, ErrMessageNotPending):
			// The report (or another transition) moved the row out of Pending
			// before the conditional cancel: cancel correctly loses.
			require.Equal(t, ProcessingStateSent, finalState,
				"iteration %d: when cancel loses, report state must persist, got %s", i, finalState)
			require.True(t, reportResult.Accepted,
				"iteration %d: winning report must be accepted: %+v", i, reportResult)

		default:
			t.Fatalf("iteration %d: unexpected cancel error: %v", i, cancelErr)
		}
	}
}

// ---------------------------------------------------------------------------
// Pure state-machine table tests.
// ---------------------------------------------------------------------------

func TestResolveReportedState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		current      ProcessingState
		reported     ProcessingState
		wantNext     ProcessingState
		wantAccepted bool
		wantCode     string
	}{
		// Legacy "device took the message" signal normalizes to Processed.
		{name: "pending report normalizes to processed", current: ProcessingStatePending, reported: ProcessingStatePending, wantNext: ProcessingStateProcessed, wantAccepted: true},
		{name: "pending to sent", current: ProcessingStatePending, reported: ProcessingStateSent, wantNext: ProcessingStateSent, wantAccepted: true},
		{name: "processed to delivered", current: ProcessingStateProcessed, reported: ProcessingStateDelivered, wantNext: ProcessingStateDelivered, wantAccepted: true},
		{name: "sent to failed correction", current: ProcessingStateSent, reported: ProcessingStateFailed, wantNext: ProcessingStateFailed, wantAccepted: true},

		// Cancelling protects against delivery results.
		{name: "cancelling rejects processed", current: ProcessingStateCancelling, reported: ProcessingStateProcessed, wantNext: ProcessingStateCancelling, wantAccepted: false, wantCode: BatchRejectCancellationLocked},
		{name: "cancelling rejects sent", current: ProcessingStateCancelling, reported: ProcessingStateSent, wantNext: ProcessingStateCancelling, wantAccepted: false, wantCode: BatchRejectCancellationLocked},
		{name: "cancelling rejects delivered", current: ProcessingStateCancelling, reported: ProcessingStateDelivered, wantNext: ProcessingStateCancelling, wantAccepted: false, wantCode: BatchRejectCancellationLocked},
		{name: "cancelling rejects failed", current: ProcessingStateCancelling, reported: ProcessingStateFailed, wantNext: ProcessingStateCancelling, wantAccepted: false, wantCode: BatchRejectCancellationLocked},
		{name: "cancelling accepts cancelled confirmation", current: ProcessingStateCancelling, reported: ProcessingStateCancelled, wantNext: ProcessingStateCancelled, wantAccepted: true},
		{name: "cancelling accepts cancelling echo", current: ProcessingStateCancelling, reported: ProcessingStateCancelling, wantNext: ProcessingStateCancelling, wantAccepted: true},

		// Cancelled is terminal against delivery results.
		{name: "cancelled rejects sent", current: ProcessingStateCancelled, reported: ProcessingStateSent, wantNext: ProcessingStateCancelled, wantAccepted: false, wantCode: BatchRejectCancellationLocked},
		{name: "cancelled rejects delivered", current: ProcessingStateCancelled, reported: ProcessingStateDelivered, wantNext: ProcessingStateCancelled, wantAccepted: false, wantCode: BatchRejectCancellationLocked},
		{name: "cancelled accepts idempotent cancelled", current: ProcessingStateCancelled, reported: ProcessingStateCancelled, wantNext: ProcessingStateCancelled, wantAccepted: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			next, accepted, code, _ := resolveReportedState(tt.current, tt.reported)
			require.Equal(t, tt.wantNext, next)
			require.Equal(t, tt.wantAccepted, accepted)
			if tt.wantCode != "" {
				require.Equal(t, tt.wantCode, code)
			}
		})
	}
}

func TestIsCancellationState(t *testing.T) {
	t.Parallel()

	require.True(t, isCancellationState(ProcessingStateCancelling))
	require.True(t, isCancellationState(ProcessingStateCancelled))
	require.False(t, isCancellationState(ProcessingStatePending))
	require.False(t, isCancellationState(ProcessingStateSent))
}
