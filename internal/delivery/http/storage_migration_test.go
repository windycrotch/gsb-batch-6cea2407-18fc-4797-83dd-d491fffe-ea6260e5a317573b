package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	infra "air_orchestrator/internal/infrastructure/storage"
	storageusecase "air_orchestrator/internal/usecase/storage"
)

// ───────────────────── HTTP-layer fakes ─────────────────────

type httpMemBackend struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newHTTPMemBackend(objs map[string][]byte) *httpMemBackend {
	if objs == nil {
		objs = map[string][]byte{}
	}
	return &httpMemBackend{objects: objs}
}

func (b *httpMemBackend) PutObject(_ context.Context, key string, r io.Reader, _ int64, _ infra.PutOptions) (infra.ObjectInfo, error) {
	payload, err := io.ReadAll(r)
	if err != nil {
		return infra.ObjectInfo{}, err
	}
	b.mu.Lock()
	b.objects[key] = payload
	b.mu.Unlock()
	return infra.ObjectInfo{Key: key, Size: int64(len(payload))}, nil
}
func (b *httpMemBackend) GetObject(_ context.Context, key string) (io.ReadCloser, infra.ObjectInfo, error) {
	b.mu.Lock()
	p, ok := b.objects[key]
	b.mu.Unlock()
	if !ok {
		return nil, infra.ObjectInfo{}, io.EOF
	}
	return io.NopCloser(bytes.NewReader(p)), infra.ObjectInfo{Key: key, Size: int64(len(p))}, nil
}
func (b *httpMemBackend) DeleteObject(_ context.Context, key string) error {
	b.mu.Lock()
	delete(b.objects, key)
	b.mu.Unlock()
	return nil
}
func (b *httpMemBackend) ListObjects(_ context.Context, prefix string, _ infra.ListOptions) (infra.ListResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var res infra.ListResult
	for k, p := range b.objects {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			res.Objects = append(res.Objects, infra.ObjectInfo{Key: k, Size: int64(len(p))})
		}
	}
	return res, nil
}
func (b *httpMemBackend) StatObject(_ context.Context, key string) (infra.ObjectInfo, error) {
	b.mu.Lock()
	p, ok := b.objects[key]
	b.mu.Unlock()
	if !ok {
		return infra.ObjectInfo{}, io.EOF
	}
	return infra.ObjectInfo{Key: key, Size: int64(len(p))}, nil
}
func (b *httpMemBackend) PresignedGetURL(context.Context, string, time.Duration) (string, error) {
	return "https://fake/get", nil
}
func (b *httpMemBackend) PresignedPutURL(context.Context, string, time.Duration) (string, error) {
	return "https://fake/put", nil
}
func (b *httpMemBackend) keys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	keys := make([]string, 0, len(b.objects))
	for k := range b.objects {
		keys = append(keys, k)
	}
	return keys
}
func (b *httpMemBackend) snapshot() map[string][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string][]byte, len(b.objects))
	for k, v := range b.objects {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

type httpGateBackend struct {
	*httpMemBackend
	blockKey  string
	entered   chan struct{}
	release   chan struct{}
	enterOnce sync.Once
}

func newHTTPGateBackend(inner *httpMemBackend, blockKey string) *httpGateBackend {
	return &httpGateBackend{httpMemBackend: inner, blockKey: blockKey, entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *httpGateBackend) PutObject(ctx context.Context, key string, r io.Reader, size int64, opts infra.PutOptions) (infra.ObjectInfo, error) {
	if key == g.blockKey {
		g.enterOnce.Do(func() { close(g.entered) })
		select {
		case <-g.release:
		case <-ctx.Done():
			return infra.ObjectInfo{}, ctx.Err()
		}
	}
	return g.httpMemBackend.PutObject(ctx, key, r, size, opts)
}

type httpMemStore struct {
	mu      sync.Mutex
	records map[uint64]storageusecase.MigrationRecord
	nextID  uint64
}

func newHTTPMemStore() *httpMemStore {
	return &httpMemStore{records: map[uint64]storageusecase.MigrationRecord{}, nextID: 1}
}

func (s *httpMemStore) seed(r storageusecase.MigrationRecord) {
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

func (s *httpMemStore) CreateMigration(_ context.Context, userID uint64, src, tgt infra.BackendType) (storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		if r.UserID == userID && (r.State == storageusecase.MigrationPending || r.State == storageusecase.MigrationRunning) {
			return storageusecase.MigrationRecord{}, fmt.Errorf("%w: active migration %d", storageusecase.ErrMigrationActive, r.ID)
		}
	}
	id := s.nextID
	s.nextID++
	r := storageusecase.MigrationRecord{ID: id, UserID: userID, State: storageusecase.MigrationPending, SourceType: src, TargetType: tgt, VerifiedKeys: []string{}, UpdatedAt: time.Now()}
	s.records[id] = r
	return r, nil
}
func (s *httpMemStore) UpdateMigration(_ context.Context, r storageusecase.MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.records[r.ID]
	if r.VerifiedKeys == nil {
		r.VerifiedKeys = prev.VerifiedKeys
	}
	s.records[r.ID] = r
	return nil
}
func (s *httpMemStore) GetMigration(_ context.Context, id uint64) (storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return storageusecase.MigrationRecord{}, fmt.Errorf("not found")
	}
	if r.VerifiedKeys != nil {
		r.VerifiedKeys = append([]string(nil), r.VerifiedKeys...)
	}
	return r, nil
}
func (s *httpMemStore) ListPendingMigrations(_ context.Context, _ int) ([]storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storageusecase.MigrationRecord
	for _, r := range s.records {
		if r.State == storageusecase.MigrationPending || r.State == storageusecase.MigrationFailed {
			out = append(out, r)
		}
	}
	return out, nil
}
func (s *httpMemStore) RequestMigrationCancel(_ context.Context, id uint64) (storageusecase.MigrationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return storageusecase.MigrationRecord{}, fmt.Errorf("not found")
	}
	if r.State == storageusecase.MigrationPending || r.State == storageusecase.MigrationRunning || r.State == storageusecase.MigrationFailed {
		r.CancelRequested = true
		s.records[id] = r
	}
	return r, nil
}
func (s *httpMemStore) ClaimMigration(_ context.Context, id uint64, worker string) (storageusecase.MigrationRecord, bool, error) {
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
func (s *httpMemStore) MarkMigrationCancelled(_ context.Context, r storageusecase.MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.State = storageusecase.MigrationCancelled
	r.CancelRequested = true
	s.records[r.ID] = r
	return nil
}
func (s *httpMemStore) CompleteMigration(_ context.Context, r storageusecase.MigrationRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.State = storageusecase.MigrationCompleted
	r.CancelRequested = false
	s.records[r.ID] = r
	return nil
}
func (s *httpMemStore) ReclaimInterruptedMigrations(_ context.Context, _ time.Time, _ int) (int, error) {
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
func (s *httpMemStore) HeartbeatMigration(context.Context, uint64, string) error { return nil }
func (s *httpMemStore) FailMigration(_ context.Context, id uint64, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	r.State = storageusecase.MigrationFailed
	r.LastError = msg
	s.records[id] = r
	return nil
}
func (s *httpMemStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

type httpMemQuota struct {
	mu       sync.Mutex
	quota    uint64
	used     int64
	reserved int64
	holds    map[uint64]int64
	releases int
}

func newHTTPMemQuota(quotaLimit uint64, used int64) *httpMemQuota {
	return &httpMemQuota{quota: quotaLimit, used: used, holds: map[uint64]int64{}}
}
func (q *httpMemQuota) StorageQuota(context.Context, uint64) (uint64, uint64, uint64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.quota, uint64(q.used), uint64(q.reserved), nil
}
func (q *httpMemQuota) ReserveStorage(_ context.Context, _ uint64, size int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reserved += size
	return nil
}
func (q *httpMemQuota) CommitStorage(_ context.Context, _ uint64, size int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reserved -= size
	q.used += size
	return nil
}
func (q *httpMemQuota) ReleaseStorage(_ context.Context, _ uint64, size int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reserved -= size
	if q.reserved < 0 {
		q.reserved = 0
	}
	return nil
}
func (q *httpMemQuota) ListReservedUsers(context.Context) ([]uint64, error) { return nil, nil }
func (q *httpMemQuota) ReserveMigrationQuota(_ context.Context, id, _ uint64, bytes int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.holds[id]; ok {
		return nil
	}
	q.holds[id] = bytes
	q.reserved += bytes
	return nil
}
func (q *httpMemQuota) ReleaseMigrationQuota(_ context.Context, id, _ uint64) error {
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
func (q *httpMemQuota) values() (used, reserved int64, holds int, releases int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used, q.reserved, len(q.holds), q.releases
}

type httpMemCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newHTTPMemCache() *httpMemCache { return &httpMemCache{data: map[string][]byte{}} }
func (c *httpMemCache) Set(_ context.Context, key string, value []byte, _ time.Duration) error {
	c.mu.Lock()
	c.data[key] = value
	c.mu.Unlock()
	return nil
}
func (c *httpMemCache) Get(_ context.Context, key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[key]
	if !ok {
		return nil, infra.ErrReservationNotFound
	}
	return v, nil
}
func (c *httpMemCache) Del(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, key)
	return nil
}
func (c *httpMemCache) Ping(context.Context) error { return nil }
func (c *httpMemCache) Keys(_ context.Context, _ string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for k := range c.data {
		out = append(out, k)
	}
	return out, nil
}

// ───────────────────── harness ─────────────────────

const httpTestUser = uint64(42)

type httpMigrationEnv struct {
	t           *testing.T
	engine      *gin.Engine
	web         *Web
	store       *httpMemStore
	quota       *httpMemQuota
	src         *httpMemBackend
	dst         *httpMemBackend
	cache       *httpMemCache
	svc         *storageusecase.MigrationService
	gateEntered chan struct{}
	gateRelease chan struct{}
}

func httpSampleObjects() map[string][]byte {
	return map[string][]byte{
		"users/42/a.txt": bytes.Repeat([]byte("a"), 100),
		"users/42/b.txt": bytes.Repeat([]byte("b"), 100),
		"users/42/c.txt": bytes.Repeat([]byte("c"), 100),
	}
}

func newHTTPMigrationEnv(t *testing.T, gateKey string, withUploads bool) *httpMigrationEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	store := newHTTPMemStore()
	quota := newHTTPMemQuota(1<<30, 300) // 3 × 100 bytes already used
	src := newHTTPMemBackend(httpSampleObjects())
	var target infra.Storage = newHTTPMemBackend(map[string][]byte{})
	var dst *httpMemBackend
	var gateEntered, gateRelease chan struct{}
	if gateKey != "" {
		gate := newHTTPGateBackend(newHTTPMemBackend(map[string][]byte{}), gateKey)
		target = gate
		dst = gate.httpMemBackend
		gateEntered = gate.entered
		gateRelease = gate.release
	} else {
		dst = target.(*httpMemBackend)
	}
	cache := newHTTPMemCache()

	svc := storageusecase.NewMigrationService(store, nil)
	svc.SetWorkerID("http-test-worker")
	svc.SetBaseContext(context.Background())
	svc.SetQuota(quota)
	svc.SetPairResolverWithTypes(func(context.Context, uint64) (infra.Storage, infra.Storage, infra.BackendType, infra.BackendType, error) {
		return src, target, infra.BackendInternal, infra.BackendExternal, nil
	})

	w := &Web{storage: &StorageServices{Migrations: svc, Quota: quota}}
	if withUploads {
		w.storage.Factory = infra.NewStorageFactory(src)
		w.storage.Reservations = storageusecase.NewReservationService(cache, nil, quota)
	}

	r := gin.New()
	v1 := r.Group("/v1")
	v1.Use(func(c *gin.Context) {
		c.Set("userId", httpTestUser)
		c.Next()
	})
	s3 := v1.Group("/storage")
	s3.GET("/quota", w.GetStorageQuota)
	s3.POST("/migration", w.StartStorageMigration)
	s3.GET("/migration/:id", w.GetStorageMigration)
	s3.POST("/migration/:id/cancel", w.CancelStorageMigration)
	if withUploads {
		s3.POST("/presigned-upload", w.CreatePresignedUpload)
		s3.POST("/commit", w.CommitStorageUpload)
	}

	return &httpMigrationEnv{
		t: t, engine: r, web: w, store: store, quota: quota, src: src, dst: dst, cache: cache, svc: svc,
		gateEntered: gateEntered, gateRelease: gateRelease,
	}
}

func (e *httpMigrationEnv) request(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.engine.ServeHTTP(rec, req)
	return rec
}

func (e *httpMigrationEnv) startMigration() (int, map[string]any) {
	e.t.Helper()
	rec := e.request(http.MethodPost, "/v1/storage/migration", nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("POST /migration code=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		e.t.Fatalf("decode start response: %v", err)
	}
	id, _ := body["id"].(float64)
	return int(id), body
}

func (e *httpMigrationEnv) getMigration(id int) migrationDTO {
	e.t.Helper()
	rec := e.request(http.MethodGet, fmt.Sprintf("/v1/storage/migration/%d", id), nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET migration %d code=%d body=%s", id, rec.Code, rec.Body.String())
	}
	var dto migrationDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		e.t.Fatalf("decode migration: %v body=%s", err, rec.Body.String())
	}
	return dto
}

func (e *httpMigrationEnv) waitState(id int, want string) migrationDTO {
	e.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last migrationDTO
	for time.Now().Before(deadline) {
		rec := e.request(http.MethodGet, fmt.Sprintf("/v1/storage/migration/%d", id), nil)
		if rec.Code == http.StatusOK {
			_ = json.Unmarshal(rec.Body.Bytes(), &last)
			if last.State == want {
				return last
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("migration %d never reached %q; last=%+v", id, want, last)
	return last
}

func (e *httpMigrationEnv) getQuota() map[string]uint64 {
	e.t.Helper()
	rec := e.request(http.MethodGet, "/v1/storage/quota", nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET quota code=%d body=%s", rec.Code, rec.Body.String())
	}
	var q map[string]uint64
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		e.t.Fatalf("decode quota: %v", err)
	}
	return q
}

func (e *httpMigrationEnv) cancel(id int) *httptest.ResponseRecorder {
	return e.request(http.MethodPost, fmt.Sprintf("/v1/storage/migration/%d/cancel", id), nil)
}

// ───────────────────── acceptance path 1: normal completion ─────────────────────

func TestHTTPMigrationNormalCompletion(t *testing.T) {
	env := newHTTPMigrationEnv(t, "", false)

	before := env.getQuota()
	if before["reserved_bytes"] != 0 || before["used_bytes"] != 300 {
		t.Fatalf("initial quota=%v", before)
	}

	id, startBody := env.startMigration()
	if startBody["state"] != string(storageusecase.MigrationPending) {
		t.Fatalf("start response state=%v (want pending/queued)", startBody["state"])
	}

	dto := env.waitState(id, string(storageusecase.MigrationCompleted))
	if dto.Verified != 3 || dto.Copied != 3 || dto.Deleted != 3 || dto.Total != 3 {
		t.Fatalf("progress dto=%+v", dto)
	}
	if dto.SourceType != "internal_minio" || dto.TargetType != "external_s3" {
		t.Fatalf("types dto=%+v", dto)
	}
	if len(env.src.snapshot()) != 0 {
		t.Fatalf("source not emptied: %v", env.src.keys())
	}
	if len(env.dst.snapshot()) != 3 {
		t.Fatalf("target missing objects: %v", env.dst.keys())
	}
	after := env.getQuota()
	if after["reserved_bytes"] != 0 {
		t.Fatalf("quota reserved after completion=%d (hold must be released)", after["reserved_bytes"])
	}
	if after["used_bytes"] != 300 {
		t.Fatalf("used changed across migration: %d want 300", after["used_bytes"])
	}
}

// ───────────────────── acceptance path 2: cancel + idempotency + cleanup ─────────────────────

func TestHTTPMigrationCancelIdempotentAndClean(t *testing.T) {
	env := newHTTPMigrationEnv(t, "users/42/b.txt", false)

	id, _ := env.startMigration()

	// Wait until the runner reaches the gated write of the middle object; the
	// first object is already counted as progress by then.
	env.waitGateEntered(t)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if dto := env.getMigration(id); dto.Verified >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Cancel while the run is blocked mid-copy.
	rec := env.cancel(id)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("first cancel code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.cancel(id)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("repeat cancel must be idempotent 204, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Unblock the in-flight write so the runner reaches its cooperative cancel
	// point and performs target cleanup + terminal transition.
	env.releaseGate()

	dto := env.waitState(id, string(storageusecase.MigrationCancelled))
	if !dto.CancelRequested {
		t.Fatal("cancelled DTO must flag cancel_requested")
	}
	if len(env.dst.snapshot()) != 0 {
		t.Fatalf("target bucket residue after HTTP cancel: %v", env.dst.keys())
	}
	q := env.getQuota()
	if q["reserved_bytes"] != 0 {
		t.Fatalf("reserved after cancel=%d want 0; quota=%v", q["reserved_bytes"], q)
	}
	// Third cancel on the terminal job stays 204 and must not release again.
	if rec := env.cancel(id); rec.Code != http.StatusNoContent {
		t.Fatalf("terminal cancel code=%d", rec.Code)
	}
	_, reserved, holds, releases := env.quota.values()
	if reserved != 0 || holds != 0 || releases != 1 {
		t.Fatalf("quota ledger after repeated cancel: reserved=%d holds=%d releases=%d", reserved, holds, releases)
	}
}

// releaseGate releases the blocking gate created for gated environments.
// It is a no-op for non-gated envs.
func (e *httpMigrationEnv) releaseGate() {
	if e.gateRelease != nil {
		close(e.gateRelease)
	}
}

func (e *httpMigrationEnv) waitGateEntered(t *testing.T) {
	t.Helper()
	if e.gateEntered == nil {
		return
	}
	select {
	case <-e.gateEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("migration gate was never entered")
	}
}

// ───────────────────── acceptance path 3: restart recovery over HTTP ─────────────────────

func TestHTTPMigrationRestartRecovery(t *testing.T) {
	env := newHTTPMigrationEnv(t, "", false)
	// Simulate a crashed process: durable row stuck in running with a manifest.
	env.store.seed(storageusecase.MigrationRecord{
		ID: 100, UserID: httpTestUser, State: storageusecase.MigrationRunning,
		Phase: storageusecase.MigrationPhaseCopy, Total: 3, Copied: 1, Verified: 1,
		VerifiedKeys: []string{"users/42/a.txt"}, QuotaBytes: 100, QuotaHeld: true,
	})
	env.quota.holds[100] = 100
	env.quota.reserved = 100
	// Target already holds the one verified object.
	env.dst.PutObject(context.Background(), "users/42/a.txt", bytes.NewReader([]byte("aaa")), 3, infra.PutOptions{})

	// A brand-new service instance (restart) runs the same startup worker the
	// app wires in app.go: RecoverAndProcess.
	restarted := storageusecase.NewMigrationService(env.store, nil)
	restarted.SetWorkerID("restarted-worker")
	restarted.SetBaseContext(context.Background())
	restarted.SetQuota(env.quota)
	restarted.SetPairResolver(func(context.Context, uint64) (infra.Storage, infra.Storage, error) {
		return env.src, env.dst, nil
	})
	restarted.SetCutover(func(context.Context, uint64) error { return nil })
	if err := restarted.RecoverAndProcess(context.Background()); err != nil {
		t.Fatalf("restart recovery: %v", err)
	}

	// The HTTP API backed by the restarted process reports the finished flow.
	env.web.storage.Migrations = restarted
	dto := env.waitState(100, string(storageusecase.MigrationCompleted))
	if dto.Verified != 3 {
		t.Fatalf("resumed verified=%d want 3", dto.Verified)
	}
	if len(env.dst.snapshot()) != 3 || len(env.src.snapshot()) != 0 {
		t.Fatalf("post-recovery storage wrong: src=%v dst=%v", env.src.keys(), env.dst.keys())
	}
	q := env.getQuota()
	if q["reserved_bytes"] != 0 {
		t.Fatalf("quota after restart completion reserved=%d", q["reserved_bytes"])
	}
}

func TestHTTPMigrationRestartDuringCancel(t *testing.T) {
	env := newHTTPMigrationEnv(t, "", false)
	env.store.seed(storageusecase.MigrationRecord{
		ID: 101, UserID: httpTestUser, State: storageusecase.MigrationRunning,
		Phase: storageusecase.MigrationPhaseCopy, Total: 3, Copied: 2, Verified: 2,
		CancelRequested: true,
		VerifiedKeys:    []string{"users/42/a.txt", "users/42/b.txt"},
		QuotaBytes:      200, QuotaHeld: true,
	})
	env.quota.holds[101] = 200
	env.quota.reserved = 200
	env.dst.PutObject(context.Background(), "users/42/a.txt", bytes.NewReader(bytes.Repeat([]byte("a"), 100)), 100, infra.PutOptions{})
	env.dst.PutObject(context.Background(), "users/42/b.txt", bytes.NewReader(bytes.Repeat([]byte("b"), 100)), 100, infra.PutOptions{})

	restarted := storageusecase.NewMigrationService(env.store, nil)
	restarted.SetQuota(env.quota)
	restarted.SetBaseContext(context.Background())
	restarted.SetPairResolver(func(context.Context, uint64) (infra.Storage, infra.Storage, error) {
		return env.src, env.dst, nil
	})
	if err := restarted.RecoverAndProcess(context.Background()); err != nil {
		t.Fatalf("recovery cancel: %v", err)
	}
	env.web.storage.Migrations = restarted

	dto := env.waitState(101, string(storageusecase.MigrationCancelled))
	if !dto.CancelRequested {
		t.Fatal("expected cancel_requested in DTO")
	}
	if len(env.dst.snapshot()) != 0 {
		t.Fatalf("residue after restart-cancel: %v", env.dst.keys())
	}
	q := env.getQuota()
	if q["reserved_bytes"] != 0 {
		t.Fatalf("quota reserved=%d after restart-cancel", q["reserved_bytes"])
	}
	if rec := env.cancel(101); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel after recovery should be idempotent 204, got %d", rec.Code)
	}
	_, reserved, holds, releases := env.quota.values()
	if reserved != 0 || holds != 0 || releases != 1 {
		t.Fatalf("ledger after idempotent cancel: reserved=%d holds=%d releases=%d", reserved, holds, releases)
	}
}

// ───────────────────── acceptance path 4: concurrent initiation ─────────────────────

func TestHTTPMigrationConcurrentStartRejected(t *testing.T) {
	env := newHTTPMigrationEnv(t, "users/42/a.txt", false)

	const n = 6
	var wg sync.WaitGroup
	codes := make(chan int, n)
	ids := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := env.request(http.MethodPost, "/v1/storage/migration", nil)
			codes <- rec.Code
			if rec.Code == http.StatusOK {
				var body map[string]any
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				if id, ok := body["id"].(float64); ok {
					ids <- int(id)
				}
			}
		}()
	}
	wg.Wait()
	close(codes)
	close(ids)

	ok200, conflict409 := 0, 0
	var winnerID int
	for code := range codes {
		switch code {
		case http.StatusOK:
			ok200++
		case http.StatusConflict:
			conflict409++
		default:
			t.Fatalf("unexpected status %d", code)
		}
	}
	for id := range ids {
		winnerID = id
	}
	if ok200 != 1 || conflict409 != n-1 {
		t.Fatalf("concurrent start: 200=%d 409=%d want 1/5", ok200, conflict409)
	}
	if env.store.count() != 1 {
		t.Fatalf("store rows=%d want exactly 1", env.store.count())
	}

	env.releaseGate()
	dto := env.waitState(winnerID, string(storageusecase.MigrationCompleted))
	if dto.Verified != 3 {
		t.Fatalf("winner migration progress=%+v", dto)
	}
	if len(env.dst.snapshot()) != 3 {
		t.Fatalf("winner target objects=%v", env.dst.keys())
	}
}

// ───────────────────── quota self-consistency + upload during migration ─────────────────────

func TestHTTPQuotaConsistencyWithUploadDuringMigrationAndCancel(t *testing.T) {
	env := newHTTPMigrationEnv(t, "users/42/c.txt", true)

	if q := env.getQuota(); q["reserved_bytes"] != 0 || q["used_bytes"] != 300 {
		t.Fatalf("initial quota=%v", q)
	}

	id, _ := env.startMigration()

	// Wait until the gated last object is in flight: the full hold (300) is taken.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if q := env.getQuota(); q["reserved_bytes"] == 300 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if q := env.getQuota(); q["reserved_bytes"] != 300 || q["used_bytes"] != 300 {
		t.Fatalf("during migration quota=%v want reserved=300 used=300", q)
	}

	// New presigned upload while migration runs.
	upRec := env.request(http.MethodPost, "/v1/storage/presigned-upload", map[string]any{
		"file_name":       "new-doc.txt",
		"content_type":    "text/plain",
		"size":            128,
		"idempotency_key": "upload-idem-1",
	})
	if upRec.Code != http.StatusOK {
		t.Fatalf("presigned upload code=%d body=%s", upRec.Code, upRec.Body.String())
	}
	var up struct {
		Key           string `json:"key"`
		ReservationID string `json:"reservation_id"`
	}
	if err := json.Unmarshal(upRec.Body.Bytes(), &up); err != nil || up.Key == "" || up.ReservationID == "" {
		t.Fatalf("bad upload response: %s err=%v", upRec.Body.String(), err)
	}
	if q := env.getQuota(); q["reserved_bytes"] != 428 { // 300 hold + 128 reservation
		t.Fatalf("after reserve quota=%v want reserved=428", q)
	}

	// Simulate the client PUT to the presigned URL, then commit.
	if _, err := env.src.PutObject(context.Background(), up.Key, bytes.NewReader(bytes.Repeat([]byte("z"), 128)), 128, infra.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	commitRec := env.request(http.MethodPost, "/v1/storage/commit", map[string]any{
		"key":            up.Key,
		"reservation_id": up.ReservationID,
	})
	if commitRec.Code != http.StatusOK {
		t.Fatalf("commit code=%d body=%s", commitRec.Code, commitRec.Body.String())
	}
	if q := env.getQuota(); q["reserved_bytes"] != 300 || q["used_bytes"] != 428 {
		t.Fatalf("after commit quota=%v want reserved=300 used=428", q)
	}

	// Cancel the migration and release the gate.
	if rec := env.cancel(id); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel code=%d body=%s", rec.Code, rec.Body.String())
	}
	env.releaseGate()
	env.waitState(id, string(storageusecase.MigrationCancelled))

	q := env.getQuota()
	if q["reserved_bytes"] != 0 {
		t.Fatalf("after cancel reserved=%d want 0; quota=%v", q["reserved_bytes"], q)
	}
	if q["used_bytes"] != 428 {
		t.Fatalf("after cancel used=%d want 428 (committed upload retained); quota=%v", q["used_bytes"], q)
	}
	wantAvailable := env.quota.quota - 428
	if q["available_bytes"] != wantAvailable {
		t.Fatalf("available=%d want %d", q["available_bytes"], wantAvailable)
	}
	// Repeated cancel is idempotent and quota stays self-consistent.
	if rec := env.cancel(id); rec.Code != http.StatusNoContent {
		t.Fatalf("repeat cancel code=%d", rec.Code)
	}
	if q2 := env.getQuota(); q2["reserved_bytes"] != 0 || q2["used_bytes"] != 428 {
		t.Fatalf("quota changed after repeat cancel: %v", q2)
	}
	_, reserved, holds, releases := env.quota.values()
	if reserved != 0 || holds != 0 || releases != 1 {
		t.Fatalf("ledger: reserved=%d holds=%d releases=%d", reserved, holds, releases)
	}
}

func TestHTTPMigrationNotFoundAndOwnership(t *testing.T) {
	env := newHTTPMigrationEnv(t, "", false)
	if rec := env.request(http.MethodGet, "/v1/storage/migration/999", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing code=%d want 404", rec.Code)
	}
	if rec := env.cancel(999); rec.Code != http.StatusNotFound {
		t.Fatalf("cancel missing code=%d want 404", rec.Code)
	}
	if rec := env.request(http.MethodGet, "/v1/storage/migration/bad", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id code=%d want 400", rec.Code)
	}
}
