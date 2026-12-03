package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// replayClaimTTL bounds how long a replay claim may be held before another
// request can take it over. This only recovers claims left behind by a
// crashed handler; a live replay finishes well within this window.
const replayClaimTTL = 30 * time.Second

// replay godoc
// @Summary      Replay a failed event
// @Description  Requeues the failed child deliveries for a failed event. Successful deliveries are untouched. Preserves attempt history across replay cycles.
// @Tags         events
// @Produce      json
// @Security     ApiKeyAuth
// @Param        id  path  string  true  "Event ID (MongoDB ObjectID hex)"
// @Success      202  {object}  map[string]interface{}
// @Failure      400  {object}  map[string]string
// @Failure      401  {object}  map[string]string
// @Failure      409  {object}  map[string]string
// @Failure      500  {object}  map[string]string
// @Failure      503  {object}  map[string]string
// @Router       /v1/events/{id}/replay [post]
func (h *EventsHandler) replay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeEventJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": "method not allowed",
		})
		return
	}

	tid, ok := tenant.FromContext(r.Context())
	if !ok {
		writeEventJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "tenant context missing",
		})
		return
	}

	const suffix = "/replay"
	path := strings.TrimPrefix(r.URL.Path, "/v1/events/")
	if !strings.HasSuffix(path, suffix) {
		http.NotFound(w, r)
		return
	}

	id := strings.TrimSuffix(path, suffix)
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}

	objectID, err := bson.ObjectIDFromHex(id)
	if err != nil {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid event ID",
		})
		return
	}

	if h.deliveries == nil || h.aggregator == nil {
		writeEventJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "webhook delivery is disabled",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	now := time.Now().UTC()
	claimToken := bson.NewObjectID().Hex()

	// Step 1: atomically claim the replay operation.
	//
	// The tenant filter prevents another tenant from claiming this event.
	// The claim is fenced by a unique token so that only its owner can
	// release it or commit the replay cycle. A claim held by another
	// in-flight request is rejected; only a claim older than the TTL
	// (left behind by a crashed handler) may be taken over. A legacy
	// in-flight flag with no claim timestamp is stale by definition and
	// is adopted, so old state cannot block replay forever.
	//
	// Crucially, the replay cycle counter is NOT incremented here. A
	// request that fails or is rejected must not consume a replay round.
	// It is committed in Step 3 only after the deliveries were requeued.
	var parent bson.M
	err = h.collection.FindOneAndUpdate(
		ctx,
		bson.M{
			"_id":             objectID,
			"tenant_id":       string(tid),
			"delivery_status": lifecycle.StatusFailed,
			"$or": bson.A{
				bson.M{"replay_in_flight": bson.M{"$exists": false}},
				bson.M{"replay_in_flight": false},
				// A claim older than the TTL belongs to a crashed holder.
				bson.M{"replay_in_flight": true, "replay_claimed_at": bson.M{
					"$lte": now.Add(-replayClaimTTL),
				}},
				// A legacy in-flight flag with no timestamp is stale too.
				bson.M{"replay_in_flight": true, "replay_claimed_at": bson.M{
					"$exists": false,
				}},
			},
		},
		bson.M{
			"$set": bson.M{
				"replay_in_flight":  true,
				"replay_claimed_at": now,
				"replay_token":      claimToken,
			},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&parent)

	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			writeEventJSON(w, http.StatusConflict, map[string]any{
				"error": "event not found, delivery status is not failed, or replay already in progress",
			})
			return
		}

		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "failed to claim replay",
		})
		return
	}

	claimHeld := true
	// releaseClaim clears this request's claim if it still owns it. It is
	// a no-op once the claim was committed (Step 4) or taken over by a
	// newer request after this one stalled past the TTL.
	releaseClaim := func() {
		if !claimHeld {
			return
		}
		claimHeld = false

		releaseCtx, releaseCancel := context.WithTimeout(
			context.Background(),
			3*time.Second,
		)
		defer releaseCancel()

		_, _ = h.collection.UpdateOne(
			releaseCtx,
			bson.M{
				"_id":              objectID,
				"tenant_id":        string(tid),
				"replay_token":     claimToken,
				"replay_in_flight": true,
			},
			bson.M{
				"$unset": bson.M{
					"replay_in_flight":  "",
					"replay_claimed_at": "",
					"replay_token":      "",
				},
			},
		)
	}
	// On every early return below the claim is released, so a failed
	// replay leaves the event eligible for another attempt instead of
	// staying permanently marked as in progress.
	defer releaseClaim()

	currentCycle := 0
	switch v := parent["replay_count"].(type) {
	case int32:
		currentCycle = int(v)
	case int64:
		currentCycle = int(v)
	case int:
		currentCycle = v
	}
	nextCycle := currentCycle + 1

	// Step 2: requeue failed deliveries belonging to this tenant only.
	// Successful deliveries are deliberately left untouched.
	result, err := h.deliveries.UpdateMany(
		ctx,
		bson.M{
			"event_id":  objectID,
			"tenant_id": string(tid),
			"status":    "failed",
		},
		bson.M{
			"$set": bson.M{
				"status":       "pending",
				"attempts":     0,
				"replay_cycle": nextCycle,
				"updated_at":   now,
			},
			"$unset": bson.M{
				"failed_at":       "",
				"delivered_at":    "",
				"last_error":      "",
				"lease_until":     "",
				"lease_token":     "",
				"next_attempt_at": "",
			},
		},
	)
	if err != nil {
		// A partial requeue may have moved some children to pending. Recompute
		// the parent from its children so the event does not remain stuck in
		// `failed` while its children are awaiting delivery; it stays
		// replayable either way.
		_ = h.aggregator.AggregateEvent(ctx, tid, objectID)
		releaseClaim()
		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "failed to requeue deliveries",
		})
		return
	}

	if result.MatchedCount == 0 {
		_ = h.aggregator.AggregateEvent(ctx, tid, objectID)
		releaseClaim()
		writeEventJSON(w, http.StatusConflict, map[string]any{
			"error": "event has no failed deliveries to replay",
		})
		return
	}

	// Step 3: commit the replay cycle. The token fence guarantees that a
	// newer request which took over a stale claim cannot be overwritten
	// by this older holder. If the claim was lost, the requeue above is
	// still idempotent and the newer holder will perform its own.
	commit, commitErr := h.collection.UpdateOne(
		ctx,
		bson.M{
			"_id":              objectID,
			"tenant_id":        string(tid),
			"replay_token":     claimToken,
			"replay_in_flight": true,
		},
		bson.M{
			"$set": bson.M{
				"replay_count":     nextCycle,
				"last_replayed_at": now,
			},
			"$unset": bson.M{
				"replay_in_flight":  "",
				"replay_claimed_at": "",
				"replay_token":      "",
			},
		},
	)
	if commitErr != nil {
		_ = h.aggregator.AggregateEvent(ctx, tid, objectID)
		releaseClaim()
		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "failed to commit replay",
		})
		return
	}
	if commit.MatchedCount == 0 {
		// The claim was taken over by a newer request past the TTL; that
		// request owns the authoritative cycle counter. Do not report
		// success for this one, and do not release the newer claim.
		claimHeld = false
		_ = h.aggregator.AggregateEvent(ctx, tid, objectID)
		writeEventJSON(w, http.StatusConflict, map[string]any{
			"error": "replay superseded by a newer request",
		})
		return
	}
	claimHeld = false

	// Step 4: recompute parent state from child deliveries so the event
	// re-enters a pending/processing state. The reconciler repairs state
	// if aggregation fails.
	_ = h.aggregator.AggregateEvent(ctx, tid, objectID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)

	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":              "replay_queued",
		"event_id":            objectID.Hex(),
		"idempotency_key":     parent["idempotency_key"],
		"deliveries_requeued": result.ModifiedCount,
	})
}
