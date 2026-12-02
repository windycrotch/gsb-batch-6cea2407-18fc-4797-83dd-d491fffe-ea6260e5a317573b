package ops

import (
	"context"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
)

// RequeueContent carries the newest reported payload that must overwrite a
// requeued prior ingestion log's mutable content. The matched row was found
// by the entity fingerprint (which already includes metadata.source_match),
// but the new report may carry fresher entity fields, attribution and
// timestamps; leaving the old row in place makes the downstream differ plan
// against stale content.
type RequeueContent struct {
	ID             int32
	Log            *reconcilerpb.IngestionLog
	SourceMetadata []byte
	EntityHash     string
}

// RequeueContentRefresher is an optional capability of a DedupRepository.
// The real Postgres transaction repository implements it: inside the dedup
// transaction, after BulkMarkDuplicates has decided which prior rows
// transitioned to QUEUED, RefreshRequeuedLogs atomically replaces those
// rows' content columns with the current report and returns the refreshed
// rows as protos keyed by row ID. Test doubles that do not implement it keep
// the prior protos, which is sufficient for orchestration-level mocks.
type RequeueContentRefresher interface {
	RefreshRequeuedLogs(ctx context.Context, items []RequeueContent) (map[int32]*reconcilerpb.IngestionLog, error)
}

// DedupRepository is the repository surface available inside a dedup
// transaction (see reconciler.Repository.WithDedupLocks): finding prior
// ingestion logs by entity hash, inserting new ones, and incrementing
// duplicate bookkeeping. All calls run on the same transaction, which holds
// per-entity-hash advisory locks so concurrent same-entity batches serialize
// instead of racing the find-prior -> insert window.
type DedupRepository interface {
	FindPriorIngestionLogByEntityHash(ctx context.Context, entityHash string) (*int32, *reconcilerpb.IngestionLog, error)
	FindPriorIngestionLogsByEntityHashes(ctx context.Context, entityHashes []string) (map[string]*PriorIngestionLog, error)
	CreateIngestionLog(ctx context.Context, ingestionLog *reconcilerpb.IngestionLog, sourceMetadata []byte, entityHash string) (*int32, error)
	BulkCreateIngestionLogs(ctx context.Context, logs []*reconcilerpb.IngestionLog, sourceMetadata [][]byte, entityHashes []string) (map[string]int32, error)
	// BulkMarkDuplicates increments duplicate bookkeeping by the per-ID amount
	// and requeues drift-eligible rows (APPLIED/FAILED/NO_CHANGES -> QUEUED).
	// Returns requeued flag by ingestion log ID.
	BulkMarkDuplicates(ctx context.Context, increments map[int32]int32) (map[int32]bool, error)
}
