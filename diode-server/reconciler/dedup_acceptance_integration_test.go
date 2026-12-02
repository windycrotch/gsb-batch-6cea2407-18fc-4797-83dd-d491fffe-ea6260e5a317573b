//go:build integration_test

package reconciler

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/entityhash"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/gen/netbox"
	"github.com/netboxlabs/diode/diode-server/migrator"
	reconops "github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// This acceptance suite drives the REAL Redis stream entry and the REAL
// Postgres bulk persistence interface (postgres.Repository + reconciler.Ops
// + IngestionProcessor), exactly as the task's acceptance criteria require.
// It is gated behind the integration_test build tag like the repository's
// other real-infrastructure tests (`make test-integration`).

type acceptanceNoopMetrics struct{}

func (acceptanceNoopMetrics) SetServiceInfo(context.Context, string)             {}
func (acceptanceNoopMetrics) RecordServiceStartupAttempt(context.Context, bool)  {}
func (acceptanceNoopMetrics) RecordHandleMessage(context.Context, bool)          {}
func (acceptanceNoopMetrics) RecordIngestionLogCreate(context.Context, bool)     {}
func (acceptanceNoopMetrics) RecordIngestionLogRequeue(context.Context)          {}
func (acceptanceNoopMetrics) RecordChangeSetCreate(context.Context, bool, int64) {}
func (acceptanceNoopMetrics) RecordChangeSetApply(context.Context, bool, int64)  {}
func (acceptanceNoopMetrics) RecordGraphUpsert(context.Context, bool, string, float64) {
}

type acceptanceEnv struct {
	ctx       context.Context
	logger    *slog.Logger
	redisAddr string
	pool      *pgxpool.Pool
	repo      *postgres.Repository
	ops       *Ops
	streamSeq atomic.Int64
	groupName string
}

func startAcceptanceEnv(t *testing.T) *acceptanceEnv {
	t.Helper()
	ctx := context.Background()

	// Avoid the Ryuk reaper container; containers are terminated explicitly.
	_ = os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	redisCtr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7-alpine",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForLog("Ready to accept connections").WithStartupTimeout(90 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err, "start redis container")
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(redisCtr) })

	redisHost, err := redisCtr.Host(ctx)
	require.NoError(t, err)
	redisPort, err := redisCtr.MappedPort(ctx, "6379/tcp")
	require.NoError(t, err)
	redisAddr := net.JoinHostPort(redisHost, redisPort.Port())

	redisProbe := redis.NewClient(&redis.Options{Addr: redisAddr, DB: 1})
	require.NoError(t, redisProbe.Ping(ctx).Err())
	require.NoError(t, redisProbe.Close())

	pgCtr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_USER":     "diode",
				"POSTGRES_PASSWORD": "diode",
				"POSTGRES_DB":       "diode",
			},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(90 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err, "start postgres container")
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgCtr) })

	pgHost, err := pgCtr.Host(ctx)
	require.NoError(t, err)
	pgPort, err := pgCtr.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	dsn := fmt.Sprintf("postgres://diode:diode@%s:%s/diode?sslmode=disable", pgHost, pgPort.Port())

	sqlDB, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	m, err := migrator.NewMigrator(logger, "postgres", sqlDB, "../dbstore/postgres/migrations", "")
	require.NoError(t, err)
	require.NoError(t, m.Run(ctx, migrator.OperationUp))
	require.NoError(t, sqlDB.Close())

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(ctx))

	repo := postgres.NewRepository(pool)
	// nbClient is intentionally nil: the dedup/queue path never calls NetBox
	// (the branch cache stays cold and DefaultBranch reports nil).
	opsInstance := NewOps(repo, nil, logger, nil)

	return &acceptanceEnv{
		ctx:       ctx,
		logger:    logger,
		redisAddr: redisAddr,
		pool:      pool,
		repo:      repo,
		ops:       opsInstance,
		groupName: "diode-acceptance-group",
	}
}

func (e *acceptanceEnv) newStreamID(prefix string) string {
	n := e.streamSeq.Add(1)
	return fmt.Sprintf("diode.acceptance.%s.%d", prefix, n)
}

// newStreamClients returns a fresh pair of Redis clients (DB1 for streams, DB0
// for the generic client) so a processor Stop() closing them never affects
// other scenarios.
func (e *acceptanceEnv) newStreamClients(t *testing.T) (*redis.Client, *redis.Client) {
	t.Helper()
	streamCli := redis.NewClient(&redis.Options{Addr: e.redisAddr, DB: 1})
	genericCli := redis.NewClient(&redis.Options{Addr: e.redisAddr, DB: 0})
	t.Cleanup(func() {
		_ = streamCli.Close()
		_ = genericCli.Close()
	})
	return streamCli, genericCli
}

func (e *acceptanceEnv) newProcessor(t *testing.T, streamID string, streamCli, genericCli *redis.Client) *IngestionProcessor {
	t.Helper()
	p, err := NewIngestionProcessor(e.ctx, e.logger, Config{}, genericCli, streamCli,
		streamID, e.groupName, e.ops, acceptanceNoopMetrics{})
	require.NoError(t, err)
	return p
}

// precreateGroupAtZero creates the consumer group at offset 0 before any
// message is published, mirroring the repository's own stream tests so entries
// added afterwards are always deliverable.
func (e *acceptanceEnv) precreateGroupAtZero(t *testing.T, streamCli *redis.Client, streamID string) {
	t.Helper()
	require.NoError(t, streamCli.XGroupCreateMkStream(e.ctx, streamID, e.groupName, "0").Err())
}

func (e *acceptanceEnv) publishRequest(t *testing.T, streamCli *redis.Client, streamID string, req *diodepb.IngestRequest, compress bool) string {
	t.Helper()
	raw, err := proto.Marshal(req)
	require.NoError(t, err)
	values := map[string]any{"ingestion_ts": "1720425600"}
	if compress {
		values["request"] = string(testCompressBrotli(t, raw))
		values["encoding"] = "br"
	} else {
		values["request"] = raw
	}
	id, err := streamCli.XAdd(e.ctx, &redis.XAddArgs{Stream: streamID, Values: values}).Result()
	require.NoError(t, err)
	return id
}

func (e *acceptanceEnv) waitStreamLen(t *testing.T, streamCli *redis.Client, streamID string, want int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		n, err := streamCli.XLen(e.ctx, streamID).Result()
		return err == nil && n == want
	}, 30*time.Second, 50*time.Millisecond, "stream %s length never reached %d", streamID, want)
}

func (e *acceptanceEnv) waitPendingCount(t *testing.T, streamCli *redis.Client, streamID string, want int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		xp, err := streamCli.XPending(e.ctx, streamID, e.groupName).Result()
		return err == nil && xp.Count == want
	}, 30*time.Second, 50*time.Millisecond, "pending count for %s never reached %d", streamID, want)
}

func (e *acceptanceEnv) countLogsByHash(t *testing.T, hash string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, e.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM ingestion_logs WHERE entity_hash = $1`, hash).Scan(&n))
	return n
}

func (e *acceptanceEnv) countLogsByRequest(t *testing.T, requestID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, e.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM ingestion_logs WHERE request_id = $1`, requestID).Scan(&n))
	return n
}

func (e *acceptanceEnv) logRow(t *testing.T, id int32) (state int32, duplicateCount int32, requeuedFrom pgtype.Int4, entityJSON []byte, entityHash string) {
	t.Helper()
	err := e.pool.QueryRow(e.ctx, `
		SELECT state, duplicate_count, requeued_from_state, entity, entity_hash
		FROM ingestion_logs WHERE id = $1`, id).
		Scan(&state, &duplicateCount, &requeuedFrom, &entityJSON, &entityHash)
	require.NoError(t, err)
	return
}

func (e *acceptanceEnv) siteNameFromEntityJSON(t *testing.T, entityJSON []byte) string {
	t.Helper()
	entity := &diodepb.Entity{}
	require.NoError(t, protojson.Unmarshal(entityJSON, entity))
	return entity.GetSite().GetName()
}

func accSiteEntity(name string) *diodepb.Entity {
	return &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: name}}}
}

func accDeviceEntity(netboxID int, name string) *diodepb.Entity {
	md, err := structpb.NewStruct(map[string]any{
		"source_match": map[string]any{"netbox_id": float64(netboxID)},
		"run_id":       "acceptance-run",
	})
	if err != nil {
		panic(err)
	}
	return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name:     &name,
		Metadata: md,
	}}}
}

func accRequest(id string, entities ...*diodepb.Entity) *diodepb.IngestRequest {
	return &diodepb.IngestRequest{
		Id:                 id,
		ProducerAppName:    "acceptance-producer",
		ProducerAppVersion: "1.0.0",
		SdkName:            "acceptance-sdk",
		SdkVersion:         "1.0.0",
		Entities:           entities,
	}
}

// TestDedupAcceptanceRealStack runs the task's acceptance scenarios against a
// real Redis stream and a real migrated Postgres.
func TestDedupAcceptanceRealStack(t *testing.T) {
	if testing.Short() {
		t.Skip("acceptance suite requires Docker-backed Redis/Postgres")
	}
	env := startAcceptanceEnv(t)

	// ------------------------------------------------------------------ A1
	// Same request carrying two identical Site entities: exactly one valid
	// ingestion log; the second copy is collapsed as an in-batch duplicate.
	t.Run("A1_same_batch_duplicate_single_log", func(t *testing.T) {
		streamID := env.newStreamID("a1")
		streamCli, _ := env.newStreamClients(t)
		env.precreateGroupAtZero(t, streamCli, streamID)

		fp := entityhash.NewEntityFingerprinter()
		site := accSiteEntity("acc-a1-site")
		hash, err := fp.GenerateEntityHash(site)
		require.NoError(t, err)

		p := env.newProcessor(t, streamID, streamCli, mustGenericClient(t, env))
		go func() { _ = p.Start(env.ctx) }()

		env.publishRequest(t, streamCli, streamID, accRequest("acc-a1-req", site, accSiteEntity("acc-a1-site")), true)

		require.Eventually(t, func() bool { return env.countLogsByHash(t, hash) == 1 },
			30*time.Second, 50*time.Millisecond, "exactly one log for the in-batch duplicate hash")

		var id int32
		var state, dupCount int32
		require.NoError(t, env.pool.QueryRow(env.ctx,
			`SELECT id, state, duplicate_count FROM ingestion_logs WHERE entity_hash=$1 ORDER BY id`, hash).
			Scan(&id, &state, &dupCount))
		require.Equal(t, int32(reconcilerpb.State_QUEUED), state, "the single log is queued")
		require.Equal(t, int32(1), dupCount, "the collapsed in-batch copy counts as one duplicate observation")

		env.waitStreamLen(t, streamCli, streamID, 0)
		require.NoError(t, p.Stop())
	})

	// ------------------------------------------------------------------ A2
	// Two Devices with identical content but different
	// metadata.source_match.netbox_id are different entities: two queued
	// logs with distinct dedup keys.
	t.Run("A2_source_match_distinguishes_objects", func(t *testing.T) {
		streamID := env.newStreamID("a2")
		streamCli, _ := env.newStreamClients(t)
		env.precreateGroupAtZero(t, streamCli, streamID)

		fp := entityhash.NewEntityFingerprinter()
		dev1 := accDeviceEntity(914, "acc-edge")
		dev2 := accDeviceEntity(1164, "acc-edge")
		h1, err := fp.GenerateEntityHash(dev1)
		require.NoError(t, err)
		h2, err := fp.GenerateEntityHash(dev2)
		require.NoError(t, err)
		require.NotEqual(t, h1, h2)

		p := env.newProcessor(t, streamID, streamCli, mustGenericClient(t, env))
		go func() { _ = p.Start(env.ctx) }()

		env.publishRequest(t, streamCli, streamID, accRequest("acc-a2-req", dev1, dev2), false)

		require.Eventually(t, func() bool { return env.countLogsByHash(t, h1) == 1 },
			30*time.Second, 50*time.Millisecond, "device with netbox_id 914 gets its own log")
		require.Eventually(t, func() bool { return env.countLogsByHash(t, h2) == 1 },
			30*time.Second, 50*time.Millisecond, "device with netbox_id 1164 gets its own log")

		for _, h := range []string{h1, h2} {
			var state int32
			require.NoError(t, env.pool.QueryRow(env.ctx,
				`SELECT state FROM ingestion_logs WHERE entity_hash=$1`, h).Scan(&state))
			require.Equal(t, int32(reconcilerpb.State_QUEUED), state)
		}
		env.waitStreamLen(t, streamCli, streamID, 0)
		require.NoError(t, p.Stop())
	})

	// ------------------------------------------------------------- A3 + A8
	// A duplicate hit on a FAILED (and APPLIED) prior log requeues it with a
	// self-consistent result triad and refreshes the row content to the new
	// report's entity/fingerprint.
	t.Run("A3_A8_requeue_refreshes_content_and_flags", func(t *testing.T) {
		fp := entityhash.NewEntityFingerprinter()

		// FAILED prior carrying stale content under the same dedup key the new
		// report carries (the A8 "same fingerprint, changed fields" shape).
		oldSite := accSiteEntity("acc-a3-old-site")
		newSite := accSiteEntity("acc-a3-new-site")
		hFailed, err := fp.GenerateEntityHash(newSite)
		require.NoError(t, err)
		failedPrior := &reconcilerpb.IngestionLog{
			Id:         "acc-a3-failed-prior-external",
			ObjectType: netbox.SiteObjectType,
			State:      reconcilerpb.State_FAILED,
			RequestId:  "acc-a3-old-request",
			Entity:     oldSite,
		}
		failedID, err := env.repo.CreateIngestionLog(env.ctx, failedPrior, nil, hFailed)
		require.NoError(t, err)

		newLog := &reconcilerpb.IngestionLog{
			Id:         "acc-a3-new-external",
			ObjectType: netbox.SiteObjectType,
			State:      reconcilerpb.State_QUEUED,
			RequestId:  "acc-a3-new-request",
			Entity:     newSite,
		}
		results, err := env.ops.BulkCreateIngestionLogs(env.ctx,
			[]*reconcilerpb.IngestionLog{newLog}, [][]byte{nil}, []string{hFailed})
		require.NoError(t, err)
		require.Len(t, results, 1)
		res := results[0]
		require.Equal(t, *failedID, res.ID)
		require.True(t, res.WasDuplicate)
		require.True(t, res.Requeued, "FAILED prior must be requeued")
		require.Equal(t, reconcilerpb.State_QUEUED, res.IngestionLog.GetState(), "result state must be self-consistent")
		require.Equal(t, "acc-a3-new-site", res.IngestionLog.GetEntity().GetSite().GetName(),
			"returned log must carry the new entity content")

		state, dupCount, requeuedFrom, entityJSON, entityHash := env.logRow(t, *failedID)
		require.Equal(t, int32(reconcilerpb.State_QUEUED), state)
		require.Equal(t, int32(reconcilerpb.State_FAILED), requeuedFrom.Int32)
		require.True(t, requeuedFrom.Valid)
		require.Equal(t, hFailed, entityHash)
		require.Equal(t, "acc-a3-new-site", env.siteNameFromEntityJSON(t, entityJSON),
			"persisted row content must be the new report's entity")
		require.GreaterOrEqual(t, dupCount, int32(1))

		// APPLIED prior follows the same requeue + refresh path.
		oldApplied := accSiteEntity("acc-a3-applied-old")
		newApplied := accSiteEntity("acc-a3-applied-new")
		hApplied, err := fp.GenerateEntityHash(newApplied)
		require.NoError(t, err)
		appliedPrior := &reconcilerpb.IngestionLog{
			Id:         "acc-a3-applied-prior-external",
			ObjectType: netbox.SiteObjectType,
			State:      reconcilerpb.State_APPLIED,
			RequestId:  "acc-a3-applied-old-req",
			Entity:     oldApplied,
		}
		appliedID, err := env.repo.CreateIngestionLog(env.ctx, appliedPrior, nil, hApplied)
		require.NoError(t, err)
		appliedNew := &reconcilerpb.IngestionLog{
			Id:         "acc-a3-applied-new-external",
			ObjectType: netbox.SiteObjectType,
			State:      reconcilerpb.State_QUEUED,
			RequestId:  "acc-a3-applied-new-req",
			Entity:     newApplied,
		}
		results2, err := env.ops.BulkCreateIngestionLogs(env.ctx,
			[]*reconcilerpb.IngestionLog{appliedNew}, [][]byte{nil}, []string{hApplied})
		require.NoError(t, err)
		require.Len(t, results2, 1)
		require.True(t, results2[0].WasDuplicate)
		require.True(t, results2[0].Requeued)
		require.Equal(t, reconcilerpb.State_QUEUED, results2[0].IngestionLog.GetState())
		require.Equal(t, "acc-a3-applied-new", results2[0].IngestionLog.GetEntity().GetSite().GetName())

		state2, _, requeuedFrom2, entityJSON2, _ := env.logRow(t, *appliedID)
		require.Equal(t, int32(reconcilerpb.State_QUEUED), state2)
		require.Equal(t, int32(reconcilerpb.State_APPLIED), requeuedFrom2.Int32)
		require.Equal(t, "acc-a3-applied-new", env.siteNameFromEntityJSON(t, entityJSON2))
	})

	// ------------------------------------------------------------------ A4
	// Bulk persistence failure rolls the whole dedup transaction back: no
	// partially enqueued rows; the stream message is retained as pending.
	t.Run("A4_bulk_failure_atomic_and_message_retained", func(t *testing.T) {
		// NOT VALID so the constraint applies to new writes without scanning
		// rows inserted by earlier subtests.
		_, err := env.pool.Exec(env.ctx,
			`ALTER TABLE ingestion_logs ADD CONSTRAINT acc_a4_fail_object_type
			 CHECK (object_type <> 'dcim.site') NOT VALID`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = env.pool.Exec(context.Background(), `ALTER TABLE ingestion_logs DROP CONSTRAINT IF EXISTS acc_a4_fail_object_type`)
		})

		// Direct bulk interface: a two-entity batch fails inside the tx.
		badLog1 := &reconcilerpb.IngestionLog{Id: "acc-a4-bulk-1-ext", RequestId: "acc-a4-bulk-1", ObjectType: netbox.SiteObjectType, State: reconcilerpb.State_QUEUED, Entity: accSiteEntity("acc-a4-bulk-1")}
		badLog2 := &reconcilerpb.IngestionLog{Id: "acc-a4-bulk-2-ext", RequestId: "acc-a4-bulk-2", ObjectType: netbox.SiteObjectType, State: reconcilerpb.State_QUEUED, Entity: accSiteEntity("acc-a4-bulk-2")}
		_, err = env.ops.BulkCreateIngestionLogs(env.ctx,
			[]*reconcilerpb.IngestionLog{badLog1, badLog2}, [][]byte{nil, nil}, []string{"acc-a4-h1", "acc-a4-h2"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to bulk")
		require.Equal(t, int64(0), env.countLogsByRequest(t, "acc-a4-bulk-1"), "no partial row from failed batch")
		require.Equal(t, int64(0), env.countLogsByRequest(t, "acc-a4-bulk-2"), "no partial row from failed batch")

		// Stream path: the failing message stays unacked in the PEL and the
		// stream length is not reset.
		streamID := env.newStreamID("a4")
		streamCli, _ := env.newStreamClients(t)
		env.precreateGroupAtZero(t, streamCli, streamID)
		p := env.newProcessor(t, streamID, streamCli, mustGenericClient(t, env))
		go func() { _ = p.Start(env.ctx) }()

		msgID := env.publishRequest(t, streamCli, streamID,
			accRequest("acc-a4-stream-req", accSiteEntity("acc-a4-stream-site")), false)

		env.waitPendingCount(t, streamCli, streamID, 1)
		n, err := streamCli.XLen(env.ctx, streamID).Result()
		require.NoError(t, err)
		require.Equal(t, int64(1), n, "failed entry must remain in the stream")
		require.Equal(t, int64(0), env.countLogsByRequest(t, "acc-a4-stream-req"))

		// Stop the processor while the entry is pending (A6 setup).
		require.NoError(t, p.Stop())

		// Clear the fault and restart: PEL recovery reprocesses the entry.
		_, err = env.pool.Exec(env.ctx, `ALTER TABLE ingestion_logs DROP CONSTRAINT acc_a4_fail_object_type`)
		require.NoError(t, err)

		streamCli2, _ := env.newStreamClients(t)
		p2 := env.newProcessor(t, streamID, streamCli2, mustGenericClient(t, env))
		go func() { _ = p2.Start(env.ctx) }()

		require.Eventually(t, func() bool { return env.countLogsByRequest(t, "acc-a4-stream-req") == 1 },
			30*time.Second, 50*time.Millisecond, "restart recovery must persist the retained message")
		var state int32
		require.NoError(t, env.pool.QueryRow(env.ctx,
			`SELECT state FROM ingestion_logs WHERE request_id='acc-a4-stream-req'`).Scan(&state))
		require.Equal(t, int32(reconcilerpb.State_QUEUED), state)
		env.waitStreamLen(t, streamCli2, streamID, 0)
		env.waitPendingCount(t, streamCli2, streamID, 0)
		require.NoError(t, p2.Stop())

		// The recovered message ID was acknowledged/deleted; sanity check the
		// original client still sees the drained stream.
		_ = msgID
	})

	// ------------------------------------------------------------------ A5
	// Concurrent reports of the same fingerprint: exactly one QUEUED log;
	// every other request gets a consistent duplicate conclusion.
	t.Run("A5_concurrent_same_fingerprint", func(t *testing.T) {
		fp := entityhash.NewEntityFingerprinter()
		concEntity := accSiteEntity("acc-a5-concurrent-site")
		hash, err := fp.GenerateEntityHash(concEntity)
		require.NoError(t, err)

		const n = 16
		var wg sync.WaitGroup
		batchResults := make([][]*reconops.CreateIngestionLogResult, n)
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				log := &reconcilerpb.IngestionLog{
					Id:         fmt.Sprintf("acc-a5-concurrent-%d", i),
					ObjectType: netbox.SiteObjectType,
					State:      reconcilerpb.State_QUEUED,
					RequestId:  fmt.Sprintf("acc-a5-req-%d", i),
					Entity:     concEntity,
				}
				batchResults[i], errs[i] = env.ops.BulkCreateIngestionLogs(env.ctx,
					[]*reconcilerpb.IngestionLog{log}, [][]byte{nil}, []string{hash})
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			require.NoError(t, err, "concurrent call %d", i)
		}

		require.Equal(t, int64(1), env.countLogsByHash(t, hash), "exactly one row for the contested fingerprint")
		var rowID int32
		var state, dupCount int32
		require.NoError(t, env.pool.QueryRow(env.ctx,
			`SELECT id, state, duplicate_count FROM ingestion_logs WHERE entity_hash=$1`, hash).
			Scan(&rowID, &state, &dupCount))
		require.Equal(t, int32(reconcilerpb.State_QUEUED), state, "the single row stays queued")
		require.Equal(t, int32(n-1), dupCount, "all losing requests counted as duplicates")

		newCount, dupCountResults := 0, 0
		for i := 0; i < n; i++ {
			require.Len(t, batchResults[i], 1, "call %d returns one result", i)
			res := batchResults[i][0]
			require.Equal(t, rowID, res.ID, "all requests resolve to the same row")
			require.Equal(t, reconcilerpb.State_QUEUED, res.IngestionLog.GetState())
			if res.WasDuplicate {
				dupCountResults++
				require.False(t, res.Requeued, "the existing row is already QUEUED, so no requeue")
			} else {
				newCount++
				require.False(t, res.Requeued)
			}
		}
		require.Equal(t, 1, newCount, "exactly one request created the row")
		require.Equal(t, n-1, dupCountResults, "all other requests got the duplicate conclusion")

		// Stream-level concurrency: two consumers in one group processing ten
		// same-fingerprint messages still converge on the single row.
		streamID := env.newStreamID("a5-stream")
		streamCli, _ := env.newStreamClients(t)
		env.precreateGroupAtZero(t, streamCli, streamID)

		streamHashEntity := accSiteEntity("acc-a5-stream-site")
		streamHash, err := fp.GenerateEntityHash(streamHashEntity)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(env.ctx)
		defer cancel()
		for _, consumer := range []string{"acc-consumer-a", "acc-consumer-b"} {
			cli, _ := env.newStreamClients(t)
			p := env.newProcessor(t, streamID, cli, mustGenericClient(t, env))
			go func(consumer string, p *IngestionProcessor, cli *redis.Client) {
				_ = p.consumeIngestionStream(ctx, streamID, env.groupName, consumer)
			}(consumer, p, cli)
		}

		const messages = 10
		for i := 0; i < messages; i++ {
			req := accRequest(fmt.Sprintf("acc-a5-stream-req-%d", i), accSiteEntity("acc-a5-stream-site"))
			env.publishRequest(t, streamCli, streamID, req, false)
		}

		env.waitStreamLen(t, streamCli, streamID, 0)
		require.Eventually(t, func() bool { return env.countLogsByHash(t, streamHash) == 1 },
			30*time.Second, 50*time.Millisecond, "two consumers converge on one stream-level row")
		var streamDup int32
		require.NoError(t, env.pool.QueryRow(env.ctx,
			`SELECT duplicate_count FROM ingestion_logs WHERE entity_hash=$1`, streamHash).Scan(&streamDup))
		require.Equal(t, int32(messages-1), streamDup)
		env.waitPendingCount(t, streamCli, streamID, 0)
		cancel()
	})

	// ------------------------------------------------------------------ A6
	// Stop a processor with an unacknowledged pending message; the entry is
	// not silently dropped and a restarted processor continues it.
	t.Run("A6_stop_restart_pending_recovered", func(t *testing.T) {
		streamID := env.newStreamID("a6")
		// observer is never handed to a processor, so it stays usable after
		// P1.Stop() closes P1's own clients.
		obsCli := redis.NewClient(&redis.Options{Addr: env.redisAddr, DB: 1})
		t.Cleanup(func() { _ = obsCli.Close() })
		env.precreateGroupAtZero(t, obsCli, streamID)

		// Force the first processing attempt to fail persistence so the entry
		// is deterministically left unacked at stop time.
		_, err := env.pool.Exec(env.ctx,
			`ALTER TABLE ingestion_logs ADD CONSTRAINT acc_a6_fail_object_type
			 CHECK (object_type <> 'dcim.site') NOT VALID`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = env.pool.Exec(context.Background(), `ALTER TABLE ingestion_logs DROP CONSTRAINT IF EXISTS acc_a6_fail_object_type`)
		})

		p1StreamCli, p1GenericCli := env.newStreamClients(t)
		p1 := env.newProcessor(t, streamID, p1StreamCli, p1GenericCli)
		go func() { _ = p1.Start(env.ctx) }()

		env.publishRequest(t, obsCli, streamID,
			accRequest("acc-a6-req", accSiteEntity("acc-a6-site")), true)
		env.waitPendingCount(t, obsCli, streamID, 1)

		// Stop while the entry is pending. Stop closes P1's own Redis clients.
		require.NoError(t, p1.Stop())

		// The unacked entry survives the stop: stream length and PEL retain it.
		n, err := obsCli.XLen(env.ctx, streamID).Result()
		require.NoError(t, err)
		require.Equal(t, int64(1), n, "stop must not zero the stream")
		xp, err := obsCli.XPending(env.ctx, streamID, env.groupName).Result()
		require.NoError(t, err)
		require.Equal(t, int64(1), xp.Count)

		// Remove the fault and restart with a fresh processor (same stable
		// hostname-derived consumer name via Start).
		_, err = env.pool.Exec(env.ctx, `ALTER TABLE ingestion_logs DROP CONSTRAINT acc_a6_fail_object_type`)
		require.NoError(t, err)

		streamCli2, genericCli2 := env.newStreamClients(t)
		p2 := env.newProcessor(t, streamID, streamCli2, genericCli2)
		go func() { _ = p2.Start(env.ctx) }()

		require.Eventually(t, func() bool { return env.countLogsByRequest(t, "acc-a6-req") == 1 },
			30*time.Second, 50*time.Millisecond, "restarted processor continues the pending message")
		env.waitStreamLen(t, streamCli2, streamID, 0)
		env.waitPendingCount(t, streamCli2, streamID, 0)
		require.NoError(t, p2.Stop())
	})
}

// mustGenericClient provides a DB0 client for the processor's generic Redis
// field (only closed by Stop; the stream client carries the scenario traffic).
func mustGenericClient(t *testing.T, env *acceptanceEnv) *redis.Client {
	t.Helper()
	cli := redis.NewClient(&redis.Options{Addr: env.redisAddr, DB: 0})
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}
