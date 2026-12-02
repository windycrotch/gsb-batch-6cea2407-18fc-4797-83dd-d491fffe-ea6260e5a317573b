package postgres

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/netboxlabs/diode/diode-server/gen/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// RefreshRequeuedLogs replaces the entity/fingerprint/attribution content of
// requeued prior ingestion logs with the newest reported payloads and returns
// the refreshed rows as protos keyed by ingestion log ID. It implements
// ops.RequeueContentRefresher and runs on the transaction-scoped Repository
// created by WithDedupLocks (r.queries is bound to the dedup transaction), so
// the BulkMarkDuplicates state transition and this content overwrite commit
// atomically.
func (r *Repository) RefreshRequeuedLogs(ctx context.Context, items []ops.RequeueContent) (map[int32]*reconcilerpb.IngestionLog, error) {
	if len(items) == 0 {
		return map[int32]*reconcilerpb.IngestionLog{}, nil
	}

	marshaler := protojson.MarshalOptions{UseProtoNames: true}

	params := postgres.RefreshRequeuedIngestionLogsParams{
		Ids:                 make([]int32, 0, len(items)),
		Entities:            make([]string, 0, len(items)),
		EntityHashes:        make([]string, 0, len(items)),
		ObjectTypes:         make([]string, 0, len(items)),
		RequestIds:          make([]string, 0, len(items)),
		IngestionTss:        make([]int64, 0, len(items)),
		SourceTss:           make([]int64, 0, len(items)),
		ProducerAppNames:    make([]string, 0, len(items)),
		ProducerAppVersions: make([]string, 0, len(items)),
		SdkNames:            make([]string, 0, len(items)),
		SdkVersions:         make([]string, 0, len(items)),
	}

	for _, item := range items {
		if item.Log == nil {
			return nil, fmt.Errorf("refresh item for ingestion log %d has no log", item.ID)
		}
		entityJSON, err := marshaler.Marshal(item.Log.Entity)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal entity for ingestion log %d: %w", item.ID, err)
		}

		params.Ids = append(params.Ids, item.ID)
		params.Entities = append(params.Entities, string(entityJSON))
		params.EntityHashes = append(params.EntityHashes, item.EntityHash)
		params.ObjectTypes = append(params.ObjectTypes, item.Log.ObjectType)
		params.RequestIds = append(params.RequestIds, item.Log.RequestId)
		params.IngestionTss = append(params.IngestionTss, item.Log.IngestionTs)
		params.SourceTss = append(params.SourceTss, item.Log.SourceTs)
		params.ProducerAppNames = append(params.ProducerAppNames, item.Log.ProducerAppName)
		params.ProducerAppVersions = append(params.ProducerAppVersions, item.Log.ProducerAppVersion)
		params.SdkNames = append(params.SdkNames, item.Log.SdkName)
		params.SdkVersions = append(params.SdkVersions, item.Log.SdkVersion)
	}

	rows, err := r.queries.RefreshRequeuedIngestionLogs(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("failed to refresh requeued ingestion logs: %w", err)
	}

	refreshed := make(map[int32]*reconcilerpb.IngestionLog, len(rows))
	for _, dbLog := range rows {
		logProto, err := dbLog.ToProto()
		if err != nil {
			return nil, fmt.Errorf("failed to convert refreshed ingestion log %d: %w", dbLog.ID, err)
		}
		refreshed[dbLog.ID] = logProto
	}

	// Every requested ID must come back from the UPDATE. A missing row means
	// the mark statement and the refresh disagreed; fail the transaction
	// rather than returning a result whose state cannot be reconciled with
	// the database.
	for _, id := range params.Ids {
		if _, ok := refreshed[id]; !ok {
			return nil, fmt.Errorf("refresh did not return ingestion log %d", id)
		}
	}
	return refreshed, nil
}
