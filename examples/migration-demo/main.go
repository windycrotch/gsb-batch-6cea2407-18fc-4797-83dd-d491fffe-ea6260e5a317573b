// Command migration-demo is a zero-external-dependency, runnable walkthrough
// of the storage-migration lifecycle implemented in
// internal/usecase/storage. It uses in-memory backends and a durable-style
// in-memory store to exercise the four acceptance paths end to end:
//
//  1. normal completion (copy -> verify -> cutover -> source cleanup),
//  2. cancel during copy (target objects cleaned, quota hold released,
//     cancel idempotent),
//  3. restart recovery (a job stuck in "running" is re-queued and resumed
//     from the verified-key manifest; plus restart-during-cancel),
//  4. concurrent initiation (only one migration per user enters execution;
//     the second is rejected with ErrMigrationActive).
//
// Run:
//
//	go run ./examples/migration-demo
//
// The program exits non-zero if any invariant is violated. For the real
// HTTP/MySQL/MinIO walkthrough see examples/storage-migration/README.md.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	infra "air_orchestrator/internal/infrastructure/storage"
	storageusecase "air_orchestrator/internal/usecase/storage"
)

const demoUser = uint64(7)

func main() {
	ctx := context.Background()
	failed := 0

	check := func(name string, cond bool, detail ...any) {
		if cond {
			fmt.Printf("  PASS  %s\n", name)
			return
		}
		failed++
		fmt.Printf("  FAIL  %s  %v\n", name, detail)
	}

	fmt.Println("== 1/4 normal completion ==")
	{
		src := newMemBackend(map[string][]byte{
			"users/7/photo.jpg": []byte("jpeg-bytes"),
			"users/7/doc.pdf":   []byte("pdf-bytes"),
		})
		dst := newMemBackend(nil)
		store := newMemStore()
		quota := newMemQuota(1<<30, 17) // 17 bytes already committed
		svc := newDemoService(store, quota, src, dst)
		svc.SetCutover(func(context.Context, uint64) error {
			fmt.Println("  cutover: user_storage_config -> external_s3")
			return nil
		})

		rec, err := svc.StartWithTypes(ctx, demoUser, src, dst, infra.BackendInternal, infra.BackendExternal)
		check("StartWithTypes no error", err == nil, err)
		check("state completed", rec.State == storageusecase.MigrationCompleted, rec.State, rec.LastError)
		check("all 2 objects verified+deleted", rec.Verified == 2 && rec.Deleted == 2, rec)
		check("source emptied", len(src.snapshot()) == 0, src.snapshot())
		check("target has 2 objects", len(dst.snapshot()) == 2, dst.snapshot())
		used, reserved, holds := quota.snapshot()
		check("quota hold released", reserved == 0 && holds == 0, "reserved", reserved, "holds", holds)
		check("committed usage untouched", used == 17, used)
	}

	fmt.Println("== 2/4 cancel during copy (idempotent) ==")
	{
		src := newMemBackend(map[string][]byte{
			"users/7/a": []byte("aaa"),
			"users/7/b": []byte("bbbb"),
			"users/7/c": []byte("ccccc"),
		})
		dstInner := newMemBackend(nil)
		gate := newGateBackend(dstInner, "users/7/b")
		store := newMemStore()
		quota := newMemQuota(1<<30, 12)
		svc := newDemoService(store, quota, src, gate)

		rec, err := svc.StartQueued(ctx, demoUser, src, gate, infra.BackendInternal, infra.BackendExternal)
		check("StartQueued no error", err == nil, err)
		id := rec.ID

		waitFor(ctx, func() bool {
			r, _ := store.GetMigration(ctx, id)
			return r.Verified >= 1
		}, 5*time.Second)
		<-gate.entered

		check("cancel #1", svc.Cancel(ctx, id) == nil)
		check("cancel #2 is idempotent", svc.Cancel(ctx, id) == nil)
		close(gate.release)

		final := waitState(ctx, store, id, storageusecase.MigrationCancelled, 5*time.Second)
		check("terminal state cancelled", final.State == storageusecase.MigrationCancelled, final.State, final.LastError)
		check("cancel_requested exposed", final.CancelRequested)
		check("no migration objects left in target", len(dstInner.snapshot()) == 0, dstInner.snapshot())
		check("source intact (copy-phase cancel)", len(src.snapshot()) == 3)
		_, reserved, holds := quota.snapshot()
		check("quota hold released exactly once", reserved == 0 && holds == 0 && quota.releases == 1,
			"reserved", reserved, "holds", holds, "releases", quota.releases)
		check("cancel #3 on terminal job no-op", svc.Cancel(ctx, id) == nil)
		check("no second quota release", quota.releases == 1, quota.releases)
	}

	fmt.Println("== 3/4 restart recovery ==")
	{
		src := newMemBackend(map[string][]byte{
			"users/7/a": []byte("aaa"),
			"users/7/b": []byte("bbbb"),
			"users/7/c": []byte("ccccc"),
		})
		dst := newMemBackend(map[string][]byte{"users/7/a": []byte("aaa")})
		store := newMemStore()
		quota := newMemQuota(1<<30, 15)
		// Crashed process left the job running with a manifest and an active hold.
		store.seed(storageusecase.MigrationRecord{
			ID: 1, UserID: demoUser, State: storageusecase.MigrationRunning, Phase: storageusecase.MigrationPhaseCopy,
			Total: 3, Copied: 1, Verified: 1, VerifiedKeys: []string{"users/7/a"},
			QuotaBytes: 12, QuotaHeld: true,
		})
		quota.holds[1] = 12
		quota.reserved = 12

		// New process = brand-new service over the same durable store/backends.
		svc := newDemoService(store, quota, src, dst)
		n, err := svc.RecoverInterrupted(ctx, 0)
		check("recovery re-queues 1 stale job", err == nil && n == 1, n, err)
		check("RecoverAndProcess resumes to completion", svc.RecoverAndProcess(ctx) == nil)

		r, _ := store.GetMigration(ctx, 1)
		check("resumed job completed", r.State == storageusecase.MigrationCompleted, r.State, r.LastError)
		check("manifest resume copied all 3", r.Verified == 3, r.Verified)
		check("target has all objects", len(dst.snapshot()) == 3, dst.snapshot())
		check("source cleaned after resume", len(src.snapshot()) == 0)
		_, reserved, holds := quota.snapshot()
		check("hold released after resume", reserved == 0 && holds == 0)
		check("hold was not re-acquired after crash", quota.reserves == 0, quota.reserves)

		// Restart exactly during cancel finalization.
		dst2 := newMemBackend(map[string][]byte{
			"users/7/a": []byte("aaa"),
			"users/7/b": []byte("bbbb"),
		})
		store2 := newMemStore()
		quota2 := newMemQuota(1<<30, 12)
		store2.seed(storageusecase.MigrationRecord{
			ID: 2, UserID: demoUser, State: storageusecase.MigrationRunning,
			CancelRequested: true, Total: 3, Copied: 2, Verified: 2,
			VerifiedKeys: []string{"users/7/a", "users/7/b"}, QuotaBytes: 7, QuotaHeld: true,
		})
		quota2.holds[2] = 7
		quota2.reserved = 7
		svc2 := newDemoService(store2, quota2, src, dst2)
		check("recovery finalizes interrupted cancel", svc2.RecoverAndProcess(ctx) == nil)
		r2, _ := store2.GetMigration(ctx, 2)
		check("interrupted cancel -> cancelled", r2.State == storageusecase.MigrationCancelled, r2.State, r2.LastError)
		check("cancel cleanup removed target objects", len(dst2.snapshot()) == 0, dst2.snapshot())
		_, reserved2, holds2 := quota2.snapshot()
		check("cancel quota released", reserved2 == 0 && holds2 == 0 && quota2.releases == 1)
	}

	fmt.Println("== 4/4 concurrent initiation ==")
	{
		src := newMemBackend(lifeDemoObjects())
		dstInner := newMemBackend(nil)
		gate := newGateBackend(dstInner, "users/7/a")
		store := newMemStore()
		quota := newMemQuota(1<<30, 15)
		svc := newDemoService(store, quota, src, gate)

		first, err := svc.StartQueued(ctx, demoUser, src, gate, infra.BackendInternal, infra.BackendExternal)
		check("first start accepted", err == nil, err)
		<-gate.entered

		_, err = svc.StartQueued(ctx, demoUser, src, dstInner, infra.BackendInternal, infra.BackendExternal)
		check("second start rejected with ErrMigrationActive", errors.Is(err, storageusecase.ErrMigrationActive), err)
		_, err = svc.StartForUser(ctx, demoUser)
		check("StartForUser also rejects duplicate", errors.Is(err, storageusecase.ErrMigrationActive), err)

		close(gate.release)
		final := waitState(ctx, store, first.ID, storageusecase.MigrationCompleted, 5*time.Second)
		check("winner completes alone", final.State == storageusecase.MigrationCompleted, final.State, final.LastError)
		check("exactly one durable migration row", len(store.all()) == 1, len(store.all()))
		check("winner migrated all objects", len(dstInner.snapshot()) == 3, dstInner.snapshot())
	}

	if failed > 0 {
		fmt.Printf("\nDEMO FAILED: %d check(s) failed\n", failed)
		os.Exit(1)
	}
	fmt.Println("\nALL MIGRATION LIFECYCLE SCENARIOS PASSED")
}

func lifeDemoObjects() map[string][]byte {
	return map[string][]byte{
		"users/7/a": []byte("aaa"),
		"users/7/b": []byte("bbbb"),
		"users/7/c": []byte("ccccc"),
	}
}

// ── demo fakes (self-contained; not used by the production code) ──

func newDemoService(store *memStore, quota *memQuota, src, dst infra.Storage) *storageusecase.MigrationService {
	svc := storageusecase.NewMigrationService(store, nil)
	svc.SetWorkerID("demo-worker")
	svc.SetBaseContext(context.Background())
	svc.SetQuota(quota)
	svc.SetPairResolverWithTypes(func(context.Context, uint64) (infra.Storage, infra.Storage, infra.BackendType, infra.BackendType, error) {
		return src, dst, infra.BackendInternal, infra.BackendExternal, nil
	})
	svc.SetPairResolver(func(context.Context, uint64) (infra.Storage, infra.Storage, error) { return src, dst, nil })
	return svc
}

func waitFor(ctx context.Context, pred func() bool, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func waitState(ctx context.Context, store *memStore, id uint64, want storageusecase.MigrationState, timeout time.Duration) storageusecase.MigrationRecord {
	var last storageusecase.MigrationRecord
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r, err := store.GetMigration(ctx, id)
		if err == nil {
			last = r
			if r.State == want {
				return r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return last
}

type memBackend struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemBackend(objs map[string][]byte) *memBackend {
	if objs == nil {
		objs = map[string][]byte{}
	}
	return &memBackend{objects: objs}
}

func (b *memBackend) PutObject(_ context.Context, key string, r io.Reader, _ int64, _ infra.PutOptions) (infra.ObjectInfo, error) {
	p, err := io.ReadAll(r)
	if err != nil {
		return infra.ObjectInfo{}, err
	}
	b.mu.Lock()
	b.objects[key] = p
	b.mu.Unlock()
	return infra.ObjectInfo{Key: key, Size: int64(len(p))}, nil
}
func (b *memBackend) GetObject(_ context.Context, key string) (io.ReadCloser, infra.ObjectInfo, error) {
	b.mu.Lock()
	p, ok := b.objects[key]
	b.mu.Unlock()
	if !ok {
		return nil, infra.ObjectInfo{}, io.EOF
	}
	return io.NopCloser(bytes.NewReader(p)), infra.ObjectInfo{Key: key, Size: int64(len(p))}, nil
}
func (b *memBackend) DeleteObject(_ context.Context, key string) error {
	b.mu.Lock()
	delete(b.objects, key)
	b.mu.Unlock()
	return nil
}
func (b *memBackend) ListObjects(_ context.Context, prefix string, _ infra.ListOptions) (infra.ListResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var res infra.ListResult
	for k, p := range b.objects {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			res.Objects = append(res.Objects, infra.ObjectInfo{Key: k, Size: int64(len(p))})
		}
	}
	sort.Slice(res.Objects, func(i, j int) bool { return res.Objects[i].Key < res.Objects[j].Key })
	return res, nil
}
func (b *memBackend) StatObject(_ context.Context, key string) (infra.ObjectInfo, error) {
	b.mu.Lock()
	p, ok := b.objects[key]
	b.mu.Unlock()
	if !ok {
		return infra.ObjectInfo{}, io.EOF
	}
	return infra.ObjectInfo{Key: key, Size: int64(len(p))}, nil
}
func (b *memBackend) PresignedGetURL(context.Context, string, time.Duration) (string, error) {
	return "https://demo/get", nil
}
func (b *memBackend) snapshot() map[string][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string][]byte, len(b.objects))
	for k, v := range b.objects {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

type gateBackend struct {
	*memBackend
	blockKey string
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func newGateBackend(inner *memBackend, key string) *gateBackend {
	return &gateBackend{memBackend: inner, blockKey: key, entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateBackend) PutObject(ctx context.Context, key string, r io.Reader, size int64, opts infra.PutOptions) (infra.ObjectInfo, error) {
	if key == g.blockKey {
		g.once.Do(func() { close(g.entered) })
		select {
		case <-g.release:
		case <-ctx.Done():
			return infra.ObjectInfo{}, ctx.Err()
		}
	}
	return g.memBackend.PutObject(ctx, key, r, size, opts)
}

type memStore struct {
	mu      sync.Mutex
	records map[uint64]storageusecase.MigrationRecord
	nextID  uint64
}

func newMemStore() *memStore {
	return &memStore{records: map[uint64]storageusecase.MigrationRecord{}, nextID: 1}
}

func (s *memStore) seed(r storageusecase.MigrationRecord) {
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

func (s *memStore) CreateMigration(_ context.Context, userID uint64, src, tgt infra.BackendType) (storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		if r.UserID == userID && (r.State == storageusecase.MigrationPending || r.State == storageusecase.MigrationRunning) {
			return storageusecase.MigrationRecord{}, fmt.Errorf("%w: active job %d", storageusecase.ErrMigrationActive, r.ID)
		}
	}
	id := s.nextID
	s.nextID++
	r := storageusecase.MigrationRecord{ID: id, UserID: userID, State: storageusecase.MigrationPending, SourceType: src, TargetType: tgt, VerifiedKeys: []string{}, UpdatedAt: time.Now()}
	s.records[id] = r
	return r, nil
}
func (s *memStore) UpdateMigration(_ context.Context, r storageusecase.MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.records[r.ID]
	if r.VerifiedKeys == nil {
		r.VerifiedKeys = prev.VerifiedKeys
	}
	s.records[r.ID] = r
	return nil
}
func (s *memStore) GetMigration(_ context.Context, id uint64) (storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return storageusecase.MigrationRecord{}, fmt.Errorf("not found")
	}
	return r, nil
}
func (s *memStore) ListPendingMigrations(_ context.Context, _ int) ([]storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storageusecase.MigrationRecord
	for _, r := range s.records {
		if r.State == storageusecase.MigrationPending || r.State == storageusecase.MigrationFailed {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (s *memStore) RequestMigrationCancel(_ context.Context, id uint64) (storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return storageusecase.MigrationRecord{}, fmt.Errorf("not found")
	}
	if r.State != storageusecase.MigrationCancelled && r.State != storageusecase.MigrationCompleted {
		r.CancelRequested = true
		s.records[id] = r
	}
	return r, nil
}
func (s *memStore) ClaimMigration(_ context.Context, id uint64, worker string) (storageusecase.MigrationRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return storageusecase.MigrationRecord{}, false, fmt.Errorf("not found")
	}
	if r.State == storageusecase.MigrationPending || r.State == storageusecase.MigrationFailed {
		r.State = storageusecase.MigrationRunning
		r.WorkerID = worker
		s.records[id] = r
		return r, true, nil
	}
	return r, false, nil
}
func (s *memStore) MarkMigrationCancelled(_ context.Context, r storageusecase.MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.State = storageusecase.MigrationCancelled
	r.CancelRequested = true
	s.records[r.ID] = r
	return nil
}
func (s *memStore) CompleteMigration(_ context.Context, r storageusecase.MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.State = storageusecase.MigrationCompleted
	r.CancelRequested = false
	s.records[r.ID] = r
	return nil
}
func (s *memStore) ReclaimInterruptedMigrations(_ context.Context, _ time.Time, _ int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, r := range s.records {
		if r.State == storageusecase.MigrationRunning {
			r.State = storageusecase.MigrationPending
			s.records[id] = r
			n++
		}
	}
	return n, nil
}
func (s *memStore) HeartbeatMigration(context.Context, uint64, string) error { return nil }
func (s *memStore) FailMigration(_ context.Context, id uint64, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	r.State = storageusecase.MigrationFailed
	r.LastError = msg
	s.records[id] = r
	return nil
}
func (s *memStore) all() []storageusecase.MigrationRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]storageusecase.MigrationRecord, 0, len(s.records))
	for _, r := range s.records {
		out = append(out, r)
	}
	return out
}

type memQuota struct {
	mu       sync.Mutex
	limit    int64
	used     int64
	reserved int64
	holds    map[uint64]int64
	reserves int
	releases int
}

func newMemQuota(limit, used int64) *memQuota {
	return &memQuota{limit: limit, used: used, holds: map[uint64]int64{}}
}
func (q *memQuota) ReserveMigrationQuota(_ context.Context, id, _ uint64, bytes int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.holds[id]; ok {
		return nil
	}
	q.holds[id] = bytes
	q.reserved += bytes
	q.reserves++
	return nil
}
func (q *memQuota) ReleaseMigrationQuota(_ context.Context, id, _ uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.releases++
	b, ok := q.holds[id]
	if !ok {
		return nil
	}
	delete(q.holds, id)
	q.reserved -= b
	if q.reserved < 0 {
		q.reserved = 0
	}
	return nil
}
func (q *memQuota) snapshot() (used, reserved int64, holds int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used, q.reserved, len(q.holds)
}
