package storageusecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ikermy/air-logger/v2/pkg/logger"

	infra "air_orchestrator/internal/infrastructure/storage"
)

type MigrationState string

const (
	// MigrationPending — job создан и ждёт выполнения (очередь).
	MigrationPending MigrationState = "pending"
	// MigrationRunning — worker активно копирует/переключает/чистит.
	MigrationRunning MigrationState = "running"
	// MigrationFailed — завершилась ошибкой, допускает повторный запуск (resume).
	MigrationFailed MigrationState = "failed"
	// MigrationCompleted — миграция завершена, backend переключён, source очищен.
	MigrationCompleted MigrationState = "completed"
	// MigrationCancelled — отмена финализирована: написанные объекты target
	// удалены (либо cutover уже произошёл и данные стали активными).
	MigrationCancelled MigrationState = "cancelled"
)

// Migration phases keep the explanation of where a running job is. The phase
// is persisted in the manifest so a restarted worker knows which safety
// boundary it is crossing (cancel before cutover rolls the target copies
// back; cancel after cutover cannot un-migrate the active backend).
const (
	MigrationPhaseCopy     = "copy"
	MigrationPhaseFinalize = "finalize"
	MigrationPhaseCleanup  = "cleanup"
	MigrationPhaseDone     = "done"
)

// Sentinel errors used by the HTTP delivery layer to map outcomes to statuses.
var (
	ErrMigrationActive    = errors.New("migration already active for user")
	ErrMigrationNotFound  = errors.New("migration not found")
	ErrMigrationConfig    = errors.New("migration pair is not configured")
	ErrMigrationCancelled = errors.New("migration cancelled")
)

// MigrationRecord is the durable, explainable view of one migration job.
// JSON tags make the HTTP representation stable (snake_case).
type MigrationRecord struct {
	ID              uint64            `json:"id"`
	UserID          uint64            `json:"user_id"`
	State           MigrationState    `json:"state"`
	Phase           string            `json:"phase,omitempty"`
	Copied          int               `json:"copied"`
	Verified        int               `json:"verified"`
	Total           int               `json:"total"`
	Deleted         int               `json:"deleted"`
	LastError       string            `json:"last_error,omitempty"`
	VerifiedKeys    []string          `json:"verified_keys,omitempty"`
	CancelRequested bool              `json:"cancel_requested"`
	WorkerID        string            `json:"worker_id,omitempty"`
	QuotaBytes      int64             `json:"quota_bytes,omitempty"`
	QuotaHeld       bool              `json:"quota_held,omitempty"`
	SourceType      infra.BackendType `json:"source_type,omitempty"`
	TargetType      infra.BackendType `json:"target_type,omitempty"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

type MigrationStore interface {
	CreateMigration(context.Context, uint64, infra.BackendType, infra.BackendType) (MigrationRecord, error)
	UpdateMigration(context.Context, MigrationRecord) error
	GetMigration(context.Context, uint64) (MigrationRecord, error)
	ListPendingMigrations(context.Context, int) ([]MigrationRecord, error)
}

// MigrationPairResolver resolves the (source=active, target=other) backends.
type MigrationPairResolver func(context.Context, uint64) (infra.Storage, infra.Storage, error)

// MigrationPairResolverWithTypes additionally reports the backend types so
// the durable row can record source/target and the HTTP layer can echo them.
type MigrationPairResolverWithTypes func(context.Context, uint64) (source, target infra.Storage, sourceType, targetType infra.BackendType, err error)

// MigrationCanceller cancels a job that is not (yet) executing.
type MigrationCanceller interface {
	CancelMigration(context.Context, uint64) error
}

// MigrationCancelStore persists the durable cancel intent. The flag survives
// process restarts: a worker recovering an interrupted job observes it and runs
// the cancel finalization (target cleanup + quota release) before the row
// becomes "cancelled".
type MigrationCancelStore interface {
	RequestMigrationCancel(ctx context.Context, id uint64) (MigrationRecord, error)
}

// MigrationClaimStore atomically moves a queued/retryable job to running and
// records the owning worker. Only one worker can claim a given job.
type MigrationClaimStore interface {
	ClaimMigration(ctx context.Context, id uint64, workerID string) (MigrationRecord, bool, error)
}

// MigrationTerminalStore performs the guarded terminal transition with the full
// progress manifest, so cancel/completion never overwrite each other's state.
type MigrationTerminalStore interface {
	MarkMigrationCancelled(ctx context.Context, record MigrationRecord) error
	CompleteMigration(ctx context.Context, record MigrationRecord) error
}

// MigrationRecoveryStore re-queues running jobs whose heartbeat is stale
// (the owning process died). Live workers keep heartbeats fresh.
type MigrationRecoveryStore interface {
	ReclaimInterruptedMigrations(ctx context.Context, staleBefore time.Time, limit int) (int, error)
}

// MigrationHeartbeatStore refreshes the liveness signal of a running job.
type MigrationHeartbeatStore interface {
	HeartbeatMigration(ctx context.Context, id uint64, workerID string) error
}

// MigrationFailureStore records a failure without touching the progress
// manifest (counters/verified keys must survive for resume and cancel cleanup).
type MigrationFailureStore interface {
	FailMigration(ctx context.Context, id uint64, lastError string) error
}

// MigrationQuotaLedger is the shared quota state between migrations and
// upload reservations. Every migration hold is keyed by migration ID and the
// release is idempotent: repeated cancel/retry finalization can never decrement
// reserved_bytes twice.
type MigrationQuotaLedger interface {
	ReserveMigrationQuota(ctx context.Context, migrationID, userID uint64, bytes int64) error
	ReleaseMigrationQuota(ctx context.Context, migrationID, userID uint64) error
}

type MigrationLocker interface {
	TryLock(context.Context, string, string, time.Duration) (bool, error)
	Unlock(context.Context, string, string) error
}
type MigrationLockRenewer interface {
	RenewLock(context.Context, string, string, time.Duration) error
}

// migrationControl is the in-process cancel signal for an asynchronously
// kicked run. The durable cancel flag is the cross-process/restart channel;
// this channel makes cancellation prompt inside the living process.
type migrationControl struct {
	signal chan struct{}
	once   sync.Once
}

func newMigrationControl() *migrationControl {
	return &migrationControl{signal: make(chan struct{})}
}

func (c *migrationControl) requestCancel() {
	if c == nil {
		return
	}
	c.once.Do(func() { close(c.signal) })
}

// MigrationService orchestrates the durable lifecycle of storage migrations.
type MigrationService struct {
	store         MigrationStore
	resolver      infra.StorageResolver
	mu            sync.Mutex
	running       map[uint64]bool
	controls      map[uint64]*migrationControl
	cutover       func(context.Context, uint64) error
	locker        MigrationLocker
	pairResolver  MigrationPairResolver
	typedResolver MigrationPairResolverWithTypes
	quota         MigrationQuotaLedger
	baseCtx       context.Context
	workerID      string
}

const maxMigrationObjectSize = 512 << 20

// Lock/heartbeat timing. The per-user lock TTL is short enough that a dead
// worker's lock expires quickly; the renewer/heartbeat tick every quarter of
// the TTL.
const (
	migrationLockTTL        = 60 * time.Second
	migrationLockRenewEvery = 15 * time.Second
	migrationHeartbeatEvery = 15 * time.Second
	// staleMigrationHeartbeat: a running job without a heartbeat for this long
	// is considered interrupted and re-queued by recovery.
	staleMigrationHeartbeat = 90 * time.Second
	migrationRecoveryBatch  = 50
)

func NewMigrationService(store MigrationStore, resolver infra.StorageResolver) *MigrationService {
	return &MigrationService{
		store:    store,
		resolver: resolver,
		running:  make(map[uint64]bool),
		controls: make(map[uint64]*migrationControl),
		baseCtx:  context.Background(),
		workerID: uuid.NewString(),
	}
}

// SetBaseContext sets the long-lived context used by asynchronous runs. It
// must NOT be the HTTP request context (which is cancelled when the response
// is sent); the app passes its process-lifetime context.
func (s *MigrationService) SetBaseContext(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.baseCtx = ctx
}

// SetWorkerID overrides the default per-process worker identifier (useful in
// tests and for stable log correlation).
func (s *MigrationService) SetWorkerID(id string) {
	if s != nil && id != "" {
		s.workerID = id
	}
}

func (s *MigrationService) SetCutover(fn func(context.Context, uint64) error) {
	if s != nil {
		s.cutover = fn
	}
}
func (s *MigrationService) SetLocker(locker MigrationLocker) {
	if s != nil {
		s.locker = locker
	}
}
func (s *MigrationService) SetPairResolver(resolver MigrationPairResolver) {
	if s != nil {
		s.pairResolver = resolver
	}
}
func (s *MigrationService) SetPairResolverWithTypes(resolver MigrationPairResolverWithTypes) {
	if s != nil {
		s.typedResolver = resolver
	}
}
func (s *MigrationService) SetQuota(quota MigrationQuotaLedger) {
	if s != nil {
		s.quota = quota
	}
}

// Get returns the durable migration record.
func (s *MigrationService) Get(ctx context.Context, id uint64) (MigrationRecord, error) {
	if s == nil || s.store == nil {
		return MigrationRecord{}, fmt.Errorf("migration store is not configured")
	}
	r, err := s.store.GetMigration(ctx, id)
	if err != nil {
		return MigrationRecord{}, fmt.Errorf("%w: %w", ErrMigrationNotFound, err)
	}
	return r, nil
}

// RecoverInterrupted re-queues running jobs whose heartbeat is stale (process
// restart / crash). Pass staleAfter <= 0 to reclaim every running job (used by
// tests that simulate a restart). Returns the number of reclaimed jobs.
func (s *MigrationService) RecoverInterrupted(ctx context.Context, staleAfter time.Duration) (int, error) {
	if s == nil || s.store == nil {
		return 0, fmt.Errorf("migration store is not configured")
	}
	rs, ok := s.store.(MigrationRecoveryStore)
	if !ok {
		return 0, nil
	}
	staleBefore := time.Now().Add(-staleAfter)
	if staleAfter <= 0 {
		staleBefore = time.Time{} // fake/real stores interpret zero as "all"
	}
	n, err := rs.ReclaimInterruptedMigrations(ctx, staleBefore, migrationRecoveryBatch)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		logger.Info("storage migration recovery: re-queued %d interrupted job(s)", n)
	}
	return n, nil
}

// RecoverAndProcess is the startup/worker entry point: reclaim stale running
// jobs (including cancel-intent jobs whose finalization was interrupted),
// then advance every pending/failed job.
func (s *MigrationService) RecoverAndProcess(ctx context.Context) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("migration processor is not configured")
	}
	if _, err := s.RecoverInterrupted(ctx, staleMigrationHeartbeat); err != nil {
		return err
	}
	return s.ProcessPending(ctx)
}

func (s *MigrationService) ProcessPending(ctx context.Context) error {
	if s == nil || s.store == nil || s.pairResolver == nil {
		return fmt.Errorf("migration processor is not configured")
	}
	jobs, err := s.store.ListPendingMigrations(ctx, 10)
	if err != nil {
		return err
	}
	var firstErr error
	for _, job := range jobs {
		source, target, resolveErr := s.pairResolver(ctx, job.UserID)
		if resolveErr != nil {
			if firstErr == nil {
				firstErr = resolveErr
			}
			continue
		}
		if runErr := s.Run(ctx, job.ID, job.UserID, source, target); runErr != nil {
			// Cancellation is an expected terminal outcome, not a worker fault.
			if !errors.Is(runErr, ErrMigrationCancelled) && firstErr == nil {
				firstErr = runErr
			}
		}
	}
	return firstErr
}

// Start creates a durable job and runs it synchronously (kept for the
// programmatic API and existing callers/tests). HTTP entry points use
// StartForUser/StartQueued so the request does not block on data movement.
func (s *MigrationService) Start(ctx context.Context, userID uint64, source, target infra.Storage) (MigrationRecord, error) {
	return s.StartWithTypes(ctx, userID, source, target, infra.BackendInternal, infra.BackendExternal)
}

func (s *MigrationService) StartWithTypes(ctx context.Context, userID uint64, source, target infra.Storage, sourceType, targetType infra.BackendType) (MigrationRecord, error) {
	if s == nil || s.store == nil {
		return MigrationRecord{}, fmt.Errorf("migration store is not configured")
	}
	record, err := s.store.CreateMigration(ctx, userID, sourceType, targetType)
	if err != nil {
		return MigrationRecord{}, s.mapCreateError(err)
	}
	if err := s.Run(ctx, record.ID, userID, source, target); err != nil && !errors.Is(err, ErrMigrationCancelled) {
		return record, err
	}
	return s.store.GetMigration(ctx, record.ID)
}

// StartForUser resolves the migration pair from the user's storage config,
// creates the durable queued job and kicks off asynchronous execution. The
// cron worker + startup recovery are the fallback if the kick cannot run.
func (s *MigrationService) StartForUser(ctx context.Context, userID uint64) (MigrationRecord, error) {
	if s == nil || s.store == nil {
		return MigrationRecord{}, fmt.Errorf("migration store is not configured")
	}
	if s.typedResolver == nil {
		return MigrationRecord{}, fmt.Errorf("%w: typed pair resolver is not wired", ErrMigrationConfig)
	}
	source, target, sourceType, targetType, err := s.typedResolver(ctx, userID)
	if err != nil {
		return MigrationRecord{}, fmt.Errorf("%w: %v", ErrMigrationConfig, err)
	}
	return s.StartQueued(ctx, userID, source, target, sourceType, targetType)
}

// StartQueued persists the job and schedules a background run. It returns the
// freshly created (typically pending) record.
func (s *MigrationService) StartQueued(ctx context.Context, userID uint64, source, target infra.Storage, sourceType, targetType infra.BackendType) (MigrationRecord, error) {
	if s == nil || s.store == nil {
		return MigrationRecord{}, fmt.Errorf("migration store is not configured")
	}
	record, err := s.store.CreateMigration(ctx, userID, sourceType, targetType)
	if err != nil {
		return MigrationRecord{}, s.mapCreateError(err)
	}
	// The response is the durable "queued" record. Execution progresses in
	// the background and is observed through Get; re-reading here could race
	// the kick's claim and report "running" for a freshly created job.
	s.kick(record.ID, userID, source, target)
	return record, nil
}

func (s *MigrationService) mapCreateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrMigrationActive) {
		return err
	}
	// Repository implementations wrap the sentinel; also recognise the legacy
	// plain-text conflict for fake stores.
	if msg := err.Error(); strings.Contains(msg, "already active") || strings.Contains(msg, "migration already") {
		return fmt.Errorf("%w: %v", ErrMigrationActive, err)
	}
	return err
}

// kick starts one detached run for a freshly queued job and registers its
// cancel control. The run context is derived from the process base context,
// never from the triggering HTTP request.
func (s *MigrationService) kick(id, userID uint64, source, target infra.Storage) {
	ctrl := newMigrationControl()
	s.mu.Lock()
	s.controls[id] = ctrl
	s.mu.Unlock()

	go func() {
		runCtx, cancel := context.WithCancel(s.baseCtx)
		defer cancel()
		_ = s.run(runCtx, id, userID, source, target, ctrl)
		s.mu.Lock()
		if cur := s.controls[id]; cur == ctrl {
			delete(s.controls, id)
		}
		s.mu.Unlock()
	}()
}

// Cancel requests cancellation of a migration. It is idempotent: cancelling an
// already cancelled/completed job is a successful no-op; repeated calls never
// release quota twice. For a running job the durable flag is set and the local
// runner is signalled; the runner cleans target objects (or finalizes the
// post-cutover state) before persisting "cancelled". If no local runner owns
// the job (queued/failed/another process), the request is finalized inline via
// the pair resolver; recovery covers the restarted-process case.
func (s *MigrationService) Cancel(ctx context.Context, id uint64) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("migration store is not configured")
	}
	rec, err := s.store.GetMigration(ctx, id)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMigrationNotFound, err)
	}
	switch rec.State {
	case MigrationCompleted, MigrationCancelled:
		// Terminal states are immutable from the cancel API; repeated cancel
		// is the required idempotent no-op.
		return nil
	}

	// Persist the cancel intent first — this is the source of truth that
	// survives races, restarts and process crashes.
	if cs, ok := s.store.(MigrationCancelStore); ok {
		rec, err = cs.RequestMigrationCancel(ctx, id)
		if err != nil {
			return err
		}
	} else if canceller, ok := s.store.(MigrationCanceller); ok {
		if rec.State == MigrationPending || rec.State == MigrationFailed {
			if cancelErr := canceller.CancelMigration(ctx, id); cancelErr != nil {
				if fresh, getErr := s.store.GetMigration(ctx, id); getErr == nil &&
					(fresh.State == MigrationCancelled || fresh.State == MigrationCompleted) {
					return nil
				}
				return cancelErr
			}
			return nil
		}
	}

	// Signal a runner living in this process.
	s.mu.Lock()
	ctrl := s.controls[id]
	active := s.running[id]
	s.mu.Unlock()
	if ctrl != nil {
		ctrl.requestCancel()
	}
	if active {
		// The owner performs cleanup + terminal transition.
		return nil
	}

	// No local owner: finalize now (queued/failed, or a job whose kick has
	// not registered yet — the durable flag makes the racing runner converge).
	return s.finalizeCancellationIdle(ctx, rec)
}

// finalizeCancellationIdle performs cancel cleanup without a live runner.
func (s *MigrationService) finalizeCancellationIdle(ctx context.Context, rec MigrationRecord) error {
	if rec.State == MigrationCancelled || rec.State == MigrationCompleted {
		return nil
	}
	var target infra.Storage
	if s.typedResolver != nil {
		_, t, _, _, err := s.typedResolver(ctx, rec.UserID)
		if err == nil {
			target = t
		}
	}
	if target == nil && s.pairResolver != nil {
		_, t, err := s.pairResolver(ctx, rec.UserID)
		if err == nil {
			target = t
		}
	}
	if target == nil && len(rec.VerifiedKeys) > 0 {
		// Never report cancelled while we cannot remove the objects this job
		// wrote to the target bucket. Leave the intent persisted for recovery.
		return fmt.Errorf("cannot clean %d migrated object(s): target resolver unavailable", len(rec.VerifiedKeys))
	}
	return s.cancelMigration(ctx, rec.ID, rec.UserID, target, &rec, false)
}

// CopyAndVerify performs only the data-plane phase. Source is not deleted and
// the active backend is not switched; this is the safe stage before DB commit.
func (s *MigrationService) CopyAndVerify(ctx context.Context, id uint64, userID uint64, source, target infra.Storage) (MigrationRecord, error) {
	if s == nil || source == nil || target == nil || userID == 0 {
		return MigrationRecord{}, fmt.Errorf("invalid migration")
	}
	objects, err := source.ListObjects(ctx, fmt.Sprintf("users/%d/", userID), infra.ListOptions{})
	if err != nil {
		return MigrationRecord{}, err
	}
	sort.Slice(objects.Objects, func(i, j int) bool { return objects.Objects[i].Key < objects.Objects[j].Key })
	record := MigrationRecord{ID: id, UserID: userID, State: MigrationRunning, Phase: MigrationPhaseCopy, Total: len(objects.Objects), UpdatedAt: time.Now()}
	for _, object := range objects.Objects {
		reader, info, err := source.GetObject(ctx, object.Key)
		if err != nil {
			record.State = MigrationFailed
			record.LastError = err.Error()
			return record, err
		}
		payload, err := io.ReadAll(io.LimitReader(reader, maxMigrationObjectSize+1))
		_ = reader.Close()
		if err != nil {
			record.State = MigrationFailed
			record.LastError = err.Error()
			return record, err
		}
		if int64(len(payload)) > maxMigrationObjectSize {
			err = fmt.Errorf("object exceeds migration size limit")
		} else {
			_, err = target.PutObject(ctx, object.Key, bytes.NewReader(payload), info.Size, infra.PutOptions{})
		}
		if err == nil {
			var check infra.ObjectInfo
			check, err = target.StatObject(ctx, object.Key)
			if err == nil && (check.Size != info.Size || (info.ETag != "" && check.ETag != "" && info.ETag != check.ETag)) {
				err = fmt.Errorf("target verification failed for %s", object.Key)
			}
		}
		if err != nil {
			record.State = MigrationFailed
			record.LastError = err.Error()
			return record, err
		}
		record.Copied++
		record.Verified++
		record.VerifiedKeys = append(record.VerifiedKeys, object.Key)
	}
	record.State = MigrationCompleted
	record.Phase = MigrationPhaseDone
	record.UpdatedAt = time.Now()
	return record, nil
}

// Run executes a migration synchronously in the caller's context. It is the
// durable, resumable pipeline: claim → lock → copy+verify (progress after each
// object) → cutover → delete source → completed. Cancellation is cooperative
// via the durable cancel flag / control signal / context.
func (s *MigrationService) Run(ctx context.Context, id uint64, userID uint64, source, target infra.Storage) error {
	return s.run(ctx, id, userID, source, target, nil)
}

func (s *MigrationService) run(ctx context.Context, id uint64, userID uint64, source, target infra.Storage, ctrl *migrationControl) error {
	if s == nil || source == nil || target == nil || userID == 0 {
		return fmt.Errorf("invalid migration")
	}

	s.mu.Lock()
	if s.running[id] {
		s.mu.Unlock()
		return fmt.Errorf("migration already running")
	}
	s.running[id] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.running, id); s.mu.Unlock() }()

	workerID := s.workerID
	lockToken := uuid.NewString()
	lockKey := fmt.Sprintf("storage:migration:user:%d", userID)
	if s.locker != nil {
		acquired, lockErr := s.locker.TryLock(ctx, lockKey, lockToken, migrationLockTTL)
		if lockErr != nil {
			return s.failRun(ctx, id, userID, lockErr)
		}
		if !acquired {
			return s.failRun(ctx, id, userID, fmt.Errorf("another migration is running for user"))
		}
		defer func() {
			if unlockErr := s.locker.Unlock(context.Background(), lockKey, lockToken); unlockErr != nil {
				logger.Warn("storage migration: failed to release lock %q: %v", lockKey, unlockErr, userID)
			}
		}()

		if renewer, ok := s.locker.(MigrationLockRenewer); ok {
			renewCtx, stopRenew := context.WithCancel(context.Background())
			defer stopRenew()
			go renewMigrationLock(renewCtx, renewer, lockKey, lockToken)
		}
	}

	// Durable claim: only pending/failed jobs are owned by this run. If the
	// cancel request won the race, converge into cancel finalization.
	if claimer, ok := s.store.(MigrationClaimStore); ok {
		claimedRec, claimed, claimErr := claimer.ClaimMigration(ctx, id, workerID)
		if claimErr != nil {
			return s.failRun(ctx, id, userID, claimErr)
		}
		if !claimed {
			current, getErr := s.store.GetMigration(ctx, id)
			if getErr == nil && current.State == MigrationCancelled {
				return ErrMigrationCancelled
			}
			// Another worker owns the row (e.g. recovery racing a live run).
			return fmt.Errorf("migration %d is already claimed by another worker", id)
		}
		workerID = claimedRec.WorkerID
	} else if s.store != nil {
		_ = s.store.UpdateMigration(ctx, MigrationRecord{ID: id, UserID: userID, State: MigrationRunning, WorkerID: workerID, Phase: MigrationPhaseCopy, UpdatedAt: time.Now()})
	}

	// Heartbeat liveness loop for restart detection.
	heartbeatStop := make(chan struct{})
	defer close(heartbeatStop)
	if hb, ok := s.store.(MigrationHeartbeatStore); ok {
		go heartbeatMigration(heartbeatStop, hb, id, workerID)
	}

	// A cancel intent may already be persisted before this run started.
	if s.userCancelRequested(ctx, id, ctrl) {
		return s.cancelMigration(ctx, id, userID, target, nil, false)
	}

	objects, err := source.ListObjects(ctx, fmt.Sprintf("users/%d/", userID), infra.ListOptions{})
	if err != nil {
		return s.failRun(ctx, id, userID, err)
	}
	sort.Slice(objects.Objects, func(i, j int) bool { return objects.Objects[i].Key < objects.Objects[j].Key })

	record := MigrationRecord{ID: id, UserID: userID, State: MigrationRunning, Phase: MigrationPhaseCopy, Total: len(objects.Objects), WorkerID: workerID, UpdatedAt: time.Now()}
	resumeFrom := 0
	verifiedKeys := make(map[string]struct{})
	if s.store != nil {
		if previous, loadErr := s.store.GetMigration(ctx, id); loadErr == nil {
			resumeFrom = previous.Verified
			record.VerifiedKeys = append(record.VerifiedKeys, previous.VerifiedKeys...)
			record.Copied = previous.Copied
			record.Verified = previous.Verified
			record.Deleted = previous.Deleted
			record.CancelRequested = previous.CancelRequested
			record.QuotaBytes = previous.QuotaBytes
			record.QuotaHeld = previous.QuotaHeld
			for _, key := range previous.VerifiedKeys {
				verifiedKeys[key] = struct{}{}
			}
			if resumeFrom > len(objects.Objects) {
				resumeFrom = 0
			}
			if previous.Phase != "" {
				record.Phase = previous.Phase
			}
		}
	}

	// Acquire the migration quota hold exactly once per execution lineage.
	// A resumed job whose hold is still marked held (crash after reserve) must
	// not add the bytes a second time.
	totalBytes := int64(0)
	for _, object := range objects.Objects {
		totalBytes += object.Size
	}
	if s.quota != nil && totalBytes > 0 && !record.QuotaHeld {
		if reserveErr := s.quota.ReserveMigrationQuota(ctx, id, userID, totalBytes); reserveErr != nil {
			return s.failRun(ctx, id, userID, fmt.Errorf("reserve migration quota: %w", reserveErr))
		}
		record.QuotaBytes = totalBytes
	}

	if s.store != nil {
		_ = s.store.UpdateMigration(ctx, record)
	}

	for index, object := range objects.Objects {
		// Shutdown/context cancellation aborts the attempt without marking
		// cancel intent: the durable row stays recoverable (failed/running).
		if err := ctx.Err(); err != nil {
			return s.failRun(ctx, id, userID, err)
		}
		if s.userCancelRequested(ctx, id, ctrl) {
			// Still in the copy phase: cutover has not happened, the source
			// is untouched and every target write is in the manifest → clean
			// the target and finish as cancelled.
			return s.cancelMigration(ctx, id, userID, target, &record, false)
		}

		if _, verified := verifiedKeys[object.Key]; verified || (len(verifiedKeys) == 0 && index < resumeFrom) {
			continue
		}
		reader, info, err := source.GetObject(ctx, object.Key)
		if err != nil {
			return s.failRun(ctx, id, userID, err)
		}
		limited := io.LimitReader(reader, maxMigrationObjectSize+1)
		payload, readErr := io.ReadAll(limited)
		_ = reader.Close()
		if readErr != nil {
			return s.failRun(ctx, id, userID, readErr)
		}
		if int64(len(payload)) > maxMigrationObjectSize || info.Size > maxMigrationObjectSize {
			return s.failRun(ctx, id, userID, fmt.Errorf("object %s exceeds migration size limit", object.Key))
		}
		copyErr := retryMigration(ctx, func() error {
			_, err := target.PutObject(ctx, object.Key, bytes.NewReader(payload), info.Size, infra.PutOptions{})
			return err
		})
		if copyErr != nil {
			return s.failRun(ctx, id, userID, copyErr)
		}
		var check infra.ObjectInfo
		check, err = target.StatObject(ctx, object.Key)
		if err != nil {
			err = retryMigration(ctx, func() error { var statErr error; check, statErr = target.StatObject(ctx, object.Key); return statErr })
		}
		if err != nil || check.Size != info.Size || (info.ETag != "" && check.ETag != "" && info.ETag != check.ETag) {
			if err == nil {
				err = fmt.Errorf("target verification failed for %s", object.Key)
			}
			return s.failRun(ctx, id, userID, err)
		}

		record.Copied = index + 1
		record.Verified = index + 1
		record.VerifiedKeys = append(record.VerifiedKeys, object.Key)
		verifiedKeys[object.Key] = struct{}{}
		record.UpdatedAt = time.Now()

		if s.store != nil {
			if err := s.store.UpdateMigration(ctx, record); err != nil {
				return s.failRun(ctx, id, userID, err)
			}
		}
	}

	// Cancel arriving in the tiny window after the last copy and before the
	// cutover is still safe to honor with target cleanup.
	if s.userCancelRequested(ctx, id, ctrl) {
		return s.cancelMigration(ctx, id, userID, target, &record, false)
	}

	// ── Cutover: the commit point. After this succeeds the target is the
	// active backend; cancellation can no longer roll the data move back. ──
	record.Phase = MigrationPhaseFinalize
	record.UpdatedAt = time.Now()
	if s.store != nil {
		_ = s.store.UpdateMigration(ctx, record)
	}
	if s.cutover != nil {
		if err := s.cutover(ctx, userID); err != nil {
			return s.failRun(ctx, id, userID, fmt.Errorf("backend cutover failed: %w", err))
		}
	}

	// ── Source cleanup (best-effort garbage collection of the old backend).
	// Deletes are idempotent and the manifest drives resume after restart. ──
	record.Phase = MigrationPhaseCleanup
	record.UpdatedAt = time.Now()
	if s.store != nil {
		_ = s.store.UpdateMigration(ctx, record)
	}
	for index, object := range objects.Objects {
		if err := ctx.Err(); err != nil {
			return s.failRun(ctx, id, userID, err)
		}
		if err := retryMigration(ctx, func() error { return source.DeleteObject(ctx, object.Key) }); err != nil {
			return s.failRun(ctx, id, userID, err)
		}
		record.Deleted = index + 1
		record.UpdatedAt = time.Now()
		if s.store != nil {
			if err := s.store.UpdateMigration(ctx, record); err != nil {
				return s.failRun(ctx, id, userID, err)
			}
		}
	}

	// Migration fully applied and cut over. Release the transient hold and
	// persist the terminal state exactly once.
	s.releaseQuotaBestEffort(ctx, id, userID)
	record.State = MigrationCompleted
	record.Phase = MigrationPhaseDone
	record.CancelRequested = false
	record.UpdatedAt = time.Now()
	if terminal, ok := s.store.(MigrationTerminalStore); ok {
		if err := terminal.CompleteMigration(ctx, record); err != nil {
			return s.failRun(ctx, id, userID, err)
		}
	} else if s.store != nil {
		if err := s.store.UpdateMigration(ctx, record); err != nil {
			return err
		}
	}
	return nil
}

// cancelMigration removes every object this job wrote to the target (the
// persisted manifest), releases the migration quota hold exactly once and
// only then marks the job cancelled. When cutoverDone is true the target is
// already the active backend, so its objects are the migrated data and must be
// kept; the caller decides the terminal state (the run finishes cleanup).
func (s *MigrationService) cancelMigration(ctx context.Context, id, userID uint64, target infra.Storage, rec *MigrationRecord, cutoverDone bool) error {
	if rec == nil {
		loaded, err := s.store.GetMigration(ctx, id)
		if err != nil {
			return err
		}
		rec = &loaded
	}

	if !cutoverDone && target != nil && len(rec.VerifiedKeys) > 0 {
		if cleanupErr := s.cleanupTargetObjects(ctx, target, rec.VerifiedKeys); cleanupErr != nil {
			// Stay non-terminal (failed + cancel intent). Recovery or a
			// repeated cancel retries the cleanup; never claim cancelled with
			// residue in the bucket.
			return s.failRun(ctx, id, userID, fmt.Errorf("cancel cleanup failed: %w", cleanupErr))
		}
	}

	s.releaseQuotaBestEffort(ctx, id, userID)

	rec.State = MigrationCancelled
	rec.Phase = MigrationPhaseDone
	rec.CancelRequested = true
	rec.LastError = ""
	rec.UpdatedAt = time.Now()
	if terminal, ok := s.store.(MigrationTerminalStore); ok {
		if err := terminal.MarkMigrationCancelled(ctx, *rec); err != nil {
			return s.failRun(ctx, id, userID, err)
		}
	} else if s.store != nil {
		if err := s.store.UpdateMigration(ctx, *rec); err != nil {
			return err
		}
	}
	logger.Info("storage migration %d for user %d cancelled (cleaned_keys=%d)", id, userID, len(rec.VerifiedKeys))
	return ErrMigrationCancelled
}

// cleanupTargetObjects deletes the manifest keys from the target bucket.
// Object deletion is idempotent for S3/MinIO and the in-memory fakes.
func (s *MigrationService) cleanupTargetObjects(ctx context.Context, target infra.Storage, keys []string) error {
	for _, key := range keys {
		key := key
		if err := retryMigration(ctx, func() error { return target.DeleteObject(ctx, key) }); err != nil {
			return fmt.Errorf("delete target object %s: %w", key, err)
		}
	}
	return nil
}

func (s *MigrationService) userCancelRequested(ctx context.Context, id uint64, ctrl *migrationControl) bool {
	if ctrl != nil {
		select {
		case <-ctrl.signal:
			return true
		default:
		}
	}
	if s.store == nil {
		return false
	}
	rec, err := s.store.GetMigration(ctx, id)
	if err != nil {
		return false
	}
	return rec.CancelRequested
}

func (s *MigrationService) releaseQuotaBestEffort(ctx context.Context, id, userID uint64) {
	if s.quota == nil {
		return
	}
	if err := s.quota.ReleaseMigrationQuota(ctx, id, userID); err != nil {
		logger.Warn("storage migration %d: release quota hold failed (idempotent retry via recovery/cancel): %v", id, err)
	}
}

// failRun records the failure and releases the migration's quota hold so a
// failed (retryable) job never leaks reserved bytes. The durable cancel intent
// is preserved: if the failure happened during cancel finalization, recovery
// will retry the cancel path.
func (s *MigrationService) failRun(ctx context.Context, id, userID uint64, err error) error {
	if s.quota != nil {
		s.releaseQuotaBestEffort(ctx, id, userID)
	}
	return s.fail(ctx, id, err)
}

func retryMigration(ctx context.Context, operation func() error) error {
	// Временные сетевые ошибки повторяем с небольшим линейным backoff.
	// Отмена context немедленно прекращает ожидание и retry.
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = operation(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

func renewMigrationLock(ctx context.Context, locker MigrationLockRenewer, key, token string) {
	ticker := time.NewTicker(migrationLockRenewEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if locker.RenewLock(ctx, key, token, migrationLockTTL) != nil {
				return
			}
		}
	}
}

func heartbeatMigration(stop <-chan struct{}, hb MigrationHeartbeatStore, id uint64, workerID string) {
	ticker := time.NewTicker(migrationHeartbeatEvery)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = hb.HeartbeatMigration(ctx, id, workerID)
			cancel()
		}
	}
}

// fail records an error in the durable store so an operator can see the reason
// and retry the migration after fixing the problem. When the store supports a
// targeted failure update, the progress manifest is preserved for resume and
// cancel cleanup.
func (s *MigrationService) fail(ctx context.Context, id uint64, err error) error {
	if s.store != nil {
		if fs, ok := s.store.(MigrationFailureStore); ok {
			_ = fs.FailMigration(ctx, id, err.Error())
		} else {
			_ = s.store.UpdateMigration(ctx, MigrationRecord{ID: id, State: MigrationFailed, LastError: err.Error(), UpdatedAt: time.Now()})
		}
	}
	return err
}
