package reconciler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Store handles the database operations required by the reconciler.
type Store struct {
	eventsCol     *mongo.Collection
	deliveriesCol *mongo.Collection
}

// NewStore creates a new reconciler store.
func NewStore(db *mongo.Database) *Store {
	return &Store{
		eventsCol:     db.Collection("events"),
		deliveriesCol: db.Collection("deliveries"),
	}
}

// validTenantFilter matches only non-empty, non-whitespace tenant IDs.
func validTenantFilter() bson.M {
	return bson.M{
		"$type":  "string",
		"$regex": "\\S",
	}
}

// EventRecord represents the minimal event data needed by the reconciler.
type EventRecord struct {
	ID        bson.ObjectID `bson:"_id"`
	TenantID  string        `bson:"tenant_id"`
	Source    string        `bson:"source"`
	EventType string        `bson:"event_type"`
}

// FindOrphanedEvents returns old events with no deliveries
// and no fan-out metadata recorded.
func (s *Store) FindOrphanedEvents(
	ctx context.Context,
	threshold time.Time,
) ([]EventRecord, error) {
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"received_at":   bson.M{"$lt": threshold},
			"fanout_status": bson.M{"$exists": false},
			"tenant_id":     validTenantFilter(),
		}}},
		bson.D{{Key: "$lookup", Value: bson.M{
			"from": "deliveries",
			"let": bson.M{
				"eventID":  "$_id",
				"tenantID": "$tenant_id",
			},
			"pipeline": mongo.Pipeline{
				bson.D{{Key: "$match", Value: bson.M{
					"$expr": bson.M{"$and": bson.A{
						bson.M{"$eq": bson.A{"$event_id", "$$eventID"}},
						bson.M{"$eq": bson.A{"$tenant_id", "$$tenantID"}},
					}},
				}}},
			},
			"as": "matching_deliveries",
		}}},
		bson.D{{Key: "$match", Value: bson.M{
			"matching_deliveries": bson.M{"$size": 0},
		}}},
		bson.D{{Key: "$project", Value: bson.M{
			"_id":        1,
			"source":     1,
			"event_type": 1,
			"tenant_id":  1,
		}}},
	}

	cursor, err := s.eventsCol.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate orphaned events: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			slog.Warn("failed to close orphaned events cursor", "error", err)
		}
	}()

	var events []EventRecord
	if err := cursor.All(ctx, &events); err != nil {
		return nil, fmt.Errorf("decode orphaned events: %w", err)
	}

	return events, nil
}

// FindIncompleteFanout returns events whose fan-out is incomplete:
//   - fanout_status == "incomplete"
//   - fanout_status == "in_progress" and received_at is older than threshold
func (s *Store) FindIncompleteFanout(
	ctx context.Context,
	threshold time.Time,
) ([]EventRecord, error) {
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"tenant_id": validTenantFilter(),
			"$or": bson.A{
				bson.M{"fanout_status": "incomplete"},
				bson.M{
					"fanout_status": "in_progress",
					"received_at":   bson.M{"$lt": threshold},
				},
			},
		}}},
		bson.D{{Key: "$project", Value: bson.M{
			"_id":        1,
			"source":     1,
			"event_type": 1,
			"tenant_id":  1,
		}}},
	}

	cursor, err := s.eventsCol.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate incomplete fanout events: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			slog.Warn("failed to close incomplete fanout events cursor", "error", err)
		}
	}()

	var events []EventRecord
	if err := cursor.All(ctx, &events); err != nil {
		return nil, fmt.Errorf("decode incomplete fanout events: %w", err)
	}

	return events, nil
}

// exhaustedExpr matches deliveries that have used up every attempt.
// A missing max_attempts is treated as unlimited so legacy documents are
// never failed by the sweep.
func exhaustedExpr() bson.M {
	return bson.M{"$gte": bson.A{
		"$attempts",
		bson.M{"$ifNull": bson.A{"$max_attempts", int32(1 << 30)}},
	}}
}

// attemptAvailableExpr matches deliveries that still have a retry budget.
func attemptAvailableExpr() bson.M {
	return bson.M{"$lt": bson.A{
		"$attempts",
		bson.M{"$ifNull": bson.A{"$max_attempts", int32(1 << 30)}},
	}}
}

// FailExhaustedLeases marks processing deliveries whose lease has expired
// and whose attempt budget is exhausted as permanently failed.
//
// This is the reconciler-side counterpart of the delivery worker's own
// exhausted-lease sweep. It must run before ResetExpiredLeases so an
// exhausted delivery is failed instead of being recycled to pending
// forever. The returned records identify the parent events whose derived
// state must be recomputed.
func (s *Store) FailExhaustedLeases(
	ctx context.Context,
	now time.Time,
) ([]EventRecord, error) {
	filter := bson.M{
		"tenant_id":   validTenantFilter(),
		"status":      "processing",
		"lease_until": bson.M{"$lte": now},
		"$expr":       exhaustedExpr(),
	}

	cursor, err := s.deliveriesCol.Find(
		ctx,
		filter,
		options.Find().SetProjection(bson.M{"event_id": 1, "tenant_id": 1}),
	)
	if err != nil {
		return nil, fmt.Errorf("find exhausted leases: %w", err)
	}

	var affected []EventRecord
	for cursor.Next(ctx) {
		var row struct {
			EventID  bson.ObjectID `bson:"event_id"`
			TenantID string        `bson:"tenant_id"`
		}
		if err := cursor.Decode(&row); err != nil {
			_ = cursor.Close(ctx)
			return nil, fmt.Errorf("decode exhausted lease: %w", err)
		}
		if row.TenantID == "" {
			_ = cursor.Close(ctx)
			return nil, fmt.Errorf(
				"exhausted lease for event %s has no tenant ID",
				row.EventID.Hex(),
			)
		}
		affected = append(affected, EventRecord{ID: row.EventID, TenantID: row.TenantID})
	}
	if err := cursor.Err(); err != nil {
		_ = cursor.Close(ctx)
		return nil, fmt.Errorf("iterate exhausted leases: %w", err)
	}
	_ = cursor.Close(ctx)

	if len(affected) == 0 {
		return nil, nil
	}

	// Re-apply the same filter at update time: a worker may have reclaimed
	// the delivery (fresh lease) or replay may have requeued it between the
	// listing and this write.
	result, err := s.deliveriesCol.UpdateMany(
		ctx,
		filter,
		bson.M{
			"$set": bson.M{
				"status":     "failed",
				"failed_at":  now,
				"updated_at": now,
				"last_error": "Delivery lease expired after maximum attempts",
			},
			"$unset": bson.M{
				"lease_until":     "",
				"lease_token":     "",
				"next_attempt_at": "",
			},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("fail exhausted leases: %w", err)
	}
	if result.ModifiedCount == 0 {
		return nil, nil
	}

	return affected, nil
}

// ResetExpiredLeases resets expired processing deliveries to pending.
//
// Deliveries that have exhausted their attempt budget are intentionally
// skipped: they must be failed (see FailExhaustedLeases), not recycled.
// Resetting an exhausted delivery to pending would strand it forever once
// the worker refuses to claim deliveries with no remaining attempts.
//
// The reconciler is a system-level worker and intentionally processes
// eligible deliveries across tenants. Records without a valid tenant ID
// are excluded.
func (s *Store) ResetExpiredLeases(
	ctx context.Context,
	now time.Time,
) (int64, error) {
	filter := bson.M{
		"tenant_id":   validTenantFilter(),
		"status":      "processing",
		"lease_until": bson.M{"$lte": now},
		// Skip exhausted deliveries; they are handled by FailExhaustedLeases.
		"$expr": attemptAvailableExpr(),
	}

	update := bson.M{
		"$set": bson.M{
			"status":     "pending",
			"updated_at": now,
		},
		"$unset": bson.M{
			"lease_token": "",
			"lease_until": "",
		},
	}

	result, err := s.deliveriesCol.UpdateMany(ctx, filter, update)
	if err != nil {
		return 0, fmt.Errorf("reset expired leases: %w", err)
	}

	return result.ModifiedCount, nil
}

// FindStaleParentStates returns events whose delivery_status disagrees
// with their child delivery states.
func (s *Store) FindStaleParentStates(
	ctx context.Context,
	now time.Time,
) ([]EventRecord, error) {
	cutoff := now.Add(-time.Minute)

	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"received_at":     bson.M{"$lt": cutoff},
			"delivery_status": bson.M{"$nin": []string{"disabled", "no_destination"}},
			"fanout_status":   "completed",
			"tenant_id":       validTenantFilter(),
		}}},
		bson.D{{Key: "$lookup", Value: bson.M{
			"from": "deliveries",
			"let": bson.M{
				"eventID":  "$_id",
				"tenantID": "$tenant_id",
			},
			"pipeline": mongo.Pipeline{
				bson.D{{Key: "$match", Value: bson.M{
					"$expr": bson.M{"$and": bson.A{
						bson.M{"$eq": bson.A{"$event_id", "$$eventID"}},
						bson.M{"$eq": bson.A{"$tenant_id", "$$tenantID"}},
					}},
				}}},
			},
			"as": "children",
		}}},
		bson.D{{Key: "$addFields", Value: bson.M{
			"delivered": bson.M{"$size": bson.M{"$filter": bson.M{
				"input": "$children",
				"as":    "c",
				"cond":  bson.M{"$eq": bson.A{"$$c.status", "delivered"}},
			}}},
			"failed": bson.M{"$size": bson.M{"$filter": bson.M{
				"input": "$children",
				"as":    "c",
				"cond":  bson.M{"$eq": bson.A{"$$c.status", "failed"}},
			}}},
			"pendingOrProcessing": bson.M{"$size": bson.M{"$filter": bson.M{
				"input": "$children",
				"as":    "c",
				"cond": bson.M{"$in": bson.A{
					"$$c.status",
					bson.A{"pending", "processing"},
				}},
			}}},
			"total": bson.M{"$size": "$children"},
		}}},
		bson.D{{Key: "$match", Value: bson.M{
			"pendingOrProcessing": 0,
			"total":               bson.M{"$gt": 0},
			"$expr": bson.M{"$or": bson.A{
				// A non-terminal parent whose children have all settled.
				bson.M{"$in": bson.A{
					"$delivery_status",
					bson.A{"pending", "processing", "managed"},
				}},
				// Delivered parent that still has a failed child.
				bson.M{"$and": bson.A{
					bson.M{"$eq": bson.A{"$delivery_status", "delivered"}},
					bson.M{"$gt": bson.A{"$failed", 0}},
				}},
				// Failed parent with no failed child left.
				bson.M{"$and": bson.A{
					bson.M{"$eq": bson.A{"$delivery_status", "failed"}},
					bson.M{"$eq": bson.A{"$failed", 0}},
				}},
			}},
		}}},
	}

	// A parent left in `failed` while some of its children are still
	// pending or processing is also stale: replay requeues failed children
	// before it recomputes the parent, and a crash in that window would
	// otherwise strand the event in `failed` forever. Detect and repair it.
	staleWithWork := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"received_at":     bson.M{"$lt": cutoff},
			"delivery_status": "failed",
			// Only frozen failures: an active replay claim must not be
			// mistaken for staleness, since the handler recomputes the
			// parent before releasing its claim.
			"replay_in_flight": bson.M{"$ne": true},
			"fanout_status":    "completed",
			"tenant_id":        validTenantFilter(),
		}}},
		bson.D{{Key: "$lookup", Value: bson.M{
			"from": "deliveries",
			"let": bson.M{
				"eventID":  "$_id",
				"tenantID": "$tenant_id",
			},
			"pipeline": mongo.Pipeline{
				bson.D{{Key: "$match", Value: bson.M{
					"$expr": bson.M{"$and": bson.A{
						bson.M{"$eq": bson.A{"$event_id", "$$eventID"}},
						bson.M{"$eq": bson.A{"$tenant_id", "$$tenantID"}},
						bson.M{"$in": bson.A{
							"$status",
							bson.A{"pending", "processing"},
						}},
					}},
				}}},
			},
			"as": "unsettled",
		}}},
		bson.D{{Key: "$match", Value: bson.M{
			"unsettled.0": bson.M{"$exists": true},
		}}},
		bson.D{{Key: "$project", Value: bson.M{
			"_id":       1,
			"tenant_id": 1,
		}}},
	}

	cursor, err := s.eventsCol.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate stale parent states: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			slog.Warn("failed to close stale parent states cursor", "error", err)
		}
	}()

	var records []EventRecord
	for cursor.Next(ctx) {
		var row EventRecord
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode stale parent: %w", err)
		}
		records = append(records, row)
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate stale parent states: %w", err)
	}
	if err := cursor.Close(ctx); err != nil {
		slog.Warn("failed to close stale parent states cursor", "error", err)
	}

	// Append parents stuck in `failed` although children remain unsettled.
	workCursor, err := s.eventsCol.Aggregate(ctx, staleWithWork)
	if err != nil {
		return nil, fmt.Errorf("aggregate failed parents with unsettled children: %w", err)
	}
	defer func() {
		if err := workCursor.Close(ctx); err != nil {
			slog.Warn("failed to close failed-parent cursor", "error", err)
		}
	}()

	seen := make(map[bson.ObjectID]struct{}, len(records))
	for _, r := range records {
		seen[r.ID] = struct{}{}
	}
	for workCursor.Next(ctx) {
		var row EventRecord
		if err := workCursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode failed parent with unsettled children: %w", err)
		}
		if _, ok := seen[row.ID]; ok {
			continue
		}
		seen[row.ID] = struct{}{}
		records = append(records, row)
	}
	if err := workCursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate failed parents with unsettled children: %w", err)
	}

	return records, nil
}
