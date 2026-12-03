package reconciler

import (
	"context"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const reconcilerTestTenant = "reconciler-test-tenant"

// newReconcilerTestDB connects to the test MongoDB and returns a fresh
// database scoped to the caller. Skipped when MONGODB_TEST_URI is unset.
func newReconcilerTestDB(t *testing.T, dbName string) *mongo.Database {
	t.Helper()

	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		t.Skip("MONGODB_TEST_URI not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(ctx)
		t.Fatalf("ping mongo: %v", err)
	}

	db := client.Database(dbName)

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()
		_ = db.Drop(cleanupCtx)
		_ = client.Disconnect(cleanupCtx)
	})

	return db
}

func TestFindOrphanedEvents(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_orphan_test")
	ctx := context.Background()

	oldTime := time.Now().UTC().Add(-10 * time.Minute)
	eventsCol := db.Collection("events")

	// Genuinely orphaned: old received_at, no deliveries, no fanout metadata.
	eventID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":         eventID,
		"tenant_id":   reconcilerTestTenant,
		"source":      "test",
		"event_type":  "user.created",
		"received_at": oldTime,
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}

	// Has fanout_status — should NOT be treated as orphan (handled by
	// FindIncompleteFanout or already terminal).
	fannedOutID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":                   fannedOutID,
		"tenant_id":             reconcilerTestTenant,
		"source":                "test",
		"event_type":            "user.created",
		"received_at":           oldTime,
		"fanout_status":         "completed",
		"fanout_expected_count": 0,
	}); err != nil {
		t.Fatalf("insert no-destination event: %v", err)
	}

	// Has a delivery — should not be orphaned.
	normalEventID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":         normalEventID,
		"tenant_id":   reconcilerTestTenant,
		"source":      "test",
		"event_type":  "user.created",
		"received_at": oldTime,
	}); err != nil {
		t.Fatalf("insert normal event: %v", err)
	}
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"tenant_id": reconcilerTestTenant,
		"event_id":  normalEventID,
		"status":    "pending",
	}); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}

	// Recent event — should not be orphaned (below threshold).
	recentEventID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":         recentEventID,
		"tenant_id":   reconcilerTestTenant,
		"source":      "test",
		"event_type":  "user.created",
		"received_at": time.Now().UTC().Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("insert recent event: %v", err)
	}

	store := NewStore(db)
	threshold := time.Now().UTC().Add(-5 * time.Minute)

	orphaned, err := store.FindOrphanedEvents(ctx, threshold)
	if err != nil {
		t.Fatalf("find orphaned: %v", err)
	}
	if len(orphaned) != 1 {
		t.Fatalf("expected 1 orphaned event, got %d", len(orphaned))
	}
	if orphaned[0].ID != eventID {
		t.Errorf("expected ID %s, got %s", eventID.Hex(), orphaned[0].ID.Hex())
	}
}

func TestFindIncompleteFanoutIncompleteStatus(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_fanout_incomplete")
	ctx := context.Background()

	eventsCol := db.Collection("events")

	// fanout_status: "incomplete" — should be returned regardless of age.
	incompleteID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":                   incompleteID,
		"tenant_id":             reconcilerTestTenant,
		"source":                "test",
		"event_type":            "user.created",
		"received_at":           time.Now().UTC(),
		"fanout_status":         "incomplete",
		"fanout_expected_count": 3,
	}); err != nil {
		t.Fatalf("insert incomplete event: %v", err)
	}

	// fanout_status: "completed" — should NOT be returned.
	completedID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":                   completedID,
		"tenant_id":             reconcilerTestTenant,
		"source":                "test",
		"event_type":            "user.created",
		"received_at":           time.Now().UTC().Add(-1 * time.Hour),
		"fanout_status":         "completed",
		"fanout_expected_count": 0,
	}); err != nil {
		t.Fatalf("insert completed event: %v", err)
	}

	store := NewStore(db)
	threshold := time.Now().UTC().Add(-5 * time.Minute)

	recovered, err := store.FindIncompleteFanout(ctx, threshold)
	if err != nil {
		t.Fatalf("FindIncompleteFanout: %v", err)
	}
	if len(recovered) != 1 {
		t.Fatalf("expected 1 incomplete event, got %d", len(recovered))
	}
	if recovered[0].ID != incompleteID {
		t.Errorf("expected ID %s, got %s", incompleteID.Hex(), recovered[0].ID.Hex())
	}
}

func TestFindIncompleteFanoutInProgressOldEnough(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_fanout_inprogress")
	ctx := context.Background()

	eventsCol := db.Collection("events")
	oldTime := time.Now().UTC().Add(-10 * time.Minute)

	// in_progress and old — should be returned (ingestion crashed mid-fanout).
	staleID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":           staleID,
		"tenant_id":     reconcilerTestTenant,
		"source":        "test",
		"event_type":    "user.created",
		"received_at":   oldTime,
		"fanout_status": "in_progress",
	}); err != nil {
		t.Fatalf("insert stale event: %v", err)
	}

	// in_progress and recent — should NOT be returned (still running).
	activeID := bson.NewObjectID()
	if _, err := eventsCol.InsertOne(ctx, bson.M{
		"_id":           activeID,
		"tenant_id":     reconcilerTestTenant,
		"source":        "test",
		"event_type":    "user.created",
		"received_at":   time.Now().UTC().Add(-30 * time.Second),
		"fanout_status": "in_progress",
	}); err != nil {
		t.Fatalf("insert active event: %v", err)
	}

	store := NewStore(db)
	threshold := time.Now().UTC().Add(-5 * time.Minute)

	recovered, err := store.FindIncompleteFanout(ctx, threshold)
	if err != nil {
		t.Fatalf("FindIncompleteFanout: %v", err)
	}
	if len(recovered) != 1 {
		t.Fatalf("expected 1 stale in-progress event, got %d", len(recovered))
	}
	if recovered[0].ID != staleID {
		t.Errorf("expected ID %s, got %s", staleID.Hex(), recovered[0].ID.Hex())
	}
}

func TestResetExpiredLeases(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_reset_test")
	ctx := context.Background()

	now := time.Now().UTC()
	deliveryID := bson.NewObjectID()

	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":         deliveryID,
		"tenant_id":   reconcilerTestTenant,
		"event_id":    bson.NewObjectID(),
		"endpoint_id": bson.NewObjectID(),
		"status":      "processing",
		"lease_until": now.Add(-1 * time.Minute),
		"lease_token": "old-token",
		"attempts":    1,
		"updated_at":  now.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}

	store := NewStore(db)
	modified, err := store.ResetExpiredLeases(ctx, now)
	if err != nil {
		t.Fatalf("ResetExpiredLeases: %v", err)
	}
	if modified != 1 {
		t.Fatalf("expected 1 modified, got %d", modified)
	}

	var got bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": deliveryID}).
		Decode(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got["status"] != "pending" {
		t.Errorf("status = %v, want pending", got["status"])
	}
	if _, present := got["lease_token"]; present {
		t.Errorf("lease_token should be unset, got %v", got["lease_token"])
	}
	if _, present := got["lease_until"]; present {
		t.Errorf("lease_until should be unset, got %v", got["lease_until"])
	}
}

func TestResetExpiredLeasesSkipsActiveLease(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_active_lease_test")
	ctx := context.Background()

	now := time.Now().UTC()
	deliveryID := bson.NewObjectID()

	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":         deliveryID,
		"tenant_id":   reconcilerTestTenant,
		"status":      "processing",
		"lease_until": now.Add(30 * time.Second),
		"lease_token": "fresh-token",
		"updated_at":  now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}

	store := NewStore(db)
	modified, err := store.ResetExpiredLeases(ctx, now)
	if err != nil {
		t.Fatalf("ResetExpiredLeases: %v", err)
	}
	if modified != 0 {
		t.Fatalf("expected 0 modified, got %d", modified)
	}

	var got bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": deliveryID}).
		Decode(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got["status"] != "processing" {
		t.Errorf("status = %v, want processing", got["status"])
	}
	if got["lease_token"] != "fresh-token" {
		t.Errorf("lease_token = %v, want fresh-token", got["lease_token"])
	}
}

func TestResetExpiredLeasesSkipsNonProcessing(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_delivered_test")
	ctx := context.Background()

	now := time.Now().UTC()
	deliveryID := bson.NewObjectID()

	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":         deliveryID,
		"tenant_id":   reconcilerTestTenant,
		"status":      "delivered",
		"lease_until": now.Add(-1 * time.Minute),
		"lease_token": "stale-token",
		"updated_at":  now.Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}

	store := NewStore(db)
	modified, err := store.ResetExpiredLeases(ctx, now)
	if err != nil {
		t.Fatalf("ResetExpiredLeases: %v", err)
	}
	if modified != 0 {
		t.Fatalf("expected 0 modified, got %d", modified)
	}

	var got bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": deliveryID}).
		Decode(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got["status"] != "delivered" {
		t.Errorf("status = %v, want delivered", got["status"])
	}
}

func TestResetExpiredLeasesConcurrentReclaim(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_race_test")
	ctx := context.Background()

	now := time.Now().UTC()
	deliveryID := bson.NewObjectID()

	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":         deliveryID,
		"tenant_id":   reconcilerTestTenant,
		"status":      "processing",
		"lease_until": now.Add(-1 * time.Minute),
		"lease_token": "old-token",
		"updated_at":  now.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, err := db.Collection("deliveries").UpdateOne(
		ctx,
		bson.M{"_id": deliveryID},
		bson.M{"$set": bson.M{
			"lease_until": now.Add(30 * time.Second),
			"lease_token": "new-token",
		}},
	); err != nil {
		t.Fatalf("reclaim: %v", err)
	}

	store := NewStore(db)
	modified, err := store.ResetExpiredLeases(ctx, now)
	if err != nil {
		t.Fatalf("ResetExpiredLeases: %v", err)
	}
	if modified != 0 {
		t.Fatalf("expected 0 modified, got %d", modified)
	}

	var got bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": deliveryID}).
		Decode(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got["status"] != "processing" {
		t.Errorf("status = %v, want processing", got["status"])
	}
	if got["lease_token"] != "new-token" {
		t.Errorf("lease_token = %v, want new-token", got["lease_token"])
	}
}

func TestResetExpiredLeasesSkipsExhaustedDelivery(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_exhausted_reset")
	ctx := context.Background()

	now := time.Now().UTC()
	deliveryID := bson.NewObjectID()

	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          deliveryID,
		"tenant_id":    reconcilerTestTenant,
		"event_id":     bson.NewObjectID(),
		"endpoint_id":  bson.NewObjectID(),
		"status":       "processing",
		"lease_until":  now.Add(-1 * time.Minute),
		"lease_token":  "old-token",
		"attempts":     3,
		"max_attempts": 3,
		"updated_at":   now.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}

	store := NewStore(db)
	modified, err := store.ResetExpiredLeases(ctx, now)
	if err != nil {
		t.Fatalf("ResetExpiredLeases: %v", err)
	}
	if modified != 0 {
		t.Fatalf(
			"expected 0 modified (exhausted deliveries must not be requeued), got %d",
			modified,
		)
	}

	var got bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": deliveryID}).
		Decode(&got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got["status"] != "processing" {
		t.Errorf("status = %v; want processing (left for FailExhaustedLeases)", got["status"])
	}
}

func TestFailExhaustedLeasesTerminalizesAndSkipsLiveLease(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_fail_exhausted")
	ctx := context.Background()

	now := time.Now().UTC()
	eventID := bson.NewObjectID()

	expiredID := bson.NewObjectID()
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          expiredID,
		"tenant_id":    reconcilerTestTenant,
		"event_id":     eventID,
		"endpoint_id":  bson.NewObjectID(),
		"status":       "processing",
		"lease_until":  now.Add(-1 * time.Minute),
		"lease_token":  "expired-token",
		"attempts":     3,
		"max_attempts": 3,
	}); err != nil {
		t.Fatalf("insert expired delivery: %v", err)
	}

	liveID := bson.NewObjectID()
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          liveID,
		"tenant_id":    reconcilerTestTenant,
		"event_id":     eventID,
		"endpoint_id":  bson.NewObjectID(),
		"status":       "processing",
		"lease_until":  now.Add(time.Minute),
		"lease_token":  "live-token",
		"attempts":     3,
		"max_attempts": 3,
	}); err != nil {
		t.Fatalf("insert live delivery: %v", err)
	}

	// A delivery that still has retries left is not exhausted.
	retryableID := bson.NewObjectID()
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          retryableID,
		"tenant_id":    reconcilerTestTenant,
		"event_id":     eventID,
		"endpoint_id":  bson.NewObjectID(),
		"status":       "processing",
		"lease_until":  now.Add(-1 * time.Minute),
		"lease_token":  "expired-token",
		"attempts":     1,
		"max_attempts": 3,
	}); err != nil {
		t.Fatalf("insert retryable delivery: %v", err)
	}

	store := NewStore(db)
	affected, err := store.FailExhaustedLeases(ctx, now)
	if err != nil {
		t.Fatalf("FailExhaustedLeases: %v", err)
	}
	if len(affected) != 1 || affected[0].ID != eventID {
		t.Fatalf("affected = %+v; want exactly the parent event %s", affected, eventID.Hex())
	}

	var expired bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": expiredID}).
		Decode(&expired); err != nil {
		t.Fatalf("read expired: %v", err)
	}
	if expired["status"] != "failed" {
		t.Errorf("expired status = %v; want failed", expired["status"])
	}
	if _, present := expired["lease_token"]; present {
		t.Error("expired delivery lease_token should be cleared")
	}

	var live bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": liveID}).
		Decode(&live); err != nil {
		t.Fatalf("read live: %v", err)
	}
	if live["status"] != "processing" {
		t.Errorf("live status = %v; want processing (active lease untouched)", live["status"])
	}

	var retryable bson.M
	if err := db.Collection("deliveries").
		FindOne(ctx, bson.M{"_id": retryableID}).
		Decode(&retryable); err != nil {
		t.Fatalf("read retryable: %v", err)
	}
	if retryable["status"] != "processing" {
		t.Errorf("retryable status = %v; want processing (not exhausted)", retryable["status"])
	}
}

// TestFindStaleParentStatesDetectsFailedParentWithPendingChildren covers
// the replay crash window: the handler requeued failed children but died
// before recomputing the parent, leaving delivery_status=failed while
// children are pending. The reconciler must detect and repair it.
func TestFindStaleParentStatesDetectsFailedParentWithPendingChildren(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_failed_with_pending")
	ctx := context.Background()

	now := time.Now().UTC()
	oldEnough := now.Add(-10 * time.Minute)

	staleID := bson.NewObjectID()
	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id":                   staleID,
		"tenant_id":             reconcilerTestTenant,
		"source":                "test",
		"event_type":            "user.created",
		"received_at":           oldEnough,
		"delivery_status":       "failed",
		"fanout_status":         "completed",
		"fanout_expected_count": 2,
	}); err != nil {
		t.Fatalf("insert stale failed event: %v", err)
	}
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          bson.NewObjectID(),
		"tenant_id":    reconcilerTestTenant,
		"event_id":     staleID,
		"endpoint_id":  bson.NewObjectID(),
		"status":       "pending",
		"attempts":     0,
		"max_attempts": 3,
		"created_at":   oldEnough,
		"updated_at":   oldEnough,
	}); err != nil {
		t.Fatalf("insert pending child: %v", err)
	}

	// A parent in failed with an active replay claim is NOT stale: the
	// replay handler will recompute it before releasing the claim.
	claimedID := bson.NewObjectID()
	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id":                   claimedID,
		"tenant_id":             reconcilerTestTenant,
		"source":                "test",
		"event_type":            "user.created",
		"received_at":           oldEnough,
		"delivery_status":       "failed",
		"fanout_status":         "completed",
		"fanout_expected_count": 1,
		"replay_in_flight":      true,
		"replay_claimed_at":     now,
	}); err != nil {
		t.Fatalf("insert claimed failed event: %v", err)
	}
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          bson.NewObjectID(),
		"tenant_id":    reconcilerTestTenant,
		"event_id":     claimedID,
		"endpoint_id":  bson.NewObjectID(),
		"status":       "pending",
		"attempts":     0,
		"max_attempts": 3,
		"created_at":   oldEnough,
		"updated_at":   oldEnough,
	}); err != nil {
		t.Fatalf("insert pending child for claimed event: %v", err)
	}

	// A genuinely failed parent (all children failed) is NOT stale.
	failedID := bson.NewObjectID()
	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id":                   failedID,
		"tenant_id":             reconcilerTestTenant,
		"source":                "test",
		"event_type":            "user.created",
		"received_at":           oldEnough,
		"delivery_status":       "failed",
		"fanout_status":         "completed",
		"fanout_expected_count": 1,
	}); err != nil {
		t.Fatalf("insert consistent failed event: %v", err)
	}
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          bson.NewObjectID(),
		"tenant_id":    reconcilerTestTenant,
		"event_id":     failedID,
		"endpoint_id":  bson.NewObjectID(),
		"status":       "failed",
		"attempts":     3,
		"max_attempts": 3,
		"created_at":   oldEnough,
		"updated_at":   oldEnough,
	}); err != nil {
		t.Fatalf("insert failed child: %v", err)
	}

	store := NewStore(db)
	stale, err := store.FindStaleParentStates(ctx, now)
	if err != nil {
		t.Fatalf("FindStaleParentStates: %v", err)
	}

	if len(stale) != 1 {
		t.Fatalf("stale parents = %d; want 1 (only the unclaimed failed event with pending children)", len(stale))
	}
	if stale[0].ID != staleID {
		t.Errorf("stale parent = %s; want %s", stale[0].ID.Hex(), staleID.Hex())
	}
}

// TestResetExpiredLeasesDoesNotRewindReplayedPending asserts the central
// lease/replay non-interference invariant: a delivery that replay requeued
// (pending, attempts reset, replay_cycle bumped) must never be touched by
// lease recovery, and a delivered delivery must never be rewound.
//
// The test runs lease recovery concurrently with a simulated replay requeue
// and checks the outcome for every state class.
func TestResetExpiredLeasesDoesNotRewindReplayedPending(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_replay_interference")
	ctx := context.Background()

	now := time.Now().UTC()

	// Replay-requeued delivery: pending, attempts reset, new cycle, no lease.
	replayedID := bson.NewObjectID()
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          replayedID,
		"tenant_id":    reconcilerTestTenant,
		"event_id":     bson.NewObjectID(),
		"endpoint_id":  bson.NewObjectID(),
		"status":       "pending",
		"attempts":     0,
		"max_attempts": 3,
		"replay_cycle": 1,
		"updated_at":   now,
	}); err != nil {
		t.Fatalf("insert replayed pending: %v", err)
	}

	// Delivered delivery: must remain delivered no matter what.
	deliveredID := bson.NewObjectID()
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          deliveredID,
		"tenant_id":    reconcilerTestTenant,
		"event_id":     bson.NewObjectID(),
		"endpoint_id":  bson.NewObjectID(),
		"status":       "delivered",
		"attempts":     1,
		"max_attempts": 3,
		"delivered_at": now,
	}); err != nil {
		t.Fatalf("insert delivered: %v", err)
	}

	// Expired lease with retries left: the only record recovery may reset.
	expiredID := bson.NewObjectID()
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":          expiredID,
		"tenant_id":    reconcilerTestTenant,
		"event_id":     bson.NewObjectID(),
		"endpoint_id":  bson.NewObjectID(),
		"status":       "processing",
		"attempts":     1,
		"max_attempts": 3,
		"lease_until":  now.Add(-time.Minute),
		"lease_token":  "expired",
	}); err != nil {
		t.Fatalf("insert expired: %v", err)
	}

	store := NewStore(db)

	// Run lease recovery and a replay requeue (which rewrites the delivered
	// record only via a genuinely failed delivery — here we just re-apply
	// the replayed pending record's intended fields) concurrently.
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		if _, err := store.ResetExpiredLeases(ctx, now); err != nil {
			t.Errorf("ResetExpiredLeases: %v", err)
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		// Simulate a concurrent replay requeue touching only failed records;
		// it must not touch delivered or replayed-pending records.
		cursor, err := db.Collection("deliveries").UpdateMany(
			ctx,
			bson.M{"tenant_id": reconcilerTestTenant, "status": "failed"},
			bson.M{"$set": bson.M{"status": "pending", "attempts": 0, "replay_cycle": 2}},
		)
		if err != nil {
			t.Errorf("replay requeue: %v", err)
		}
		_ = cursor
	}()
	<-done
	<-done

	var replayed bson.M
	if err := db.Collection("deliveries").FindOne(ctx, bson.M{"_id": replayedID}).Decode(&replayed); err != nil {
		t.Fatalf("read replayed: %v", err)
	}
	if replayed["status"] != "pending" {
		t.Errorf("replayed delivery status = %v; want pending", replayed["status"])
	}
	if replayed["replay_cycle"] != int32(1) {
		t.Errorf("replayed delivery replay_cycle = %v; want 1 (unchanged by recovery)", replayed["replay_cycle"])
	}

	var delivered bson.M
	if err := db.Collection("deliveries").FindOne(ctx, bson.M{"_id": deliveredID}).Decode(&delivered); err != nil {
		t.Fatalf("read delivered: %v", err)
	}
	if delivered["status"] != "delivered" {
		t.Errorf("delivered status = %v; want delivered (never rewound)", delivered["status"])
	}

	var expired bson.M
	if err := db.Collection("deliveries").FindOne(ctx, bson.M{"_id": expiredID}).Decode(&expired); err != nil {
		t.Fatalf("read expired: %v", err)
	}
	if expired["status"] != "pending" {
		t.Errorf("expired status = %v; want pending (recovered)", expired["status"])
	}
	if _, present := expired["lease_token"]; present {
		t.Error("expired lease_token should be cleared on recovery")
	}
}
