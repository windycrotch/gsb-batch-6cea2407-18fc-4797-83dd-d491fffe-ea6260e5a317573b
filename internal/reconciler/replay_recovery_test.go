package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestReconcileRepairsFailedParentWithPendingChildren reproduces the
// replay-crash window and proves the reconciler converges the parent.
//
// A replay requeued the failed children but died before recomputing the
// parent, so delivery_status is still failed while children are pending.
// One reconcile pass must repair the parent back to a non-terminal state
// using the authoritative aggregator.
func TestReconcileRepairsFailedParentWithPendingChildren(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_reconciler_replay_recovery")
	ctx := context.Background()

	events := db.Collection("events")
	deliveries := db.Collection("deliveries")

	now := time.Now().UTC()
	oldEnough := now.Add(-10 * time.Minute)

	eventID := bson.NewObjectID()
	if _, err := events.InsertOne(ctx, bson.M{
		"_id":                   eventID,
		"tenant_id":             reconcilerTestTenant,
		"source":                "test",
		"event_type":            "test.created",
		"received_at":           oldEnough,
		"delivery_status":       "failed",
		"fanout_status":         "completed",
		"fanout_expected_count": 2,
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	// One child still pending (replayed), matching the crash window.
	if _, err := deliveries.InsertOne(ctx, bson.M{
		"_id":          bson.NewObjectID(),
		"tenant_id":    reconcilerTestTenant,
		"event_id":     eventID,
		"endpoint_id":  bson.NewObjectID(),
		"status":       "pending",
		"attempts":     0,
		"max_attempts": 3,
		"created_at":   oldEnough,
		"updated_at":   oldEnough,
	}); err != nil {
		t.Fatalf("insert pending child: %v", err)
	}

	aggregator := lifecycle.NewAggregator(events, deliveries)
	rec := New(NewStore(db), &noopFanouter{}, aggregator, Config{
		Interval:        60 * time.Second,
		OrphanThreshold: 5 * time.Minute,
	}, newSilentLogger())

	rec.reconcile(ctx)

	var parent bson.M
	if err := events.FindOne(ctx, bson.M{"_id": eventID}).Decode(&parent); err != nil {
		t.Fatalf("read parent: %v", err)
	}
	status, _ := parent["delivery_status"].(string)
	if status != lifecycle.StatusPending && status != lifecycle.StatusProcessing {
		t.Errorf("parent status = %q; want pending or processing after repair", status)
	}
}
