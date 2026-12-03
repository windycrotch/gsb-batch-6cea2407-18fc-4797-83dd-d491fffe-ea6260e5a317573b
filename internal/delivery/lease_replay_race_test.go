package delivery

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// TestReplayRequeueWhileWorkerInFlightCannotBeOverwritten covers the
// lease/replay interleaving where replay requeues deliveries while an old
// worker still holds a lease and is mid-request.
//
// The stale worker's terminal write must be rejected by the lease-token
// fence: replay intentionally cleared the lease and reset the delivery to
// pending (a new replay cycle), so the in-flight result belongs to a
// superseded cycle and must not resurrect it.
func TestReplayRequeueWhileWorkerInFlightCannotBeOverwritten(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	arrived := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)

	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpoint(t, db.endpoints, server.URL, "", 2)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 2)

	worker := newIntegrationWorker(db, time.Second)

	done := make(chan error, 1)
	go func() { done <- worker.processOne(context.Background()) }()

	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never reached the receiver")
	}

	// Replay requeue: reset the delivery while the worker still owns a lease.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := db.deliveries.UpdateMany(
		ctx,
		bson.M{"event_id": eventID, "tenant_id": string(workerIntegrationTenant)},
		bson.M{
			"$set": bson.M{
				"status":       StatusPending,
				"attempts":     0,
				"replay_cycle": 1,
				"updated_at":   time.Now().UTC(),
			},
			"$unset": bson.M{
				"lease_until":     "",
				"lease_token":     "",
				"next_attempt_at": "",
				"delivered_at":    "",
				"failed_at":       "",
				"last_error":      "",
			},
		},
	)
	if err != nil {
		t.Fatalf("replay requeue: %v", err)
	}
	if res.ModifiedCount != 1 {
		t.Fatalf("replay requeue modified %d; want 1", res.ModifiedCount)
	}

	unblock()

	var errWait error
	select {
	case errWait = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never returned")
	}

	if errWait == nil || !strings.Contains(errWait.Error(), "no longer owned by this lease") {
		t.Fatalf("worker err = %v; want 'no longer owned by this lease'", errWait)
	}

	state := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if state.Status != StatusPending {
		t.Errorf("status = %q; want pending (replay requeue preserved, stale result rejected)", state.Status)
	}
	if state.ReplayCycle != 1 {
		t.Errorf("replay_cycle = %d; want 1", state.ReplayCycle)
	}
	if state.Attempts != 0 {
		t.Errorf("attempts = %d; want 0 (replay reset, stale write rejected)", state.Attempts)
	}
	if state.LeaseUntil != nil || state.LeaseToken != "" {
		t.Errorf("lease left behind: until=%v token=%q", state.LeaseUntil, state.LeaseToken)
	}
}

// TestRateLimitedDeferralDoesNotTripExhaustedSweep is a regression guard:
// a delivery deferred by the rate limiter must never have its attempt
// budget touched, so the exhausted sweep cannot terminalize it while it
// still has every attempt available.
func TestRateLimitedDeferralDoesNotTripExhaustedSweep(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	// max_attempts == 1 so that any erroneous attempt increment would
	// immediately make the delivery "exhausted".
	eventID := insertWorkerIntegrationEvent(t, db.events)
	endpointID := insertWorkerIntegrationEndpointWithRateLimit(
		t, db.endpoints, server.URL, "", 1, 1,
	)
	deliveryID := insertWorkerIntegrationDelivery(t, db.deliveries, eventID, endpointID, 1)

	worker := newIntegrationWorker(db, time.Second)
	worker.rateLimiter.allow(endpointID, 1) // drain the single token

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Each poll claims, is deferred, and releases. None may consume the
	// single attempt and thus none may trip the exhausted sweep.
	for i := 0; i < 3; i++ {
		err := worker.processOne(ctx)
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			t.Fatalf("poll %d: %v", i, err)
		}
	}

	state := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if state.Status != StatusPending {
		t.Errorf("status = %q; want pending (still claimable, not failed)", state.Status)
	}
	if state.Attempts != 0 {
		t.Errorf("attempts = %d; want 0", state.Attempts)
	}
	if state.FailedAt != nil {
		t.Errorf("failed_at = %v; want unset (deferral must not fail the delivery)", state.FailedAt)
	}
}
