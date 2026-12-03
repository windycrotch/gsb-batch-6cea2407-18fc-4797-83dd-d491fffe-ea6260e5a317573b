/*
	Copyright (C) 2024 - 2025  Pagefault Games

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU Affero General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU Affero General Public License for more details.

	You should have received a copy of the GNU Affero General Public License
	along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

// Package savedatasync_test covers the savedata synchronization HTTP
// contract. It exercises the REAL savedata HTTP handler entry points (the same
// handler methods and route patterns registered by api.Init via
// SavedataHandlers.RegisterRoutes) against an in-memory, controllable store
// that implements api.SavedataStore. The store models the transactional
// semantics of the MySQL-backed store, including row-lock-like serialization
// of the sync transaction against concurrent session switches and undo-log
// rollback on failure.
package savedatasync_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/pagefaultgames/rogueserver/api"
	"github.com/pagefaultgames/rogueserver/db"
	"github.com/pagefaultgames/rogueserver/defs"
)

var (
	testUUID  = bytes.Repeat([]byte{0xAB}, 16)
	testToken = bytes.Repeat([]byte{0x7E}, 32) // exactly account.TokenSize bytes after base64 decode
)

func uuidKey(uuid []byte) string { return string(uuid) }

// ---------------------------------------------------------------------------
// Controllable in-memory store
// ---------------------------------------------------------------------------

type fakeSaveStore struct {
	mu sync.Mutex

	active map[string]string // uuid key -> active clientSessionId

	trainer map[string][2]int // uuid key -> {trainerId, secretId}

	system  map[string]defs.SystemSaveData
	session map[string]map[int]defs.SessionSaveData // uuid key -> slot -> save

	statsPlayTime map[string]float64 // uuid key -> latest playTime seen by UpdateAccountStats

	lastActivityUpdates int
	dailySeed           string

	// Fault injection for mid-write failure rollback tests.
	failSystemWrite bool
	failStatsWrite  bool

	// Attempt counters.
	systemWriteAttempts  int
	sessionWriteAttempts int
	activeSwitchAttempts int
}

func newFakeSaveStore() *fakeSaveStore {
	return &fakeSaveStore{
		active:        map[string]string{},
		trainer:       map[string][2]int{},
		system:        map[string]defs.SystemSaveData{},
		session:       map[string]map[int]defs.SessionSaveData{},
		statsPlayTime: map[string]float64{},
		dailySeed:     "20240101-fake-seed",
	}
}

func (s *fakeSaveStore) FetchUUIDFromToken(token []byte) ([]byte, error) {
	if bytes.Equal(token, testToken) {
		return testUUID, nil
	}
	return nil, errors.New("unknown token")
}

func (s *fakeSaveStore) IsActiveSession(uuid []byte, clientSessionID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := uuidKey(uuid)
	current, ok := s.active[key]
	if !ok {
		// Mirror db.store.IsActiveSession auto-claim behavior.
		s.active[key] = clientSessionID
		return true, nil
	}

	return current == "" || current == clientSessionID, nil
}

func (s *fakeSaveStore) UpdateActiveSession(uuid []byte, clientSessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.active[uuidKey(uuid)] = clientSessionID
	s.activeSwitchAttempts++
	return nil
}

func (s *fakeSaveStore) ActiveID(uuid []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[uuidKey(uuid)]
}

func (s *fakeSaveStore) FetchTrainerIds(uuid []byte) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// The accounts row always exists for an authenticated token and the
	// trainerId/secretId columns default to 0, so absence in the fake means
	// "not yet assigned", not "no account".
	ids := s.trainer[uuidKey(uuid)]
	return ids[0], ids[1], nil
}

func (s *fakeSaveStore) UpdateTrainerIds(trainerID int, secretID int, uuid []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.trainer[uuidKey(uuid)] = [2]int{trainerID, secretID}
	return nil
}

func (s *fakeSaveStore) ReadSystemSaveData(uuid []byte) (defs.SystemSaveData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	save, ok := s.system[uuidKey(uuid)]
	if !ok {
		return defs.SystemSaveData{}, sql.ErrNoRows
	}
	return save, nil
}

func (s *fakeSaveStore) GetSystemSaveFromS3(uuid []byte) (defs.SystemSaveData, error) {
	return s.ReadSystemSaveData(uuid)
}

func (s *fakeSaveStore) StoreSystemSaveData(uuid []byte, data defs.SystemSaveData) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.systemWriteAttempts++
	if s.failSystemWrite {
		return errors.New("injected system store failure")
	}
	s.system[uuidKey(uuid)] = data
	return nil
}

func (s *fakeSaveStore) StoreSystemSaveDataS3(uuid []byte, data defs.SystemSaveData) error {
	return s.StoreSystemSaveData(uuid, data)
}

func (s *fakeSaveStore) DeleteSystemSaveData(uuid []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.system, uuidKey(uuid))
	return nil
}

func (s *fakeSaveStore) UpdateAccountStats(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.failStatsWrite {
		return errors.New("injected stats update failure")
	}
	if m, ok := stats.(map[string]any); ok {
		if pt, ok := m["playTime"].(float64); ok {
			s.statsPlayTime[uuidKey(uuid)] = pt
		}
	}
	return nil
}

func (s *fakeSaveStore) ReadSessionSaveData(uuid []byte, slot int) (defs.SessionSaveData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	bySlot, ok := s.session[uuidKey(uuid)]
	if !ok {
		return defs.SessionSaveData{}, sql.ErrNoRows
	}
	save, ok := bySlot[slot]
	if !ok {
		return defs.SessionSaveData{}, sql.ErrNoRows
	}
	return save, nil
}

func (s *fakeSaveStore) StoreSessionSaveData(uuid []byte, data defs.SessionSaveData, slot int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sessionWriteAttempts++
	key := uuidKey(uuid)
	if s.session[key] == nil {
		s.session[key] = map[int]defs.SessionSaveData{}
	}
	s.session[key][slot] = data
	return nil
}

func (s *fakeSaveStore) DeleteSessionSaveData(uuid []byte, slot int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bySlot, ok := s.session[uuidKey(uuid)]; ok {
		delete(bySlot, slot)
	}
	return nil
}

func (s *fakeSaveStore) UpdateAccountLastActivity(uuid []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivityUpdates++
	return nil
}

func (s *fakeSaveStore) GetDailyRunSeed() (string, error) { return s.dailySeed, nil }

func (s *fakeSaveStore) TryAddSeedCompletion(uuid []byte, seed string, mode int) (bool, error) {
	return true, nil
}

func (s *fakeSaveStore) ReadSeedCompleted(uuid []byte, seed string) (bool, error) { return false, nil }

func (s *fakeSaveStore) AddOrUpdateAccountDailyRun(uuid []byte, score int, waveCompleted int) error {
	return nil
}

func (s *fakeSaveStore) SetAccountBanned(uuid []byte, banned bool) error { return nil }

// BeginSaveSync takes the store mutex for the whole transaction, emulating the
// row lock held by the MySQL transaction (SELECT ... FOR UPDATE). The fake
// transaction applies changes immediately but records an undo log so a
// failed handler can roll every write back.
func (s *fakeSaveStore) BeginSaveSync(ctx context.Context) (db.SaveSyncTx, error) {
	_ = ctx
	s.mu.Lock()
	return &fakeSyncTx{store: s}, nil
}

// fakeSyncTx is the in-memory transaction double. Its method set matches
// db.SaveSyncTx exactly.
type fakeSyncTx struct {
	store *fakeSaveStore
	once  sync.Once

	undo []func()

	committed bool
}

func (t *fakeSyncTx) rollbackUndo() {
	for i := len(t.undo) - 1; i >= 0; i-- {
		t.undo[i]()
	}
	t.undo = nil
}

func (t *fakeSyncTx) Commit() error {
	t.committed = true
	t.once.Do(func() { t.store.mu.Unlock() })
	return nil
}

func (t *fakeSyncTx) Rollback() error {
	t.rollbackUndo()
	t.once.Do(func() { t.store.mu.Unlock() })
	return nil
}

func (t *fakeSyncTx) LockActiveClientSession(uuid []byte) (string, bool, error) {
	current, ok := t.store.active[uuidKey(uuid)]
	return current, ok, nil
}

func (t *fakeSyncTx) ClaimActiveClientSession(uuid []byte, clientSessionID string) error {
	key := uuidKey(uuid)
	_, existed := t.store.active[key]
	old := t.store.active[key]
	t.undo = append(t.undo, func() {
		if existed {
			t.store.active[key] = old
		} else {
			delete(t.store.active, key)
		}
	})
	t.store.active[key] = clientSessionID
	return nil
}

func (t *fakeSyncTx) UpdateAccountLastActivityTx(uuid []byte) error {
	t.store.lastActivityUpdates++
	return nil
}

func (t *fakeSyncTx) FetchTrainerIdsTx(uuid []byte) (int, int, error) {
	ids := t.store.trainer[uuidKey(uuid)]
	return ids[0], ids[1], nil
}

func (t *fakeSyncTx) UpdateTrainerIdsTx(trainerID int, secretID int, uuid []byte) error {
	key := uuidKey(uuid)
	old, existed := t.store.trainer[key]
	t.undo = append(t.undo, func() {
		if existed {
			t.store.trainer[key] = old
		} else {
			delete(t.store.trainer, key)
		}
	})
	t.store.trainer[key] = [2]int{trainerID, secretID}
	return nil
}

func (t *fakeSyncTx) ReadSystemSaveDataTx(uuid []byte) (defs.SystemSaveData, error) {
	save, ok := t.store.system[uuidKey(uuid)]
	if !ok {
		return defs.SystemSaveData{}, sql.ErrNoRows
	}
	return save, nil
}

func (t *fakeSyncTx) StoreSystemSaveDataTx(uuid []byte, data defs.SystemSaveData) error {
	t.store.systemWriteAttempts++
	if t.store.failSystemWrite {
		return errors.New("injected system store failure")
	}

	key := uuidKey(uuid)
	old, existed := t.store.system[key]
	t.undo = append(t.undo, func() {
		if existed {
			t.store.system[key] = old
		} else {
			delete(t.store.system, key)
		}
	})
	t.store.system[key] = data
	return nil
}

func (t *fakeSyncTx) UpdateAccountStatsTx(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error {
	if t.store.failStatsWrite {
		return errors.New("injected stats update failure")
	}

	key := uuidKey(uuid)
	old, existed := t.store.statsPlayTime[key]
	var newPlayTime float64
	if m, ok := stats.(map[string]any); ok {
		newPlayTime, _ = m["playTime"].(float64)
	}
	t.undo = append(t.undo, func() {
		if existed {
			t.store.statsPlayTime[key] = old
		} else {
			delete(t.store.statsPlayTime, key)
		}
	})
	t.store.statsPlayTime[key] = newPlayTime
	return nil
}

func (t *fakeSyncTx) ReadSessionSaveDataTx(uuid []byte, slot int) (defs.SessionSaveData, error) {
	bySlot, ok := t.store.session[uuidKey(uuid)]
	if !ok {
		return defs.SessionSaveData{}, sql.ErrNoRows
	}
	save, ok := bySlot[slot]
	if !ok {
		return defs.SessionSaveData{}, sql.ErrNoRows
	}
	return save, nil
}

func (t *fakeSyncTx) StoreSessionSaveDataTx(uuid []byte, data defs.SessionSaveData, slot int) error {
	t.store.sessionWriteAttempts++
	key := uuidKey(uuid)
	if t.store.session[key] == nil {
		t.store.session[key] = map[int]defs.SessionSaveData{}
	}
	old, existed := t.store.session[key][slot]
	t.undo = append(t.undo, func() {
		if existed {
			t.store.session[key][slot] = old
		} else {
			delete(t.store.session[key], slot)
		}
	})
	t.store.session[key][slot] = data
	return nil
}

// ---------------------------------------------------------------------------
// HTTP test harness
// ---------------------------------------------------------------------------

type testEnv struct {
	store  *fakeSaveStore
	server *httptest.Server
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	store := newFakeSaveStore()
	handlers := api.NewSavedataHandlers(store)
	mux := http.NewServeMux()
	handlers.RegisterRoutes(mux)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return &testEnv{store: store, server: server}
}

func (e *testEnv) request(t *testing.T, method, path string, body any) (int, string) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequest(method, e.server.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", base64.StdEncoding.EncodeToString(testToken))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http request: %v", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, string(raw)
}

func (e *testEnv) updateAll(t *testing.T, clientSessionID string, slot int, system defs.SystemSaveData, session defs.SessionSaveData) (int, string) {
	t.Helper()
	body := map[string]any{
		"system":          system,
		"session":         session,
		"sessionSlotId":   slot,
		"clientSessionId": clientSessionID,
	}
	return e.request(t, http.MethodPost, "/savedata/updateall", body)
}

func (e *testEnv) getSystem(t *testing.T, clientSessionID string) defs.SystemSaveData {
	t.Helper()
	code, raw := e.request(t, http.MethodGet, "/savedata/system/get?clientSessionId="+clientSessionID, nil)
	if code != http.StatusOK {
		t.Fatalf("GET system/get = %d, body: %s", code, raw)
	}
	var save defs.SystemSaveData
	if err := json.Unmarshal([]byte(raw), &save); err != nil {
		t.Fatalf("decode system save: %v\nbody: %s", err, raw)
	}
	return save
}

func (e *testEnv) getSession(t *testing.T, slot int, clientSessionID string) defs.SessionSaveData {
	t.Helper()
	code, raw := e.request(t, http.MethodGet,
		"/savedata/session/get?slot="+strconv.Itoa(slot)+"&clientSessionId="+clientSessionID, nil)
	if code != http.StatusOK {
		t.Fatalf("GET session/get = %d, body: %s", code, raw)
	}
	var save defs.SessionSaveData
	if err := json.Unmarshal([]byte(raw), &save); err != nil {
		t.Fatalf("decode session save: %v\nbody: %s", err, raw)
	}
	return save
}

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

const testVersion = "1.12.0.10"

func validMigrators() map[string]int {
	return map[string]int{"1.12.0.10-removeInvalidStarterAndDexData": 1}
}

func systemFixture(playTime float64, version string, migrators map[string]int) defs.SystemSaveData {
	if migrators == nil {
		migrators = validMigrators()
	}
	return defs.SystemSaveData{
		TrainerId:        1001,
		SecretId:         2002,
		GameStats:        map[string]any{"playTime": playTime, "battles": float64(10), "pokemonSeen": float64(50)},
		VoucherCounts:    map[string]int{"0": 2, "1": 1},
		GameVersion:      version,
		AppliedMigrators: migrators,
	}
}

func sessionFixture(seed string, wave int) defs.SessionSaveData {
	return defs.SessionSaveData{
		Seed:       seed,
		WaveIndex:  wave,
		GameMode:   0,
		BattleType: 2,
		PlayTime:   120,
	}
}

// seedBaseline installs a pre-existing system + slot save and an active
// client session, matching the state after a successful earlier sync.
func seedBaseline(e *testEnv) {
	e.store.mu.Lock()
	defer e.store.mu.Unlock()

	key := uuidKey(testUUID)
	e.store.active[key] = "tab-active"
	e.store.trainer[key] = [2]int{1001, 2002}
	e.store.system[key] = systemFixture(100, testVersion, validMigrators())
	e.store.session[key] = map[int]defs.SessionSaveData{0: sessionFixture("seed-alpha", 5)}
	e.store.statsPlayTime[key] = 100
}

func playTimeOf(system defs.SystemSaveData) float64 {
	stats, ok := system.GameStats.(map[string]any)
	if !ok {
		return -1
	}
	pt, _ := stats["playTime"].(float64)
	return pt
}

func assertBaselineIntact(t *testing.T, e *testEnv) {
	t.Helper()

	system := e.getSystem(t, "tab-active")
	if got := playTimeOf(system); got != 100 {
		t.Errorf("system playTime after failed sync = %v, want 100", got)
	}

	session := e.getSession(t, 0, "tab-active")
	if session.Seed != "seed-alpha" || session.WaveIndex != 5 {
		t.Errorf("session after failed sync = seed %q wave %d, want seed-alpha wave 5", session.Seed, session.WaveIndex)
	}

	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	if got := e.store.statsPlayTime[uuidKey(testUUID)]; got != 100 {
		t.Errorf("accountStats playTime after failed sync = %v, want 100", got)
	}
}

// ---------------------------------------------------------------------------
// Required scenario 1: normal sync succeeds and both saves are persisted.
// ---------------------------------------------------------------------------

func TestUpdateAllNormalSyncSuccess(t *testing.T) {
	e := newTestEnv(t)

	// First contact: no active row exists; the submitted session claims it.
	code, body := e.updateAll(t, "tab-1", 0,
		systemFixture(10, testVersion, nil),
		sessionFixture("seed-new", 1))
	if code != http.StatusOK {
		t.Fatalf("updateall status = %d, body: %s", code, body)
	}

	if got := e.store.ActiveID(testUUID); got != "tab-1" {
		t.Fatalf("active session = %q, want tab-1 (first-contact claim)", got)
	}

	// Read both saves back through the real GET handler entry points.
	system := e.getSystem(t, "tab-1")
	if system.TrainerId != 1001 || system.SecretId != 2002 {
		t.Errorf("trainer/secret ids = %d/%d, want 1001/2002", system.TrainerId, system.SecretId)
	}
	if got := playTimeOf(system); got != 10 {
		t.Errorf("stored system playTime = %v, want 10", got)
	}
	if system.GameVersion != testVersion {
		t.Errorf("stored gameVersion = %q, want %q", system.GameVersion, testVersion)
	}

	session := e.getSession(t, 0, "tab-1")
	if session.Seed != "seed-new" || session.WaveIndex != 1 {
		t.Errorf("stored session = seed %q wave %d, want seed-new wave 1", session.Seed, session.WaveIndex)
	}

	e.store.mu.Lock()
	ids := e.store.trainer[uuidKey(testUUID)]
	statsPT := e.store.statsPlayTime[uuidKey(testUUID)]
	e.store.mu.Unlock()
	if ids != [2]int{1001, 2002} {
		t.Errorf("trainer ids row = %v, want [1001 2002]", ids)
	}
	if statsPT != 10 {
		t.Errorf("accountStats playTime = %v, want 10", statsPT)
	}
}

// ---------------------------------------------------------------------------
// Required scenario 2: an inactive session is rejected with zero writes, and
// switching via the real switch entry points invalidates the old id.
// ---------------------------------------------------------------------------

func TestUpdateAllInactiveSessionRejected(t *testing.T) {
	e := newTestEnv(t)
	seedBaseline(e)

	// A stale tab presents a clientSessionId that is not active. Its payload
	// would otherwise pass every content validation; the fence must reject it
	// before any write.
	code, body := e.updateAll(t, "stale-tab", 0,
		systemFixture(999, testVersion, nil),
		sessionFixture("seed-alpha", 99))
	if code != http.StatusBadRequest {
		t.Fatalf("inactive updateall status = %d, want 400; body: %s", code, body)
	}
	if !strings.Contains(body, "not active") {
		t.Errorf("error body %q does not mention inactive session", body)
	}

	assertBaselineIntact(t, e)

	e.store.mu.Lock()
	sysAttempts := e.store.systemWriteAttempts
	sessAttempts := e.store.sessionWriteAttempts
	active := e.store.active[uuidKey(testUUID)]
	e.store.mu.Unlock()
	if sysAttempts != 0 || sessAttempts != 0 {
		t.Errorf("inactive sync produced write attempts: system=%d session=%d, want 0/0", sysAttempts, sessAttempts)
	}
	if active != "tab-active" {
		t.Errorf("active session changed to %q after rejected sync", active)
	}

	// Switch through the real /savedata/session/get entry point (the client's
	// tab-load switch call). The old id must be invalid immediately.
	code, raw := e.request(t, http.MethodGet,
		"/savedata/session/get?slot=0&clientSessionId=tab-new", nil)
	if code != http.StatusOK {
		t.Fatalf("session/get switch status = %d, body: %s", code, raw)
	}
	if got := e.store.ActiveID(testUUID); got != "tab-new" {
		t.Fatalf("active after switch = %q, want tab-new", got)
	}

	// Old session is now rejected.
	code, body = e.updateAll(t, "tab-active", 0,
		systemFixture(100, testVersion, nil),
		sessionFixture("seed-alpha", 5))
	if code != http.StatusBadRequest || !strings.Contains(body, "not active") {
		t.Fatalf("old session after switch: status=%d body=%s, want 400 not active", code, body)
	}

	// New active session can sync with valid monotonic data.
	code, body = e.updateAll(t, "tab-new", 0,
		systemFixture(150, testVersion, nil),
		sessionFixture("seed-alpha", 8))
	if code != http.StatusOK {
		t.Fatalf("new active session sync status = %d, body: %s", code, body)
	}

	system := e.getSystem(t, "tab-new")
	if got := playTimeOf(system); got != 150 {
		t.Errorf("playTime after switcher sync = %v, want 150", got)
	}
	session := e.getSession(t, 0, "tab-new")
	if session.WaveIndex != 8 {
		t.Errorf("wave after switcher sync = %d, want 8", session.WaveIndex)
	}
}

// ---------------------------------------------------------------------------
// Required scenario 3: a failure mid-write rolls both saves (and stats) back
// to their pre-sync state; a retry after the fault clears succeeds.
// ---------------------------------------------------------------------------

func TestUpdateAllMidWriteFailureRollsBack(t *testing.T) {
	t.Run("system write fails after slot write", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)
		e.store.failSystemWrite = true

		code, body := e.updateAll(t, "tab-active", 0,
			systemFixture(200, testVersion, nil),
			sessionFixture("seed-alpha", 9))
		if code != http.StatusInternalServerError {
			t.Fatalf("failing sync status = %d, want 500; body: %s", code, body)
		}
		if !strings.Contains(body, "injected system store failure") {
			t.Errorf("error body %q does not contain injected failure", body)
		}

		assertBaselineIntact(t, e)

		// Once the fault is gone, the same sync succeeds and persists both.
		e.store.failSystemWrite = false
		code, body = e.updateAll(t, "tab-active", 0,
			systemFixture(200, testVersion, nil),
			sessionFixture("seed-alpha", 9))
		if code != http.StatusOK {
			t.Fatalf("retry after rollback status = %d, body: %s", code, body)
		}

		system := e.getSystem(t, "tab-active")
		if got := playTimeOf(system); got != 200 {
			t.Errorf("playTime after retry = %v, want 200", got)
		}
		session := e.getSession(t, 0, "tab-active")
		if session.WaveIndex != 9 {
			t.Errorf("wave after retry = %d, want 9", session.WaveIndex)
		}
	})

	t.Run("stats write fails after slot write", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)
		e.store.failStatsWrite = true

		code, body := e.updateAll(t, "tab-active", 0,
			systemFixture(200, testVersion, nil),
			sessionFixture("seed-alpha", 9))
		if code != http.StatusInternalServerError {
			t.Fatalf("failing sync status = %d, want 500; body: %s", code, body)
		}
		if !strings.Contains(body, "injected stats update failure") {
			t.Errorf("error body %q does not contain injected failure", body)
		}

		assertBaselineIntact(t, e)
	})
}

// ---------------------------------------------------------------------------
// Validation failures must also leave no partial writes.
// ---------------------------------------------------------------------------

func TestUpdateAllValidationFailuresAreAtomic(t *testing.T) {
	t.Run("playtime lower than stored", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)

		code, body := e.updateAll(t, "tab-active", 0,
			systemFixture(50, testVersion, nil),
			sessionFixture("seed-alpha", 9))
		if code != http.StatusBadRequest || !strings.Contains(body, "existing playtime is greater") {
			t.Fatalf("status=%d body=%s, want 400 playtime error", code, body)
		}
		assertBaselineIntact(t, e)
	})

	t.Run("slot wave index regressed for same seed", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)

		code, body := e.updateAll(t, "tab-active", 0,
			systemFixture(200, testVersion, nil),
			sessionFixture("seed-alpha", 3))
		if code != http.StatusBadRequest || !strings.Contains(body, "existing wave index is greater") {
			t.Fatalf("status=%d body=%s, want 400 wave error", code, body)
		}
		assertBaselineIntact(t, e)
	})

	t.Run("trainer secret id mismatch", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)

		sys := systemFixture(200, testVersion, nil)
		sys.TrainerId = 9999
		code, body := e.updateAll(t, "tab-active", 0,
			sys, sessionFixture("seed-alpha", 9))
		if code != http.StatusBadRequest || !strings.Contains(body, "ID does not match") {
			t.Fatalf("status=%d body=%s, want 400 id mismatch", code, body)
		}
		assertBaselineIntact(t, e)
	})

	if defs.IsBeta {
		t.Run("version and migrator checks stripped in beta", func(t *testing.T) {
			t.Skip("version/migrator validation is compile-time disabled in beta builds")
		})
		return
	}

	t.Run("client version below minimum", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)

		code, body := e.updateAll(t, "tab-active", 0,
			systemFixture(200, "1.11.0.0", nil),
			sessionFixture("seed-alpha", 9))
		if code != http.StatusBadRequest || !strings.Contains(body, "below minimum game version") {
			t.Fatalf("status=%d body=%s, want 400 version-too-low", code, body)
		}
		assertBaselineIntact(t, e)
	})

	t.Run("existing save version greater", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)
		// Raise the stored version above the submitted one while keeping the
		// migrator set identical.
		e.store.mu.Lock()
		baseline := e.store.system[uuidKey(testUUID)]
		baseline.GameVersion = "1.12.5.0"
		e.store.system[uuidKey(testUUID)] = baseline
		e.store.mu.Unlock()

		code, body := e.updateAll(t, "tab-active", 0,
			systemFixture(200, testVersion, validMigrators()),
			sessionFixture("seed-alpha", 9))
		if code != http.StatusBadRequest || !strings.Contains(body, "existing version is greater") {
			t.Fatalf("status=%d body=%s, want 400 existing-version-greater", code, body)
		}
		assertBaselineIntact(t, e)
	})

	t.Run("migrators desynced", func(t *testing.T) {
		e := newTestEnv(t)
		seedBaseline(e)

		badMigrators := map[string]int{"1.12.0.10-removeInvalidStarterAndDexData": 999}
		code, body := e.updateAll(t, "tab-active", 0,
			systemFixture(200, testVersion, badMigrators),
			sessionFixture("seed-alpha", 9))
		if code != http.StatusBadRequest || !strings.Contains(body, "migrators desynced") {
			t.Fatalf("status=%d body=%s, want 400 migrator error", code, body)
		}
		assertBaselineIntact(t, e)
	})
}

// ---------------------------------------------------------------------------
// Switch entry points /verify and /get update the active session and report
// the server state when the presented id is not active.
// ---------------------------------------------------------------------------

func TestSystemVerifyAndGetSwitchActiveSession(t *testing.T) {
	e := newTestEnv(t)
	seedBaseline(e)

	// /savedata/system/verify with a new id: valid=false, switches active,
	// and returns the stored system save for reconciliation.
	code, raw := e.request(t, http.MethodGet,
		"/savedata/system/verify?clientSessionId=tab-verify", nil)
	if code != http.StatusOK {
		t.Fatalf("verify status = %d, body: %s", code, raw)
	}
	var verifyResp api.SystemVerifyResponse
	if err := json.Unmarshal([]byte(raw), &verifyResp); err != nil {
		t.Fatalf("decode verify response: %v", err)
	}
	if verifyResp.Valid {
		t.Errorf("verify for non-active id reported valid=true")
	}
	if verifyResp.SystemData.TrainerId != 1001 {
		t.Errorf("verify systemData trainerId = %d, want 1001", verifyResp.SystemData.TrainerId)
	}
	if got := e.store.ActiveID(testUUID); got != "tab-verify" {
		t.Fatalf("active after verify = %q, want tab-verify", got)
	}

	// The previous active id can no longer sync.
	code, body := e.updateAll(t, "tab-active", 0,
		systemFixture(100, testVersion, nil),
		sessionFixture("seed-alpha", 5))
	if code != http.StatusBadRequest || !strings.Contains(body, "not active") {
		t.Fatalf("old id after verify: status=%d body=%s", code, body)
	}

	// /savedata/system/get also acts as a switch entry.
	system := e.getSystem(t, "tab-get")
	if system.TrainerId != 1001 {
		t.Errorf("system/get returned unexpected trainer id %d", system.TrainerId)
	}
	if got := e.store.ActiveID(testUUID); got != "tab-get" {
		t.Fatalf("active after system/get = %q, want tab-get", got)
	}

	code, body = e.updateAll(t, "tab-verify", 0,
		systemFixture(100, testVersion, nil),
		sessionFixture("seed-alpha", 5))
	if code != http.StatusBadRequest || !strings.Contains(body, "not active") {
		t.Fatalf("verify-id after get switch: status=%d body=%s", code, body)
	}
}

// ---------------------------------------------------------------------------
// Required scenario 4: concurrent session switches leave exactly one active
// id, and only that id can successfully sync afterwards (and under a
// concurrent sync burst).
// ---------------------------------------------------------------------------

func TestConcurrentSessionSwitchOnlyOneWritable(t *testing.T) {
	e := newTestEnv(t)
	seedBaseline(e)

	const rounds = 25
	for round := 0; round < rounds; round++ {
		start := make(chan struct{})
		var wg sync.WaitGroup

		switchRequest := func(id, endpoint string) {
			defer wg.Done()
			<-start

			var path string
			switch endpoint {
			case "verify":
				path = "/savedata/system/verify?clientSessionId=" + id
			case "system-get":
				path = "/savedata/system/get?clientSessionId=" + id
			case "session-get":
				path = "/savedata/session/get?slot=0&clientSessionId=" + id
			}

			code, raw := e.request(t, http.MethodGet, path, nil)
			if code != http.StatusOK {
				t.Errorf("round %d switch %s via %s: status=%d body=%s", round, id, endpoint, code, raw)
			}
		}

		// Two competing sessions, each switching through both named entry
		// points, all released simultaneously.
		for _, id := range []string{"tab-A", "tab-B"} {
			for _, endpoint := range []string{"verify", "system-get", "session-get"} {
				wg.Add(1)
				go switchRequest(id, endpoint)
			}
		}
		close(start)
		wg.Wait()

		winner := e.store.ActiveID(testUUID)
		if winner != "tab-A" && winner != "tab-B" {
			t.Fatalf("round %d: active session = %q, want exactly tab-A or tab-B", round, winner)
		}

		// Monotonic payloads so the winner's content validation passes
		// regardless of which round/history preceded it.
		playTime := float64(100 + round*10)
		wave := 5 + round

		for _, id := range []string{"tab-A", "tab-B"} {
			code, body := e.updateAll(t, id, 0,
				systemFixture(playTime, testVersion, nil),
				sessionFixture("seed-alpha", wave))
			if id == winner {
				if code != http.StatusOK {
					t.Fatalf("round %d winner %s sync failed: status=%d body=%s", round, id, code, body)
				}
			} else if code != http.StatusBadRequest || !strings.Contains(body, "not active") {
				t.Fatalf("round %d loser %s: status=%d body=%s, want 400 not active", round, id, code, body)
			}
		}
	}

	// Final concurrent sync burst against the settled winner: every winner
	// request serializes on the transaction lock and succeeds (equal
	// monotonic values), every loser request is fenced out.
	winner := e.store.ActiveID(testUUID)
	loser := "tab-B"
	if winner == "tab-B" {
		loser = "tab-A"
	}

	const burst = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	var resultMu sync.Mutex
	var results []struct {
		id   string
		code int
	}
	for i := 0; i < burst; i++ {
		for _, id := range []string{winner, loser} {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				<-start
				code, _ := e.updateAll(t, id, 0,
					systemFixture(100+rounds*10+1, testVersion, nil),
					sessionFixture("seed-alpha", 5+rounds+1))
				resultMu.Lock()
				results = append(results, struct {
					id   string
					code int
				}{id: id, code: code})
				resultMu.Unlock()
			}(id)
		}
	}
	close(start)
	wg.Wait()

	winnerOK, loserRejected := 0, 0
	for _, result := range results {
		if result.id == winner && result.code == http.StatusOK {
			winnerOK++
		}
		if result.id == loser && result.code == http.StatusBadRequest {
			loserRejected++
		}
	}
	if winnerOK != burst {
		t.Errorf("concurrent burst: %d/%d winner (%s) syncs succeeded", winnerOK, burst, winner)
	}
	if loserRejected != burst {
		t.Errorf("concurrent burst: %d/%d loser (%s) syncs rejected with 400", loserRejected, burst, loser)
	}

	// Deterministic post-burst invariant: the settled active id is still the
	// only writable session.
	if got := e.store.ActiveID(testUUID); got != winner {
		t.Fatalf("active changed after burst: %q, want %q", got, winner)
	}
	if code, _ := e.updateAll(t, winner, 0,
		systemFixture(100+rounds*10+2, testVersion, nil),
		sessionFixture("seed-alpha", 5+rounds+2)); code != http.StatusOK {
		t.Errorf("winner post-burst sync failed with %d", code)
	}
	if code, body := e.updateAll(t, loser, 0,
		systemFixture(100+rounds*10+2, testVersion, nil),
		sessionFixture("seed-alpha", 5+rounds+2)); code != http.StatusBadRequest {
		t.Errorf("loser post-burst sync status=%d body=%s, want 400", code, body)
	}
}
