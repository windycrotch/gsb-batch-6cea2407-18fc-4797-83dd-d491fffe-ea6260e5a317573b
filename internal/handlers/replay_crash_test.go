package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// replayCount reads the parent's replay_count as an int.
func replayCount(t *testing.T, f *replayFixture) int {
	t.Helper()

	var parent bson.M
	if err := f.events.FindOne(
		context.Background(), bson.M{"_id": f.eventID},
	).Decode(&parent); err != nil {
		t.Fatalf("read parent: %v", err)
	}

	switch v := parent["replay_count"].(type) {
	case int32:
		return int(v)
	case int64:
		return int(v)
	case int:
		return v
	case nil:
		return 0
	}
	t.Fatalf("replay_count has unexpected type %T", parent["replay_count"])
	return 0
}

// TestReplayRejectedClaimDoesNotIncrementReplayCount verifies that a
// replay rejected because another request holds a fresh claim does not
// accumulate a replay round. Only a successful replay may advance the
// cycle counter, otherwise repeated rejected requests would keep pushing
// attempt history into ever-higher replay cycles.
func TestReplayRejectedClaimDoesNotIncrementReplayCount(t *testing.T) {
	f := newReplayFixture(t, "relay_replay_reject_cycle", 1, 1)
	ctx := context.Background()

	if _, err := f.events.UpdateOne(
		ctx,
		bson.M{"_id": f.eventID},
		bson.M{"$set": bson.M{
			"replay_in_flight":  true,
			"replay_claimed_at": time.Now().UTC().Add(-5 * time.Second),
		}},
	); err != nil {
		t.Fatalf("seed fresh claim: %v", err)
	}

	// Several sequential rejected requests must leave the counter alone.
	for i := 0; i < 3; i++ {
		rec := f.serveReplay(t)
		if rec.Code != http.StatusConflict {
			t.Fatalf("request %d: expected 409, got %d: %s", i, rec.Code, rec.Body.String())
		}
	}

	if got := replayCount(t, f); got != 0 {
		t.Errorf("replay_count = %d; want 0 (rejected requests must not consume a cycle)", got)
	}
}

// TestReplayNoFailedDeliveriesReleasesClaimAndPreservesCycle verifies that
// a replay which finds nothing to requeue does not strand the event in an
// "in progress" state and does not advance the replay cycle. It also
// confirms the parent is recomputed from its children rather than left
// inconsistent.
func TestReplayNoFailedDeliveriesReleasesClaimAndPreservesCycle(t *testing.T) {
	f := newReplayFixture(t, "relay_replay_release_on_noop", 1, 0)
	ctx := context.Background()

	// Force the parent into failed even though its only child is delivered.
	// Replay claims it, finds no failed children, and must release the claim.
	if _, err := f.events.UpdateOne(
		ctx,
		bson.M{"_id": f.eventID},
		bson.M{"$set": bson.M{"delivery_status": lifecycle.StatusFailed}},
	); err != nil {
		t.Fatalf("force parent failed: %v", err)
	}

	rec := f.serveReplay(t)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for no failed deliveries, got %d", rec.Code)
	}

	var parent bson.M
	if err := f.events.FindOne(
		ctx, bson.M{"_id": f.eventID},
	).Decode(&parent); err != nil {
		t.Fatalf("read parent: %v", err)
	}
	if _, present := parent["replay_in_flight"]; present {
		t.Errorf("replay_in_flight must be released after a no-op replay")
	}
	if got := replayCount(t, f); got != 0 {
		t.Errorf("replay_count = %d; want 0 (no cycle consumed)", got)
	}
	// Parent is recomputed from children, so it must now be delivered.
	if got, _ := parent["delivery_status"].(string); got != lifecycle.StatusDelivered {
		t.Errorf("parent status = %q; want delivered (recomputed from children)", got)
	}
}

// TestReplayStaleClaimRecoversAfter30Seconds simulates a replay handler
// that crashed after claiming but before releasing the claim. A next
// request within 30 seconds is rejected (claim still fresh); after 30
// seconds, the stale claim is recovered and the next request wins.
func TestReplayStaleClaimRecoversAfter30Seconds(t *testing.T) {
	f := newReplayFixture(t, "relay_replay_stale_claim", 1, 1)
	ctx := context.Background()

	if _, err := f.events.UpdateOne(
		ctx,
		bson.M{"_id": f.eventID},
		bson.M{"$set": bson.M{
			"replay_in_flight":  true,
			"replay_claimed_at": time.Now().UTC().Add(-31 * time.Second),
		}},
	); err != nil {
		t.Fatalf("seed stale claim: %v", err)
	}

	rec := f.serveReplay(t)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 (stale claim recovered), got %d: %s", rec.Code, rec.Body.String())
	}

	var parent bson.M
	if err := f.events.FindOne(ctx, bson.M{"_id": f.eventID}).Decode(&parent); err != nil {
		t.Fatalf("read parent: %v", err)
	}
	for _, field := range []string{"replay_in_flight", "replay_claimed_at", "replay_token"} {
		if _, present := parent[field]; present {
			t.Errorf("%s should be released, got %v", field, parent[field])
		}
	}
	if got := replayCount(t, f); got != 1 {
		t.Errorf("replay_count = %d; want 1 (exactly one committed cycle)", got)
	}
}

// TestReplayFreshClaimRejectsSecondRequest confirms that while a replay
// claim is active (fresh, less than 30s old), a second request gets 409.
func TestReplayFreshClaimRejectsSecondRequest(t *testing.T) {
	f := newReplayFixture(t, "relay_replay_fresh_claim", 1, 1)
	ctx := context.Background()

	if _, err := f.events.UpdateOne(
		ctx,
		bson.M{"_id": f.eventID},
		bson.M{"$set": bson.M{
			"replay_in_flight":  true,
			"replay_claimed_at": time.Now().UTC().Add(-5 * time.Second),
		}},
	); err != nil {
		t.Fatalf("seed fresh claim: %v", err)
	}

	rec := f.serveReplay(t)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}

	var parent bson.M
	if err := f.events.FindOne(ctx, bson.M{"_id": f.eventID}).Decode(&parent); err != nil {
		t.Fatalf("read parent: %v", err)
	}
	if got, _ := parent["delivery_status"].(string); got != lifecycle.StatusFailed {
		t.Errorf("status = %q; want failed (unchanged)", got)
	}
}

// TestReplayStaleTakeoverDoesNotDoubleCountCycle proves the token fence on
// the replay commit. An older handler that stalled past the claim TTL is
// superseded by a newer request. Only the newer request commits the cycle,
// so replay_count advances by exactly one even though two requests both
// ran through the requeue step.
func TestReplayStaleTakeoverDoesNotDoubleCountCycle(t *testing.T) {
	f := newReplayFixture(t, "relay_replay_takeover_cycle", 1, 1)
	ctx := context.Background()

	// Seed a claim owned by an "older" request that has already stalled past
	// the TTL. Its token is stale and its timestamp is old enough to be
	// taken over.
	staleAt := time.Now().UTC().Add(-2 * replayClaimTTL)
	if _, err := f.events.UpdateOne(
		ctx,
		bson.M{"_id": f.eventID},
		bson.M{"$set": bson.M{
			"replay_in_flight":  true,
			"replay_claimed_at": staleAt,
			"replay_token":      "stale-token",
		}},
	); err != nil {
		t.Fatalf("seed stale claim: %v", err)
	}

	rec := f.serveReplay(t)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for takeover, got %d: %s", rec.Code, rec.Body.String())
	}

	if got := replayCount(t, f); got != 1 {
		t.Errorf("replay_count = %d; want 1 (stale takeover commits exactly one cycle)", got)
	}
}

// TestReplayClaimOwnedByOtherTenantNotReleased ensures releaseClaim never
// clears a claim belonging to a different tenant. The claim token alone is
// not trustworthy across tenants; the tenant filter must also hold.
func TestReplayClaimOwnedByOtherTenantNotReleased(t *testing.T) {
	f := newReplayFixture(t, "relay_replay_foreign_claim_release", 1, 0)
	ctx := context.Background()

	// Reassign to a foreign tenant so the authenticated replay is rejected.
	if _, err := f.events.UpdateOne(
		ctx,
		bson.M{"_id": f.eventID},
		bson.M{"$set": bson.M{
			"tenant_id":         "tenant_foreign",
			"delivery_status":   lifecycle.StatusFailed,
			"replay_in_flight":  true,
			"replay_claimed_at": time.Now().UTC().Add(-2 * replayClaimTTL),
			"replay_token":      "foreign-token",
		}},
	); err != nil {
		t.Fatalf("seed foreign claim: %v", err)
	}

	rec := f.serveReplay(t)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for foreign event, got %d", rec.Code)
	}

	var event bson.M
	if err := f.events.FindOne(ctx, bson.M{"_id": f.eventID}).Decode(&event); err != nil {
		t.Fatalf("read foreign event: %v", err)
	}
	if event["replay_token"] != "foreign-token" {
		t.Errorf("foreign replay_token = %v; want unchanged foreign-token", event["replay_token"])
	}
	if got, _ := event["replay_count"].(int32); got != 0 {
		t.Errorf("foreign replay_count = %v; want 0", event["replay_count"])
	}
}
