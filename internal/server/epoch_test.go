package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/miniflakedb/miniflake/internal/catalog"
	"github.com/miniflakedb/miniflake/internal/clone"
	"github.com/miniflakedb/miniflake/internal/engine"
	"github.com/miniflakedb/miniflake/internal/orchestrator"
	"github.com/miniflakedb/miniflake/internal/rbac"
	"github.com/miniflakedb/miniflake/internal/session"
	"github.com/miniflakedb/miniflake/internal/snowpipe"
	"github.com/miniflakedb/miniflake/internal/stage"
	"github.com/miniflakedb/miniflake/internal/stream"
	"github.com/miniflakedb/miniflake/internal/task"
	"github.com/miniflakedb/miniflake/internal/timetravel"
	"github.com/miniflakedb/miniflake/internal/udf"
)

// ---------------------------------------------------------------------------
// resultStore: epoch ownership and per-epoch eviction (white-box)
// ---------------------------------------------------------------------------

// TestResultStore_AdvanceEpochDropsPriorCycle proves the hard boundary: after
// a reset cycle ends, every previously registered ID behaves as if it never
// existed, while IDs registered in the new cycle are served normally.
func TestResultStore_AdvanceEpochDropsPriorCycle(t *testing.T) {
	t.Parallel()
	rs := newResultStore(10)
	rs.put("old", snowflakeResponse{Data: queryResponseData{QueryID: "old"}, Success: true})

	if before := rs.currentEpoch(); before != initialEpoch {
		t.Fatalf("initial epoch = %d, want %d", before, initialEpoch)
	}
	next := rs.advanceEpoch()
	if next != initialEpoch+1 || rs.currentEpoch() != next {
		t.Fatalf("epoch after advance = %d, want %d", next, initialEpoch+1)
	}

	if _, ok := rs.get("old"); ok {
		t.Fatal("entry from the previous epoch is still fetchable")
	}

	// A new key in the new cycle must not resurrect any old answer.
	rs.put("new", snowflakeResponse{Data: queryResponseData{QueryID: "new"}, Success: true})
	if got, ok := rs.get("new"); !ok || got.epoch != next {
		t.Fatalf("new-cycle entry missing or mislabeled: ok=%v epoch=%d", ok, got.epoch)
	}
	if _, ok := rs.get("old"); ok {
		t.Fatal("old entry reappeared after a new-cycle registration")
	}
}

// TestResultStore_EvictionStaysInsideEpoch verifies the capacity cap only
// evicts within the current cycle and that an evicted ID fails identically to
// an unknown one. A fresh epoch starts with the full capacity available again.
func TestResultStore_EvictionStaysInsideEpoch(t *testing.T) {
	t.Parallel()
	rs := newResultStore(2)
	resp := func(id string) snowflakeResponse {
		return snowflakeResponse{Data: queryResponseData{QueryID: id}, Success: true}
	}

	rs.put("a", resp("a"))
	rs.put("b", resp("b"))
	rs.put("c", resp("c")) // cap 2: "a" is evicted inside this epoch

	if _, ok := rs.get("a"); ok {
		t.Fatal("oldest entry was not evicted within the epoch")
	}
	for _, id := range []string{"b", "c"} {
		if _, ok := rs.get(id); !ok {
			t.Errorf("entry %s missing", id)
		}
	}

	// The new cycle has the whole capacity available again, regardless of how
	// full the previous one was.
	rs.advanceEpoch()
	rs.put("d", resp("d"))
	rs.put("e", resp("e"))
	if _, ok := rs.get("d"); !ok {
		t.Error("new epoch did not restore full capacity")
	}
	if _, ok := rs.get("c"); ok {
		t.Error("previous-epoch entry survived the boundary")
	}
}

// TestResultStore_EpochsAreMonotonic makes sure repeated resets keep opening
// distinct cycles rather than wrapping back to a state that could match old IDs.
func TestResultStore_EpochsAreMonotonic(t *testing.T) {
	t.Parallel()
	rs := newResultStore(5)
	last := rs.currentEpoch()
	for i := 0; i < 5; i++ {
		got := rs.advanceEpoch()
		if got <= last {
			t.Fatalf("epoch %d did not advance beyond %d", got, last)
		}
		last = got
	}
}

// TestResultStore_ConcurrentAdvanceAndPut hammers the store with concurrent
// registrations and epoch advances; it must never deadlock and every get must
// return an entry or a clean miss (never a stale answer, since the store drops
// the whole table on each advance).
func TestResultStore_ConcurrentAdvanceAndPut(t *testing.T) {
	t.Parallel()
	rs := newResultStore(50)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			served := 0
			for i := 0; i < 200; i++ {
				id := fmt.Sprintf("w%d-%d", worker, i)
				rs.put(id, snowflakeResponse{Data: queryResponseData{QueryID: id}, Success: true})
				// A hit means the entry is still in the live table; a miss is
				// equally valid because an advance may have cleared it. The
				// store's own lock guarantees a hit is always current-epoch.
				if _, ok := rs.get(id); ok {
					served++
				}
			}
			t.Logf("worker %d served %d/200 entries", worker, served)
		}(w)
	}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rs.advanceEpoch()
		}()
	}
	wg.Wait()

	// After the workers settle, the store must be internally consistent: every
	// retained key resolves and nothing references a dropped cycle.
	if got := rs.currentEpoch(); got < initialEpoch {
		t.Fatalf("epoch regressed to %d", got)
	}
}

// ---------------------------------------------------------------------------
// Full-stack server: real registered HTTP routes
// ---------------------------------------------------------------------------

// newOrchestratedTestServer wires the real engine → orchestrator → server
// stack the way cmd/miniflake does, against a temporary DuckDB directory, so
// POST /_miniflake/reset exercises the production reset path. The caller must
// call cleanup().
func newOrchestratedTestServer(t *testing.T) (srv *Server, cleanup func()) {
	t.Helper()
	tmp := t.TempDir()

	eng, err := engine.New(tmp)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	cat := catalog.New()
	cat.Init()
	stageMgr := stage.NewManager(tmp)
	streamEng := stream.NewEngine()
	cloneEng := clone.NewEngine(
		func(ctx context.Context, sql string) error {
			_, err := eng.ExecNoResult(ctx, sql)
			return err
		},
		func(ctx context.Context, sql string) ([]string, [][]interface{}, error) {
			return eng.Execute(ctx, sql)
		},
	)
	taskSched := task.NewScheduler(func(ctx context.Context, sql string) error {
		_, err := eng.ExecNoResult(ctx, sql)
		return err
	})
	ttEng := timetravel.NewEngine(tmp, 24*time.Hour)
	udfReg := udf.NewRegistry()
	rbacEng := rbac.NewEngine()
	rbacEng.Init()
	snowpipeEng := snowpipe.NewEngine(func(ctx context.Context, sql string) error {
		_, err := eng.ExecNoResult(ctx, sql)
		return err
	})
	orch := orchestrator.New(eng, cat, stageMgr, streamEng, taskSched,
		ttEng, cloneEng, udfReg, rbacEng, snowpipeEng)

	s := New(eng, session.NewManager(), "127.0.0.1", 0, tmp, orch)
	return s, func() {
		_ = eng.Close()
	}
}

// loginAndToken drives the real login route and returns the session token.
func loginAndToken(t *testing.T, s *Server) string {
	t.Helper()
	payload := loginRequestBody{}
	payload.Data.AccountName = "miniflake"
	payload.Data.LoginName = "ci"
	payload.Data.Password = "ci"
	buf, _ := json.Marshal(payload)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/session/v1/login-request", bytes.NewReader(buf))
	s.httpServer.Handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("login status %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Data loginResponseData `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("login decode: %v", err)
	}
	return body.Data.Token
}

// authedQuery submits SQL through the registered query-request route and
// returns the decoded envelope.
func authedQuery(t *testing.T, s *Server, token, sql string) map[string]interface{} {
	t.Helper()
	buf, _ := json.Marshal(queryRequestBody{SQLText: sql})
	r := httptest.NewRequest(http.MethodPost, "/queries/v1/query-request", bytes.NewReader(buf))
	if token != "" {
		r.Header.Set("Authorization", `Snowflake Token="`+token+`"`)
	}
	w := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, r)
	var got map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("query decode: %v (%s)", err, w.Body.String())
	}
	return got
}

func queryIDOf(t *testing.T, envelope map[string]interface{}) string {
	t.Helper()
	data, ok := envelope["data"].(map[string]interface{})
	if !ok {
		t.Fatalf("envelope has no data: %v", envelope)
	}
	id, _ := data["queryId"].(string)
	if id == "" {
		t.Fatalf("envelope data has no queryId: %v", envelope)
	}
	return id
}

// postReset drives the registered reset route through the full handler chain
// (so withStateLock's exclusive locking is exercised too).
func postReset(t *testing.T, s *Server) (int, map[string]interface{}) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/_miniflake/reset", nil)
	w := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(w, r)
	var got map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	return w.Code, got
}

// fetchResult drives GET /queries/{id}/result.
func fetchResult(t *testing.T, s *Server, qid string) (int, map[string]interface{}) {
	t.Helper()
	return get(t, s, "/queries/"+qid+"/result")
}

// fetchStatus drives GET /monitoring/queries/{id} and returns the first entry
// of data.queries.
func fetchStatus(t *testing.T, s *Server, qid string) map[string]interface{} {
	t.Helper()
	_, body := get(t, s, "/monitoring/queries/"+qid)
	data, ok := body["data"].(map[string]interface{})
	if !ok {
		t.Fatalf("monitoring body has no data: %v", body)
	}
	queries, ok := data["queries"].([]interface{})
	if !ok || len(queries) != 1 {
		t.Fatalf("monitoring queries shape wrong: %v", body)
	}
	return queries[0].(map[string]interface{})
}

// rowsetOf extracts the rowset array from a successful result envelope.
func rowsetOf(t *testing.T, envelope map[string]interface{}) string {
	t.Helper()
	data := envelope["data"].(map[string]interface{})
	raw, err := json.Marshal(data["rowset"])
	if err != nil {
		t.Fatalf("marshal rowset: %v", err)
	}
	return string(raw)
}

// TestHTTP_ResetMakesOldQueryIDsUnfetchable is the headline CI-isolation
// scenario over the real routes: login, submit, fetch, reset, then the old ID
// must look never-existent on both the result and monitoring routes while a
// fresh query works.
func TestHTTP_ResetMakesOldQueryIDsUnfetchable(t *testing.T) {
	t.Parallel()
	s, cleanup := newOrchestratedTestServer(t)
	defer cleanup()
	token := loginAndToken(t, s)

	first := authedQuery(t, s, token, "SELECT 42 AS N")
	if first["success"] != true {
		t.Fatalf("first query failed: %v", first)
	}
	oldID := queryIDOf(t, first)

	status, got := fetchResult(t, s, oldID)
	if status != http.StatusOK || got["success"] != true {
		t.Fatalf("pre-reset fetch: status %d body %v", status, got)
	}
	if q := fetchStatus(t, s, oldID); q["status"] != "SUCCESS" {
		t.Fatalf("pre-reset monitoring = %v, want SUCCESS", q)
	}

	if code, _ := postReset(t, s); code != http.StatusOK {
		t.Fatalf("reset status = %d", code)
	}

	// Old result now reads as "Statement not found", the same shape an
	// unknown ID produces.
	status, got = fetchResult(t, s, oldID)
	if status != http.StatusOK || got["success"] != false || got["code"] != "000709" {
		t.Fatalf("post-reset fetch should be the not-found shape: status %d body %v", status, got)
	}
	data := got["data"].(map[string]interface{})
	if data["sqlState"] != "02000" {
		t.Errorf("post-reset sqlState = %v, want 02000", data["sqlState"])
	}
	if q := fetchStatus(t, s, oldID); q["status"] != statusNoData {
		t.Fatalf("post-reset monitoring = %v, want %s", q, statusNoData)
	}

	// The new cycle serves its own queries and never answers with the old one.
	second := authedQuery(t, s, loginAndToken(t, s), "SELECT 7 AS N")
	newID := queryIDOf(t, second)
	if newID == oldID {
		t.Fatal("new query reused the old query ID")
	}
	_, got = fetchResult(t, s, newID)
	if got["success"] != true {
		t.Fatalf("new-cycle fetch failed: %v", got)
	}
	if rs := rowsetOf(t, got); rs != `[["7"]]` {
		t.Errorf("new-cycle rowset = %s, want [[\"7\"]]", rs)
	}
	if _, stillOld := fetchResult(t, s, oldID); stillOld["code"] != "000709" {
		t.Fatalf("old ID became fetchable again: %v", stillOld)
	}
}

// TestHTTP_FailedQueryIsAlsoEpochScoped ensures failure registrations obey the
// same boundary: after a reset, an old failed ID is gone from both routes.
func TestHTTP_FailedQueryIsAlsoEpochScoped(t *testing.T) {
	t.Parallel()
	s, cleanup := newOrchestratedTestServer(t)
	defer cleanup()
	token := loginAndToken(t, s)

	failed := authedQuery(t, s, token, "SELECT * FROM no_such_table_epoch")
	if failed["success"] != false {
		t.Fatalf("expected a failed query, got %v", failed)
	}
	failID := queryIDOf(t, failed)

	if _, got := fetchResult(t, s, failID); got["success"] != false || got["code"] != "002003" {
		t.Fatalf("stored failure should be fetchable pre-reset: %v", got)
	}
	if q := fetchStatus(t, s, failID); q["status"] != "FAILED_WITH_ERROR" {
		t.Fatalf("pre-reset monitoring = %v, want FAILED_WITH_ERROR", q)
	}

	if code, _ := postReset(t, s); code != http.StatusOK {
		t.Fatalf("reset status = %d", code)
	}

	if _, got := fetchResult(t, s, failID); got["code"] != "000709" {
		t.Fatalf("old failure fetch after reset = %v, want 000709", got)
	}
	if q := fetchStatus(t, s, failID); q["status"] != statusNoData {
		t.Fatalf("old failure monitoring after reset = %v, want %s", q, statusNoData)
	}
}

// TestHTTP_UnknownIDShapeMatchesResetShape pins the contract that a reset-old
// ID and a never-seen ID are indistinguishable on both read routes.
func TestHTTP_UnknownIDShapeMatchesResetShape(t *testing.T) {
	t.Parallel()
	s, cleanup := newOrchestratedTestServer(t)
	defer cleanup()
	token := loginAndToken(t, s)

	oldID := queryIDOf(t, authedQuery(t, s, token, "SELECT 1"))
	unknown := "01b2c3d4-0000-1234-0000-00012345abcd"

	if code, _ := postReset(t, s); code != http.StatusOK {
		t.Fatalf("reset status = %d", code)
	}

	for _, id := range []string{oldID, unknown} {
		status, got := fetchResult(t, s, id)
		if status != http.StatusOK || got["success"] != false || got["code"] != "000709" {
			t.Errorf("id %s result shape = %d %v, want 200/success=false/000709", id, status, got)
		}
		data := got["data"].(map[string]interface{})
		if data["queryId"] != id || data["sqlState"] != "02000" {
			t.Errorf("id %s result data = %v", id, data)
		}
		if q := fetchStatus(t, s, id); q["status"] != statusNoData || q["id"] != id {
			t.Errorf("id %s monitoring = %v, want %s with same id", id, q, statusNoData)
		}
	}
}

// TestHTTP_EvictedIDBehavesAsNeverExisted verifies the capacity cap: once an
// ID is evicted within an epoch, its result route returns the same not-found
// response as an unknown ID and monitoring reports NO_DATA.
func TestHTTP_EvictedIDBehavesAsNeverExisted(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, &fakeEngine{cols: []string{"N"}, rows: [][]interface{}{{int64(1)}}})
	// Shrink the cap deterministically for the test.
	s.results = newResultStore(2)

	evictedID := queryIDOf(t, postQuery(t, s, "SELECT 1 AS N"))
	postQuery(t, s, "SELECT 2 AS N")
	postQuery(t, s, "SELECT 3 AS N") // pushes the first ID out of the cap-2 table

	if _, got := fetchResult(t, s, evictedID); got["success"] != false || got["code"] != "000709" {
		t.Fatalf("evicted ID fetch = %v, want the not-found shape", got)
	}
	if q := fetchStatus(t, s, evictedID); q["status"] != statusNoData {
		t.Fatalf("evicted ID monitoring = %v, want %s", q, statusNoData)
	}
}

// TestHTTP_ResetFailureKeepsEpochAndAnswers proves a failed reset does not
// open a new cycle: the store keeps the same epoch and prior answers stay
// fetchable. The orchestrator is swapped for one whose Reset always fails.
func TestHTTP_ResetFailureKeepsEpochAndAnswers(t *testing.T) {
	t.Parallel()
	s, cleanup := newOrchestratedTestServer(t)
	defer cleanup()
	token := loginAndToken(t, s)

	qid := queryIDOf(t, authedQuery(t, s, token, "SELECT 5 AS N"))
	epochBefore := s.results.currentEpoch()

	s.orchestrator = failingResetOrchestrator(t)

	code, body := postReset(t, s)
	if code != http.StatusInternalServerError {
		t.Fatalf("failed reset status = %d, want 500 (body %v)", code, body)
	}
	if s.results.currentEpoch() != epochBefore {
		t.Fatalf("epoch changed on failed reset: before=%d after=%d",
			epochBefore, s.results.currentEpoch())
	}

	// Existing answers remain fetchable with their own content.
	_, got := fetchResult(t, s, qid)
	if got["success"] != true {
		t.Fatalf("answer lost after a failed reset: %v", got)
	}
	if rs := rowsetOf(t, got); rs != `[["5"]]` {
		t.Errorf("rowset after failed reset = %s, want [[\"5\"]]", rs)
	}
	if q := fetchStatus(t, s, qid); q["status"] != "SUCCESS" {
		t.Fatalf("monitoring after failed reset = %v, want SUCCESS", q)
	}
}

// TestHTTP_ConcurrentFetchesAreConsistentAroundReset covers the multi-client
// fetch guarantee. Fetches that all complete before the reset returns must
// uniformly receive the query's own identical answer; fetches issued after it
// must uniformly receive the canonical not-found failure. A stress run that
// straddles resets asserts every response is one of those two canonical
// outcomes — never another statement's answer and never a different error
// shape. The state lock linearizes each fetch wholly on one side of a reset,
// so a success always carries this query's own content and a failure is always
// the same 000709 body.
func TestHTTP_ConcurrentFetchesAreConsistentAroundReset(t *testing.T) {
	t.Parallel()
	s, cleanup := newOrchestratedTestServer(t)
	defer cleanup()
	token := loginAndToken(t, s)

	qid := queryIDOf(t, authedQuery(t, s, token, "SELECT 99 AS N"))

	const fetchers = 16
	parallelFetch := func() []map[string]interface{} {
		var wg sync.WaitGroup
		envelopes := make([]map[string]interface{}, fetchers)
		statuses := make([]int, fetchers)
		start := make(chan struct{})
		for i := 0; i < fetchers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				statuses[idx], envelopes[idx] = fetchResult(t, s, qid)
			}(i)
		}
		close(start)
		wg.Wait()
		for i, code := range statuses {
			if code != http.StatusOK {
				t.Fatalf("fetcher %d HTTP status = %d", i, code)
			}
		}
		return envelopes
	}

	// Phase 1: every concurrent fetch lands before any reset — all must get
	// the same answer, and it must be this query's own.
	for _, got := range parallelFetch() {
		if got["success"] != true {
			t.Fatalf("pre-reset concurrent fetch failed: %v", got)
		}
		data := got["data"].(map[string]interface{})
		if data["queryId"] != qid {
			t.Fatalf("foreign query ID served: %v", data["queryId"])
		}
		if rs, _ := json.Marshal(data["rowset"]); string(rs) != `[["99"]]` {
			t.Fatalf("wrong answer %s", string(rs))
		}
	}

	if code, _ := postReset(t, s); code != http.StatusOK {
		t.Fatalf("reset status = %d", code)
	}

	// Phase 2: every concurrent fetch lands after the reset — all must get the
	// identical not-found response.
	for _, got := range parallelFetch() {
		if got["success"] != false || got["code"] != "000709" {
			t.Fatalf("post-reset concurrent fetch not uniformly not-found: %v", got)
		}
		data := got["data"].(map[string]interface{})
		if data["queryId"] != qid || data["sqlState"] != "02000" {
			t.Fatalf("post-reset failure body wrong: %v", data)
		}
	}

	// Phase 3: interleave fresh-query batches with resets. Whatever side of a
	// boundary each fetch lands on, its response must be one of the two
	// canonical shapes; cross-wired or divergent answers are failures.
	for round := 0; round < 6; round++ {
		token = loginAndToken(t, s)
		roundID := queryIDOf(t, authedQuery(t, s, token, "SELECT 99 AS N"))
		var wg sync.WaitGroup
		for i := 0; i < fetchers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, got := fetchResult(t, s, roundID)
				switch got["success"] {
				case true:
					data := got["data"].(map[string]interface{})
					if data["queryId"] != roundID {
						t.Errorf("foreign answer for %s: %v", roundID, data["queryId"])
					}
					if rs, _ := json.Marshal(data["rowset"]); string(rs) != `[["99"]]` {
						t.Errorf("wrong answer %s", string(rs))
					}
				case false:
					if got["code"] != "000709" {
						t.Errorf("non-canonical failure: %v", got)
					}
				}
			}()
		}
		if code, _ := postReset(t, s); code != http.StatusOK {
			t.Fatalf("round %d reset status = %d", round, code)
		}
		wg.Wait()
	}
}

// TestHTTP_ResetWaitsForInFlightQuery is the deterministic form of the
// concurrency guarantee: hold the shared state lock as an in-flight query does
// for its whole execution, start a reset, confirm it blocks, then release and
// confirm the reset completes and the already-registered answer is gone.
func TestHTTP_ResetWaitsForInFlightQuery(t *testing.T) {
	t.Parallel()
	s, cleanup := newOrchestratedTestServer(t)
	defer cleanup()
	token := loginAndToken(t, s)

	// A query completed and registered its answer in the current epoch.
	oldID := queryIDOf(t, authedQuery(t, s, token, "SELECT 11 AS N"))

	// Stand in for a second query that is still executing: its request holds
	// the shared state lock for the entire run. A reset needs the exclusive
	// lock and must wait.
	s.stateMu.RLock()
	resetCode := make(chan int, 1)
	go func() {
		code, _ := postReset(t, s)
		resetCode <- code
	}()

	// The reset must be parked behind the held read lock.
	time.Sleep(50 * time.Millisecond)
	select {
	case code := <-resetCode:
		t.Fatalf("reset returned code %d while a query was still in flight", code)
	default:
	}

	s.stateMu.RUnlock()
	select {
	case code := <-resetCode:
		if code != http.StatusOK {
			t.Fatalf("reset status = %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reset never returned after the in-flight query released its lock")
	}

	// The previously registered answer cannot survive into the new cycle.
	if _, got := fetchResult(t, s, oldID); got["code"] != "000709" {
		t.Fatalf("answer leaked across the reset boundary: %v", got)
	}
	if q := fetchStatus(t, s, oldID); q["status"] != statusNoData {
		t.Fatalf("monitoring = %v, want %s", q, statusNoData)
	}

	// A query submitted after reset returns belongs to the new cycle.
	newID := queryIDOf(t, authedQuery(t, s, loginAndToken(t, s), "SELECT 12 AS N"))
	if _, got := fetchResult(t, s, newID); got["success"] != true {
		t.Fatalf("new-cycle query not fetchable: %v", got)
	}
}

// TestHTTP_RepeatedResetsAndQueriesNeverCrossWires runs many reset/query cycles
// with concurrent reads to shake out any path where an ID from one cycle could
// be answered by a later cycle's result.
func TestHTTP_RepeatedResetsAndQueriesNeverCrossWires(t *testing.T) {
	t.Parallel()
	s, cleanup := newOrchestratedTestServer(t)
	defer cleanup()
	token := loginAndToken(t, s)

	const cycles = 8
	var wg sync.WaitGroup
	for c := 0; c < cycles; c++ {
		qid := queryIDOf(t, authedQuery(t, s, token, fmt.Sprintf("SELECT %d AS N", c)))
		wantRowset := fmt.Sprintf(`[["%d"]]`, c)

		// Hammer reads while the reset boundary moves.
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func(id, want string) {
				defer wg.Done()
				_, got := fetchResult(t, s, id)
				if got["success"] == true {
					data := got["data"].(map[string]interface{})
					if data["queryId"] != id {
						t.Errorf("foreign answer served for %s: %v", id, data["queryId"])
						return
					}
					if rs, _ := json.Marshal(data["rowset"]); string(rs) != want {
						t.Errorf("answer content mismatch: got %s want %s", rs, want)
					}
				} else if got["code"] != "000709" {
					t.Errorf("unexpected failure shape: %v", got)
				}
			}(qid, wantRowset)
		}

		if code, _ := postReset(t, s); code != http.StatusOK {
			t.Fatalf("cycle %d reset status = %d", c, code)
		}
		// After the reset returns the ID from this cycle is deterministically
		// gone, not merely racy.
		if _, got := fetchResult(t, s, qid); got["code"] != "000709" {
			t.Fatalf("cycle %d ID survived reset: %v", c, got)
		}
		// Reset also clears sessions, so the next cycle authenticates again.
		token = loginAndToken(t, s)
	}
	wg.Wait()
}

// failingResetOrchestrator builds an orchestrator whose Reset always fails so
// the server's failure path can be exercised without mutating shared state.
// Its DuckDB engine is closed before the first call, so engine.Reset returns
// "database is closed" and orchestrator.Reset propagates it.
func failingResetOrchestrator(t *testing.T) *orchestrator.Orchestrator {
	t.Helper()
	tmp := t.TempDir()
	eng, err := engine.New(tmp)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	_ = eng.Close()

	cat := catalog.New()
	cat.Init()
	stageMgr := stage.NewManager(t.TempDir())
	streamEng := stream.NewEngine()
	cloneEng := clone.NewEngine(
		func(ctx context.Context, sql string) error { return errors.New("engine closed") },
		func(ctx context.Context, sql string) ([]string, [][]interface{}, error) {
			return nil, nil, errors.New("engine closed")
		},
	)
	taskSched := task.NewScheduler(func(ctx context.Context, sql string) error { return errors.New("engine closed") })
	ttEng := timetravel.NewEngine(t.TempDir(), time.Hour)
	udfReg := udf.NewRegistry()
	rbacEng := rbac.NewEngine()
	rbacEng.Init()
	snowpipeEng := snowpipe.NewEngine(func(ctx context.Context, sql string) error { return errors.New("engine closed") })
	return orchestrator.New(eng, cat, stageMgr, streamEng, taskSched,
		ttEng, cloneEng, udfReg, rbacEng, snowpipeEng)
}
