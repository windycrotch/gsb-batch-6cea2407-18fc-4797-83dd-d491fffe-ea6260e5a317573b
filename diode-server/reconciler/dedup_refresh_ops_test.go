package reconciler_test

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	pb "github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/gen/netbox"
	pluginmocks "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler"
	"github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	reconops "github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// refreshFakeRepository wraps the generated repository mock and additionally
// implements ops.RequeueContentRefresher, mirroring the real tx-scoped
// postgres.Repository inside WithDedupLocks.
type refreshFakeRepository struct {
	*mocks.Repository
	refreshCalls  []reconops.RequeueContent
	refreshResult map[int32]*pb.IngestionLog
}

func (f *refreshFakeRepository) RefreshRequeuedLogs(_ context.Context, items []reconops.RequeueContent) (map[int32]*pb.IngestionLog, error) {
	f.refreshCalls = append(f.refreshCalls, items...)
	return f.refreshResult, nil
}

// When a duplicate hit requeues a terminal-state prior log, Ops must hand the
// newest report payload to the transactional content refresher and return the
// refreshed row so WasDuplicate/Requeued/State are self-consistent and the
// downstream differ sees the new entity.
func TestOpsBulkCreateRefreshesRequeuedLogContent(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	oldEntity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "old-site"}}}
	newEntity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "new-site"}}}

	newLog := &pb.IngestionLog{
		Id:         "new-report-external-id",
		ObjectType: netbox.SiteObjectType,
		State:      pb.State_QUEUED,
		RequestId:  "request-2",
		Entity:     newEntity,
	}
	prior := &reconops.PriorIngestionLog{
		ID: 10,
		IngestionLog: &pb.IngestionLog{
			Id:         "prior-external-id",
			ObjectType: netbox.SiteObjectType,
			State:      pb.State_FAILED,
			RequestId:  "request-1",
			Entity:     oldEntity,
		},
	}
	// What the real RefreshRequeuedLogs returns after the atomic UPDATE: the
	// same row ID/external id, QUEUED state and the new entity content.
	refreshed := &pb.IngestionLog{
		Id:         "prior-external-id",
		ObjectType: netbox.SiteObjectType,
		State:      pb.State_QUEUED,
		RequestId:  "request-2",
		Entity:     newEntity,
	}

	mockRepository := mocks.NewRepository(t)
	mockNetBoxClient := pluginmocks.NewNetBoxAPI(t)
	opsInstance := reconciler.NewOps(mockRepository, mockNetBoxClient, logger, nil)

	fake := &refreshFakeRepository{
		Repository:    mockRepository,
		refreshResult: map[int32]*pb.IngestionLog{10: refreshed},
	}

	mockRepository.EXPECT().WithDedupLocks(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []string, fn func(reconops.DedupRepository) error) error {
			return fn(fake)
		})
	mockRepository.EXPECT().FindPriorIngestionLogsByEntityHashes(mock.Anything, []string{"hash-1"}).
		Return(map[string]*reconops.PriorIngestionLog{"hash-1": prior}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything, map[int32]int32{10: 1}).
		Return(map[int32]bool{10: true}, nil)

	results, err := opsInstance.BulkCreateIngestionLogs(ctx,
		[]*pb.IngestionLog{newLog}, [][]byte{nil}, []string{"hash-1"})
	require.NoError(t, err)
	require.Len(t, results, 1)

	res := results[0]
	require.True(t, res.WasDuplicate)
	require.True(t, res.Requeued)
	require.Equal(t, int32(10), res.ID)
	require.Same(t, refreshed, res.IngestionLog, "result must carry the refreshed row proto")
	require.Equal(t, pb.State_QUEUED, res.IngestionLog.State)
	require.Equal(t, "new-site", res.IngestionLog.GetEntity().GetSite().GetName())

	require.Len(t, fake.refreshCalls, 1)
	call := fake.refreshCalls[0]
	require.Equal(t, int32(10), call.ID)
	require.Same(t, newLog, call.Log)
	require.Equal(t, "hash-1", call.EntityHash)
}

// A repository double that does not implement the content refresher still gets
// a self-consistent result: duplicate + requeued with QUEUED state (the
// legacy mock/orchestration path).
func TestOpsBulkCreateRequeueWithoutContentRefresher(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site"}}}
	newLog := &pb.IngestionLog{Id: "new", ObjectType: netbox.SiteObjectType, State: pb.State_QUEUED, Entity: entity}
	prior := &reconops.PriorIngestionLog{
		ID:           11,
		IngestionLog: &pb.IngestionLog{Id: "prior", ObjectType: netbox.SiteObjectType, State: pb.State_APPLIED, Entity: entity},
	}

	mockRepository := mocks.NewRepository(t)
	mockNetBoxClient := pluginmocks.NewNetBoxAPI(t)
	opsInstance := reconciler.NewOps(mockRepository, mockNetBoxClient, logger, nil)

	expectDedupPassthrough(mockRepository)
	mockRepository.EXPECT().FindPriorIngestionLogsByEntityHashes(mock.Anything, []string{"hash-2"}).
		Return(map[string]*reconops.PriorIngestionLog{"hash-2": prior}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything, map[int32]int32{11: 1}).
		Return(map[int32]bool{11: true}, nil)

	results, err := opsInstance.BulkCreateIngestionLogs(ctx,
		[]*pb.IngestionLog{newLog}, [][]byte{nil}, []string{"hash-2"})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].WasDuplicate)
	require.True(t, results[0].Requeued)
	require.Equal(t, pb.State_QUEUED, results[0].IngestionLog.State)
}
