package storageusecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	infra "air_orchestrator/internal/infrastructure/storage"
)

// ────────────────────────────── fakes ──────────────────────────────

// lifeBackend is an in-memory Storage with instrumentation and optional
// per-key put failures / blocking gates.
type lifeBackend struct {
	mu        sync.Mutex
	objects   map[string][]byte
	putOrder  []string
	putCounts map[string]int
	failPut   bool
}

func newLifeBackend(objs map[string][]byte) *lifeBackend {
	if objs == nil {
		objs = map[string][]byte{}
	}
	return &lifeBackend{objects: objs, putCounts: map[string]int{}}
}

func (m *lifeBackend) PutObject(_ context.Context, key string, r io.Reader, _ int64, _ infra.PutOptions) (infra.ObjectInfo, error) {
	if m.failPut {
		return infra.ObjectInfo{}, io.ErrClosedPipe
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return infra.ObjectInfo{}, err
	}
	m.mu.Lock()
	m.objects[key] = b
	m.putOrder = append(m.putOrder, key)
	m.putCounts[key]++
	m.mu.Unlock()
	return infra.ObjectInfo{Key: key, Size: int64(len(b))}, nil
}
func (m *lifeBackend) GetObject(_ context.Context, key string) (io.ReadCloser, infra.ObjectInfo, error) {
	m.mu.Lock()
	b, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return nil, infra.ObjectInfo{}, io.EOF
	}
	return io.NopCloser(bytes.NewReader(b)), infra.ObjectInfo{Key: key, Size: int64(len(b))}, nil
}
func (m *lifeBackend) DeleteObject(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}
func (m *lifeBackend) ListObjects(_ context.Context, prefix string, _ infra.ListOptions) (infra.ListResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var r infra.ListResult
	for k, b := range m.objects {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			r.Objects = append(r.Objects, infra.ObjectInfo{Key: k, Size: int64(len(b))})
		}
	}
	return r, nil
}
func (m *lifeBackend) StatObject(_ context.Context, key string) (infra.ObjectInfo, error) {
	m.mu.Lock()
	b, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return infra.ObjectInfo{}, io.EOF
	}
	return infra.ObjectInfo{Key: key, Size: int64(len(b))}, nil
}
func (m *lifeBackend) PresignedGetURL(context.Context, string, time.Duration) (string, error) {
	return "https://fake/presigned-get", nil
}
func (m *lifeBackend) snapshot() map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]byte, len(m.objects))
	for k, v := range m.objects {
		out[k] = append([]byte(nil), v...)
	}
	return out
}
func (m *lifeBackend) hasKey(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok
}
func (m *lifeBackend) putCount(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.putCounts[key]
}

// gateBackend blocks PutObject for blockKey until release is closed, and
// signals entered when the gated write is reached.
type gateBackend struct {
	*lifeBackend
	blockKey  string
	entered   chan struct{}
	release   chan struct{}
	enterOnce sync.Once
}

func newGateBackend(inner *lifeBackend, blockKey string) *gateBackend {
	return &gateBackend{
		lifeBackend: inner,
		blockKey:    blockKey,
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
}

func (g *gateBackend) PutObject(ctx context.Context, key string, r io.Reader, size int64, opts infra.PutOptions) (infra.ObjectInfo, error) {
	if key == g.blockKey {
		g.enterOnce.Do(func() { close(g.entered) })
		select {
		case <-g.release:
		case <-ctx.Done():
			return infra.ObjectInfo{}, ctx.Err()
		}
	}
	return g.lifeBackend.PutObject(ctx, key, r, size, opts)
}

// lifeStore is a mutex-protected in-memory implementation of every
// MigrationStore capability the service uses.
type lifeStore struct {
	mu       sync.Mutex
	records  map[uint64]MigrationRecord
	nextID   uint64
	reclaimN int
}

func newLifeStore() *lifeStore {
	return &lifeStore{records: map[uint64]MigrationRecord{}, nextID: 1}
}

func (s *lifeStore) seed(r MigrationRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.ID == 0 {
		r.ID = s.nextID
		s.nextID++
	}
	if r.VerifiedKeys == nil {
		r.VerifiedKeys = []string{}
	}
	s.records[r.ID] = r
	if r.ID >= s.nextID {
		s.nextID = r.ID + 1
	}
}

func (s *lifeStore) CreateMigration(_ context.Context, userID uint64, src, tgt infra.BackendType) (MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		if r.UserID == userID && (r.State == MigrationPending || r.State == MigrationRunning) {
			return MigrationRecord{}, fmt.Errorf("%w: migration %d already active", ErrMigrationActive, r.ID)
		}
	}
	id := s.nextID
	s.nextID++
	r := MigrationRecord{ID: id, UserID: userID, State: MigrationPending, SourceType: src, TargetType: tgt, VerifiedKeys: []string{}, UpdatedAt: time.Now()}
	s.records[id] = r
	return r, nil
}

func (s *lifeStore) UpdateMigration(_ context.Context, r MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.records[r.ID]
	if r.VerifiedKeys == nil {
		r.VerifiedKeys = prev.VerifiedKeys
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = time.Now()
	}
	s.records[r.ID] = r
	return nil
}

func (s *lifeStore) GetMigration(_ context.Context, id uint64) (MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return MigrationRecord{}, fmt.Errorf("migration %d not found", id)
	}
	if r.VerifiedKeys != nil {
		r.VerifiedKeys = append([]string(nil), r.VerifiedKeys...)
	}
	return r, nil
}

func (s *lifeStore) ListPendingMigrations(_ context.Context, _ int) ([]MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []MigrationRecord
	for _, r := range s.records {
		if r.State == MigrationPending || r.State == MigrationFailed {
			out = append(out, r)
		}
	}
	sortRecordsByID(out)
	return out, nil
}

func sortRecordsByID(rs []MigrationRecord) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rs[j-1].ID > rs[j].ID; j-- {
			rs[j-1], rs[j] = rs[j], rs[j-1]
		}
	}
}

func (s *lifeStore) RequestMigrationCancel(_ context.Context, id uint64) (MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return MigrationRecord{}, fmt.Errorf("migration %d not found", id)
	}
	if r.State == MigrationPending || r.State == MigrationRunning || r.State == MigrationFailed {
		r.CancelRequested = true
		s.records[id] = r
	}
	return r, nil
}

func (s *lifeStore) ClaimMigration(_ context.Context, id uint64, workerID string) (MigrationRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return MigrationRecord{}, false, fmt.Errorf("migration %d not found", id)
	}
	if r.State == MigrationPending || r.State == MigrationFailed {
		r.State = MigrationRunning
		r.WorkerID = workerID
		r.UpdatedAt = time.Now()
		s.records[id] = r
		return r, true, nil
	}
	return r, false, nil
}

func (s *lifeStore) MarkMigrationCancelled(_ context.Context, r MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.records[r.ID]
	r.State = MigrationCancelled
	r.CancelRequested = true
	if r.VerifiedKeys == nil {
		r.VerifiedKeys = cur.VerifiedKeys
	}
	s.records[r.ID] = r
	return nil
}

func (s *lifeStore) CompleteMigration(_ context.Context, r MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.State = MigrationCompleted
	r.CancelRequested = false
	s.records[r.ID] = r
	return nil
}

func (s *lifeStore) ReclaimInterruptedMigrations(_ context.Context, _ time.Time, _ int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, r := range s.records {
		if r.State == MigrationRunning {
			r.State = MigrationPending
			r.WorkerID = ""
			s.records[id] = r
			n++
		}
	}
	s.reclaimN += n
	return n, nil
}

func (s *lifeStore) HeartbeatMigration(_ context.Context, _ uint64, _ string) error { return nil }

func (s *lifeStore) FailMigration(_ context.Context, id uint64, lastError string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	r.State = MigrationFailed
	r.LastError = lastError
	s.records[id] = r
	return nil
}

func (s *lifeStore) snapshotAll() []MigrationRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MigrationRecord, 0, len(s.records))
	for _, r := range s.records {
		out = append(out, r)
	}
	sortRecordsByID(out)
	return out
}

// lifeQuota is the shared quota ledger fake: upload reservations and migration
// holds share one reserved counter, with per-migration idempotent hold state.
type lifeQuota struct {
	mu            sync.Mutex
	quotaLimit    int64
	used          int64
	reserved      int64
	holds         map[uint64]int64
	reserveCalls  int
	releaseCalls  int
	releaseErrors int
}

func newLifeQuota(limit, used int64) *lifeQuota {
	return &lifeQuota{quotaLimit: limit, used: used, holds: map[uint64]int64{}}
}

func (q *lifeQuota) StorageQuota(_ context.Context, _ uint64) (uint64, uint64, uint64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return uint64(q.quotaLimit), uint64(q.used), uint64(q.reserved), nil
}

func (q *lifeQuota) ReserveStorage(_ context.Context, _ uint64, size int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reserved += size
	return nil
}
func (q *lifeQuota) CommitStorage(_ context.Context, _ uint64, size int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.reserved < size {
		return errors.New("reservation not found")
	}
	q.reserved -= size
	q.used += size
	return nil
}
func (q *lifeQuota) ReleaseStorage(_ context.Context, _ uint64, size int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reserved -= size
	if q.reserved < 0 {
		q.reserved = 0
	}
	return nil
}
func (q *lifeQuota) ListReservedUsers(_ context.Context) ([]uint64, error) { return nil, nil }

func (q *lifeQuota) ReserveMigrationQuota(_ context.Context, migrationID, _ uint64, bytes int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.holds[migrationID]; ok {
		return nil // idempotent
	}
	q.holds[migrationID] = bytes
	q.reserved += bytes
	q.reserveCalls++
	return nil
}

func (q *lifeQuota) ReleaseMigrationQuota(_ context.Context, migrationID, _ uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.releaseCalls++
	b, ok := q.holds[migrationID]
	if !ok {
		return nil // already released — no double decrement
	}
	delete(q.holds, migrationID)
	q.reserved -= b
	if q.reserved < 0 {
		q.reserved = 0
	}
	return nil
}

func (q *lifeQuota) snapshot() (used, reserved int64, holds int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used, q.reserved, len(q.holds)
}

// lifeLocker is an in-memory per-user lock.
type lifeLocker struct {
	mu   sync.Mutex
	held map[string]string
}

func newLifeLocker() *lifeLocker { return &lifeLocker{held: map[string]string{}} }

func (l *lifeLocker) TryLock(_ context.Context, key, token string, _ time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if owner, ok := l.held[key]; ok && owner != token {
		return false, nil
	}
	l.held[key] = token
	return true, nil
}
func (l *lifeLocker) Unlock(_ context.Context, key, token string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[key] == token {
		delete(l.held, key)
	}
	return nil
}
func (l *lifeLocker) RenewLock(_ context.Context, key, token string, _ time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[key] != token {
		return fmt.Errorf("lock ownership lost")
	}
	return nil
}

// ────────────────────────────── helpers ──────────────────────────────

func lifeObjects() map[string][]byte {
	return map[string][]byte{
		"users/7/a.txt": []byte("aaa"),
		"users/7/b.txt": []byte("bbbb"),
		"users/7/c.txt": []byte("ccccc"),
	}
}

func newLifeService(store *lifeStore, quota *lifeQuota, locker MigrationLocker) *MigrationService {
	svc := NewMigrationService(store, nil)
	svc.SetWorkerID("test-worker")
	svc.SetBaseContext(context.Background())
	if quota != nil {
		svc.SetQuota(quota)
	}
	if locker != nil {
		svc.SetLocker(locker)
	}
	svc.SetPairResolverWithTypes(func(_ context.Context, _ uint64) (infra.Storage, infra.Storage, infra.BackendType, infra.BackendType, error) {
		return nil, nil, infra.BackendInternal, infra.BackendExternal, nil
	})
	return svc
}

// waitForRecord polls the store until the predicate holds or the timeout elapses.
func waitForRecord(t *testing.T, store *lifeStore, id uint64, pred func(MigrationRecord) bool, timeout time.Duration) MigrationRecord {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last MigrationRecord
	for time.Now().Before(deadline) {
		r, err := store.GetMigration(context.Background(), id)
		if err == nil {
			last = r
			if pred(r) {
				return r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for migration %d; last=%+v", id, last)
	return last
}

// ────────────────────────────── path 1: normal completion ──────────────────────────────

func TestLifecycleHappyPathCompletes(t *testing.T) {
	src := newLifeBackend(lifeObjects())
	dst := newLifeBackend(map[string][]byte{})
	store := newLifeStore()
	quota := newLifeQuota(1<<30, 12) // 12 bytes already committed in source
	svc := newLifeService(store, quota, newLifeLocker())
	svc.SetPairResolver(func(context.Context, uint64) (infra.Storage, infra.Storage, error) { return src, dst, nil })
	cutoverCalls := 0
	svc.SetCutover(func(context.Context, uint64) error { cutoverCalls++; return nil })

	rec, err := svc.StartWithTypes(context.Background(), 7, src, dst, infra.BackendInternal, infra.BackendExternal)
	if err != nil {
		t.Fatalf("StartWithTypes: %v", err)
	}
	if rec.State != MigrationCompleted {
		t.Fatalf("state=%s want completed (last_error=%q)", rec.State, rec.LastError)
	}
	if rec.Verified != 3 || rec.Copied != 3 || rec.Deleted != 3 || rec.Total != 3 {
		t.Fatalf("progress=%+v", rec)
	}
	if len(src.snapshot()) != 0 {
		t.Fatalf("source not cleaned: %v", src.snapshot())
	}
	if got := dst.snapshot(); len(got) != 3 {
		t.Fatalf("target should hold 3 objects, got %v", got)
	}
	if cutoverCalls != 1 {
		t.Fatalf("cutover calls=%d want 1", cutoverCalls)
	}
	_, reserved, holds := quota.snapshot()
	if reserved != 0 || holds != 0 {
		t.Fatalf("migration quota hold leaked: reserved=%d holds=%d", reserved, holds)
	}
	if quota.releaseCalls != 1 {
		t.Fatalf("release calls=%d want exactly 1", quota.releaseCalls)
	}
}

// ────────────────────────────── path 2: cancel during copy ──────────────────────────────

func TestLifecycleCancelCleansTargetAndIsIdempotent(t *testing.T) {
	src := newLifeBackend(lifeObjects())
	dst := newLifeBackend(map[string][]byte{})
	gate := newGateBackend(dst, "users/7/b.txt")
	store := newLifeStore()
	quota := newLifeQuota(1<<30, 12)
	svc := newLifeService(store, quota, newLifeLocker())
	svc.SetPairResolverWithTypes(func(context.Context, uint64) (infra.Storage, infra.Storage, infra.BackendType, infra.BackendType, error) {
		return src, gate, infra.BackendInternal, infra.BackendExternal, nil
	})

	rec, err := svc.StartQueued(context.Background(), 7, src, gate, infra.BackendInternal, infra.BackendExternal)
	if err != nil {
		t.Fatalf("StartQueued: %v", err)
	}
	id := rec.ID

	// Wait until the first object is copied+verified and the gated second
	// write is in flight.
	waitForRecord(t, store, id, func(r MigrationRecord) bool { return r.Verified >= 1 }, 5*time.Second)
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("gated Put for b was never reached")
	}

	// Cancel twice: the second call must be a successful idempotent no-op.
	if err := svc.Cancel(context.Background(), id); err != nil {
		t.Fatalf("first Cancel: %v", err)
	}
	if err := svc.Cancel(context.Background(), id); err != nil {
		t.Fatalf("second Cancel (idempotent): %v", err)
	}

	// Let the in-flight gated write finish; the runner then observes the cancel
	// at the next safe point and cleans the manifest objects from target.
	close(gate.release)

	final := waitForRecord(t, store, id, func(r MigrationRecord) bool { return r.State == MigrationCancelled }, 5*time.Second)
	if !final.CancelRequested {
		t.Fatal("cancelled record must retain cancel_requested=true")
	}
	// No migration object may remain in the target bucket.
	if got := dst.snapshot(); len(got) != 0 {
		t.Fatalf("target bucket has leftover migration objects after cancel: %v", got)
	}
	// Source is untouched in the copy phase.
	if len(src.snapshot()) != 3 {
		t.Fatalf("source must remain intact after copy-phase cancel, got %d objects", len(src.snapshot()))
	}
	_, reserved, holds := quota.snapshot()
	if reserved != 0 || holds != 0 {
		t.Fatalf("quota hold not released after cancel: reserved=%d holds=%d", reserved, holds)
	}
	if quota.releaseCalls != 1 {
		t.Fatalf("quota released %d times, want exactly 1 (duplicate cancel must not double-release)", quota.releaseCalls)
	}

	// Repeated cancel on the terminal job stays a no-op and does not touch quota.
	if err := svc.Cancel(context.Background(), id); err != nil {
		t.Fatalf("terminal Cancel: %v", err)
	}
	if quota.releaseCalls != 1 {
		t.Fatalf("repeat cancel caused another release: calls=%d", quota.releaseCalls)
	}
}

// ────────────────────────────── path 3: restart recovery ──────────────────────────────

func TestLifecycleRestartResumesInterruptedJob(t *testing.T) {
	src := newLifeBackend(lifeObjects())
	// The crashed process had already copied+verified key a into target.
	dst := newLifeBackend(map[string][]byte{"users/7/a.txt": []byte("aaa")})
	store := newLifeStore()
	quota := newLifeQuota(1<<30, 12+3)
	// Simulate a job left in "running" by a killed process, with its hold active.
	store.seed(MigrationRecord{
		ID: 1, UserID: 7, State: MigrationRunning, Phase: MigrationPhaseCopy,
		Total: 3, Copied: 1, Verified: 1,
		VerifiedKeys: []string{"users/7/a.txt"},
		QuotaBytes:   12, QuotaHeld: true,
	})
	quota.holds[1] = 12
	quota.reserved = 12

	// A brand-new service instance = the restarted process.
	svc := newLifeService(store, quota, newLifeLocker())
	svc.SetPairResolver(func(context.Context, uint64) (infra.Storage, infra.Storage, error) { return src, dst, nil })
	svc.SetCutover(func(context.Context, uint64) error { return nil })

	reclaimed, err := svc.RecoverInterrupted(context.Background(), 0)
	if err != nil || reclaimed != 1 {
		t.Fatalf("RecoverInterrupted reclaimed=%d err=%v", reclaimed, err)
	}
	if err := svc.RecoverAndProcess(context.Background()); err != nil {
		t.Fatalf("RecoverAndProcess: %v", err)
	}

	r, err := store.GetMigration(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != MigrationCompleted {
		t.Fatalf("after restart state=%s last_error=%q", r.State, r.LastError)
	}
	if r.Verified != 3 {
		t.Fatalf("verified=%d want 3 (resume must continue from manifest)", r.Verified)
	}
	if len(dst.snapshot()) != 3 {
		t.Fatalf("target=%v want all 3 objects", dst.snapshot())
	}
	if len(src.snapshot()) != 0 {
		t.Fatalf("source should be cleaned after resumed completion: %v", src.snapshot())
	}
	_, reserved, holds := quota.snapshot()
	if reserved != 0 || holds != 0 {
		t.Fatalf("hold leaked across restart completion: reserved=%d holds=%d", reserved, holds)
	}
	// The resumed run must not re-add the hold that was already active.
	if quota.reserveCalls != 0 {
		t.Fatalf("resume re-acquired the hold %d time(s)", quota.reserveCalls)
	}
}

func TestLifecycleRestartDuringCancelFinalizesCleanup(t *testing.T) {
	src := newLifeBackend(lifeObjects())
	// Crashed during cancel cleanup: keys a,b are in target, flag is set.
	dst := newLifeBackend(map[string][]byte{
		"users/7/a.txt": []byte("aaa"),
		"users/7/b.txt": []byte("bbbb"),
	})
	store := newLifeStore()
	quota := newLifeQuota(1<<30, 12)
	store.seed(MigrationRecord{
		ID: 9, UserID: 7, State: MigrationRunning, Phase: MigrationPhaseCopy,
		Total: 3, Copied: 2, Verified: 2, CancelRequested: true,
		VerifiedKeys: []string{"users/7/a.txt", "users/7/b.txt"},
		QuotaBytes:   7, QuotaHeld: true,
	})
	quota.holds[9] = 7
	quota.reserved = 7

	svc := newLifeService(store, quota, newLifeLocker())
	svc.SetPairResolver(func(context.Context, uint64) (infra.Storage, infra.Storage, error) { return src, dst, nil })

	if err := svc.RecoverAndProcess(context.Background()); err != nil {
		t.Fatalf("RecoverAndProcess: %v", err)
	}
	r, _ := store.GetMigration(context.Background(), 9)
	if r.State != MigrationCancelled {
		t.Fatalf("state=%s want cancelled (err=%q)", r.State, r.LastError)
	}
	if len(dst.snapshot()) != 0 {
		t.Fatalf("target residue after restart-cancel: %v", dst.snapshot())
	}
	_, reserved, holds := quota.snapshot()
	if reserved != 0 || holds != 0 {
		t.Fatalf("quota not released: reserved=%d holds=%d", reserved, holds)
	}
	if quota.releaseCalls != 1 {
		t.Fatalf("release calls=%d want 1", quota.releaseCalls)
	}
	// Idempotent cancel from the new process.
	if err := svc.Cancel(context.Background(), 9); err != nil {
		t.Fatalf("repeat cancel: %v", err)
	}
	if quota.releaseCalls != 1 {
		t.Fatalf("repeat cancel double-released: calls=%d", quota.releaseCalls)
	}
}

// ────────────────────────────── path 4: concurrent initiation ──────────────────────────────

func TestLifecycleConcurrentStartOnlyOneActive(t *testing.T) {
	src := newLifeBackend(lifeObjects())
	dst := newLifeBackend(map[string][]byte{})
	gate := newGateBackend(dst, "users/7/a.txt")
	store := newLifeStore()
	quota := newLifeQuota(1<<30, 12)
	svc := newLifeService(store, quota, newLifeLocker())
	svc.SetPairResolverWithTypes(func(context.Context, uint64) (infra.Storage, infra.Storage, infra.BackendType, infra.BackendType, error) {
		return src, gate, infra.BackendInternal, infra.BackendExternal, nil
	})

	first, err := svc.StartQueued(context.Background(), 7, src, gate, infra.BackendInternal, infra.BackendExternal)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	<-gate.entered

	// Second concurrent initiation for the same user must be explicitly rejected.
	_, err = svc.StartQueued(context.Background(), 7, src, dst, infra.BackendInternal, infra.BackendExternal)
	if !errors.Is(err, ErrMigrationActive) {
		t.Fatalf("second start err=%v want ErrMigrationActive", err)
	}

	// A third attempt after the first job is still running is also rejected.
	_, err = svc.StartForUser(context.Background(), 7)
	if !errors.Is(err, ErrMigrationActive) {
		t.Fatalf("StartForUser concurrent err=%v want ErrMigrationActive", err)
	}

	close(gate.release)
	waitForRecord(t, store, first.ID, func(r MigrationRecord) bool { return r.State == MigrationCompleted }, 5*time.Second)

	rows := store.snapshotAll()
	if len(rows) != 1 {
		t.Fatalf("expected exactly 1 migration row, got %d: %+v", len(rows), rows)
	}
	if len(dst.snapshot()) != 3 {
		t.Fatalf("migration did not complete cleanly: dst=%v", dst.snapshot())
	}
}

func TestLifecycleSameJobRunSingleFlights(t *testing.T) {
	src := newLifeBackend(lifeObjects())
	dst := newLifeBackend(map[string][]byte{})
	store := newLifeStore()
	store.seed(MigrationRecord{ID: 1, UserID: 7, State: MigrationPending, VerifiedKeys: []string{}})
	svc := newLifeService(store, nil, nil)

	errCh := make(chan error, 2)
	go func() { errCh <- svc.Run(context.Background(), 1, 7, src, dst) }()
	// Give the first run a moment to register its in-process flight.
	time.Sleep(10 * time.Millisecond)
	go func() { errCh <- svc.Run(context.Background(), 1, 7, src, dst) }()

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil && !containsText(err.Error(), "migration already running") && !containsText(err.Error(), "already claimed") {
			t.Fatalf("unexpected run error: %v", err)
		}
	}
	r, _ := store.GetMigration(context.Background(), 1)
	if r.State != MigrationCompleted {
		t.Fatalf("state=%s want completed", r.State)
	}
}

func containsText(s, sub string) bool {
	return len(s) >= len(sub) && bytes.Contains([]byte(s), []byte(sub))
}

// ────────────────────────────── quota sharing with uploads ──────────────────────────────

func TestLifecycleMigrationHoldSharesQuotaWithUploads(t *testing.T) {
	src := newLifeBackend(lifeObjects()) // total 12 bytes
	dst := newLifeBackend(map[string][]byte{})
	gate := newGateBackend(dst, "users/7/c.txt")
	store := newLifeStore()
	quota := newLifeQuota(1<<30, 12)
	cache := newMockCache()
	resSvc := NewReservationService(cache, nil, quota)
	resSvc.setHealthy(true)

	svc := newLifeService(store, quota, nil)
	svc.SetPairResolverWithTypes(func(context.Context, uint64) (infra.Storage, infra.Storage, infra.BackendType, infra.BackendType, error) {
		return src, gate, infra.BackendInternal, infra.BackendExternal, nil
	})

	rec, err := svc.StartQueued(context.Background(), 7, src, gate, infra.BackendInternal, infra.BackendExternal)
	if err != nil {
		t.Fatal(err)
	}
	id := rec.ID
	<-gate.entered

	// Migration hold covers the full source batch (12 bytes).
	_, reserved, holds := quota.snapshot()
	if reserved != 12 || holds != 1 {
		t.Fatalf("migration hold: reserved=%d holds=%d want 12/1", reserved, holds)
	}

	// A new presigned upload reservation during migration is accounted on top.
	resID, _, err := resSvc.ReserveWithIdempotency(context.Background(), 7, "users/7/new-upload.txt", 128, "idem-1", time.Minute)
	if err != nil {
		t.Fatalf("reserve during migration: %v", err)
	}
	_, reserved, _ = quota.snapshot()
	if reserved != 140 { // 12 migration + 128 upload
		t.Fatalf("reserved=%d want 140 (migration + upload)", reserved)
	}
	// Duplicate idempotent reservation must not deduct again.
	resID2, _, err := resSvc.ReserveWithIdempotency(context.Background(), 7, "users/7/new-upload.txt", 128, "idem-1", time.Minute)
	if err != nil || resID2 != resID {
		t.Fatalf("idempotent retry mismatch id=%q id2=%q err=%v", resID, resID2, err)
	}
	_, reserved, _ = quota.snapshot()
	if reserved != 140 {
		t.Fatalf("idempotent retry changed reserved to %d", reserved)
	}
	// Commit moves the upload reservation into used.
	if err := resSvc.Commit(context.Background(), resID); err != nil {
		t.Fatalf("commit: %v", err)
	}
	used, reserved, _ := quota.snapshot()
	if used != 140 || reserved != 12 { // baseline used 12 + 128; hold remains 12
		t.Fatalf("after commit used=%d reserved=%d want used=140 reserved=12", used, reserved)
	}

	// Cancel the migration: hold released, upload usage stays.
	if err := svc.Cancel(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	waitForRecord(t, store, id, func(r MigrationRecord) bool { return r.State == MigrationCancelled }, 5*time.Second)

	used, reserved, holds = quota.snapshot()
	if reserved != 0 || holds != 0 {
		t.Fatalf("after cancel reserved=%d holds=%d want 0/0", reserved, holds)
	}
	if used != 140 {
		t.Fatalf("used=%d want 140 (committed upload must survive migration cancel)", used)
	}
	if len(dst.snapshot()) != 0 {
		t.Fatalf("target residue after cancel: %v", dst.snapshot())
	}
}
