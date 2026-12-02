package gateway

// Regression tests for the Emby source-station probe hardening:
//   - results are attributed to the node configuration generation at start;
//   - concurrent manual/scheduled checks for one node share a single probe;
//   - caller cancellation / monitor shutdown never writes a fake offline row
//     and never leaves a flight stuck;
//   - disabled/deleted nodes reject in-flight writes;
//   - full checks finish every node and return the full list;
//   - probe settings captured at initiation bound the in-flight generation.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type embyHardeningGate struct {
	server  *httptest.Server
	hits    atomic.Int64
	started chan struct{}
	release chan struct{}
	relOnce sync.Once
	status  int
	body    string
}

func newEmbyHardeningGate(status int, body string) *embyHardeningGate {
	g := &embyHardeningGate{
		started: make(chan struct{}, 128),
		release: make(chan struct{}),
		status:  status,
		body:    body,
	}
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		g.hits.Add(1)
		select {
		case g.started <- struct{}{}:
		default:
		}
		<-g.release
		if g.status != 0 {
			w.WriteHeader(g.status)
		}
		if g.body != "" {
			_, _ = w.Write([]byte(g.body))
		}
	}))
	return g
}

func (g *embyHardeningGate) url() string { return g.server.URL }

func (g *embyHardeningGate) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for probe to reach %s", g.server.URL)
	}
}

func (g *embyHardeningGate) releaseGate() {
	g.relOnce.Do(func() { close(g.release) })
}

func (g *embyHardeningGate) close() {
	g.releaseGate()
	g.server.Close()
}

func embyHardeningSaveNode(t *testing.T, gw *Gateway, group, name, rawURL string, enabled bool, retries int) int64 {
	t.Helper()
	srv, err := normalizeEmbyHealthServerFull(group, name, "", "", rawURL, "", enabled)
	if err != nil {
		t.Fatal(err)
	}
	srv.RetryCount = retries
	srv.RetryDelaySec = 1
	id, err := gw.telemetry.SaveEmbyHealthServer(context.Background(), srv)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func embyHardeningCountChecks(t *testing.T, gw *Gateway, id int64) int {
	t.Helper()
	var n int
	if err := gw.telemetry.db.QueryRow(`SELECT COUNT(*) FROM emby_health_checks WHERE server_id=?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func embyHardeningFindServer(t *testing.T, gw *Gateway, id int64) embyHealthServer {
	t.Helper()
	servers, err := gw.telemetry.EmbyHealthServers(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range servers {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("monitored server %d not found in list", id)
	return embyHealthServer{}
}

// waitForEmbyFlightJoin gives concurrently launched callers a bounded moment to
// register on the shared flight. The gated upstream keeps the flight alive
// until releaseGate, so the barrier is only about goroutine scheduling.
func waitForEmbyFlightJoin() { time.Sleep(300 * time.Millisecond) }

func TestEmbyHardeningConcurrentCallsShareSingleProbe(t *testing.T) {
	gw := newAdminTestGateway(t)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)
	up := newEmbyHardeningGate(http.StatusOK, `{"ServerName":"共享节点","Version":"1.2.3"}`)
	defer up.close()
	id := embyHardeningSaveNode(t, gw, "测试组", "共享节点", up.url(), true, 0)

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = gw.embyHealth.CheckNow(context.Background(), id)
		}(i)
	}
	close(start)
	up.waitStarted(t)
	waitForEmbyFlightJoin()
	up.releaseGate()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent caller %d returned error: %v", i, err)
		}
	}
	if hits := up.hits.Load(); hits != 1 {
		t.Fatalf("upstream requests=%d, want exactly 1 shared probe", hits)
	}
	if rows := embyHardeningCountChecks(t, gw, id); rows != 1 {
		t.Fatalf("check rows=%d, want exactly 1 shared record", rows)
	}
	srv := embyHardeningFindServer(t, gw, id)
	if srv.Status != "online" || srv.DetectedName != "共享节点" || srv.ServerVersion != "1.2.3" {
		t.Fatalf("shared probe result not reflected in panel state: %#v", srv)
	}
}

func TestEmbyHardeningScheduledSweepAndManualCheckShareProbe(t *testing.T) {
	gw := newAdminTestGateway(t)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)
	up := newEmbyHardeningGate(http.StatusOK, `{"ServerName":"定时手动共享","Version":"2.0"}`)
	defer up.close()
	id := embyHardeningSaveNode(t, gw, "测试组", "混合节点", up.url(), true, 0)

	sweepDone := make(chan struct{})
	go func() {
		gw.embyHealth.checkEnabledServers()
		close(sweepDone)
	}()
	up.waitStarted(t)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = gw.embyHealth.CheckNow(context.Background(), id)
		}(i)
	}
	waitForEmbyFlightJoin()
	up.releaseGate()
	wg.Wait()
	select {
	case <-sweepDone:
	case <-time.After(20 * time.Second):
		t.Fatal("scheduled sweep did not finish")
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("manual caller %d error: %v", i, err)
		}
	}
	if hits := up.hits.Load(); hits != 1 {
		t.Fatalf("scheduled+manual upstream requests=%d, want 1", hits)
	}
	if rows := embyHardeningCountChecks(t, gw, id); rows != 1 {
		t.Fatalf("check rows=%d, want 1", rows)
	}
}

func TestEmbyHardeningCanceledCallerDoesNotPoisonSharedFlight(t *testing.T) {
	gw := newAdminTestGateway(t)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)
	up := newEmbyHardeningGate(http.StatusOK, `{"ServerName":"存活节点","Version":"9.9.9"}`)
	defer up.close()
	id := embyHardeningSaveNode(t, gw, "测试组", "取消共享", up.url(), true, 0)

	canceledCtx, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() { firstErr <- gw.embyHealth.CheckNow(canceledCtx, id) }()
	up.waitStarted(t)

	// A second, long-lived caller (standing in for the periodic sweep) joins
	// the same flight before the manual caller is canceled.
	secondErr := make(chan error, 1)
	go func() { secondErr <- gw.embyHealth.CheckNow(context.Background(), id) }()
	waitForEmbyFlightJoin()

	cancel()
	select {
	case err := <-firstErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller error=%v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled caller did not return")
	}

	up.releaseGate()
	select {
	case err := <-secondErr:
		if err != nil {
			t.Fatalf("surviving shared caller received inconsistent error: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shared flight stuck after one caller was canceled")
	}
	if hits := up.hits.Load(); hits != 1 {
		t.Fatalf("upstream requests=%d, want 1 shared probe", hits)
	}
	if rows := embyHardeningCountChecks(t, gw, id); rows != 1 {
		t.Fatalf("shared flight should persist one real result, rows=%d", rows)
	}
}

func TestEmbyHardeningCancelSoleCallerWritesNoFakeOfflineAndRecovers(t *testing.T) {
	gw := newAdminTestGateway(t)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)
	up := newEmbyHardeningGate(http.StatusBadGateway, "")
	defer up.close()
	id := embyHardeningSaveNode(t, gw, "测试组", "取消单查", up.url(), true, 0)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- gw.embyHealth.CheckNow(ctx, id) }()
	up.waitStarted(t)
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled CheckNow error=%v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled CheckNow hung")
	}
	// The gated probe is still blocked; no result may have been persisted from
	// the canceled attempt.
	time.Sleep(500 * time.Millisecond)
	if rows := embyHardeningCountChecks(t, gw, id); rows != 0 {
		t.Fatalf("canceled probe persisted %d rows, want 0", rows)
	}
	up.releaseGate()

	// A subsequent check against a healthy replacement node must run and record
	// promptly, proving no flight/map/slot was left stuck.
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ServerName":"恢复节点","Version":"2.0"}`))
	}))
	defer healthy.Close()
	replacement, err := normalizeEmbyHealthServerFull("测试组", "取消单查", "", "", healthy.URL, "", true)
	if err != nil {
		t.Fatal(err)
	}
	replacement.ID = id
	replacement.RetryCount = 0
	if _, err := gw.telemetry.SaveEmbyHealthServer(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	if err := gw.embyHealth.CheckNow(context.Background(), id); err != nil {
		t.Fatalf("check after cancellation failed: %v", err)
	}
	if rows := embyHardeningCountChecks(t, gw, id); rows != 1 {
		t.Fatalf("post-recovery rows=%d, want 1", rows)
	}
	srv := embyHardeningFindServer(t, gw, id)
	if srv.Status != "online" || srv.DetectedName != "恢复节点" || srv.ServerVersion != "2.0" {
		t.Fatalf("panel state after recovery wrong: %#v", srv)
	}
}

func TestEmbyHardeningConfigChangeMidFlightDiscardsStaleGeneration(t *testing.T) {
	gw := newAdminTestGateway(t)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)
	oldUp := newEmbyHardeningGate(http.StatusBadGateway, "")
	defer oldUp.close()
	newUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ServerName":"新配置节点","Version":"3.0"}`))
	}))
	defer newUp.Close()
	id := embyHardeningSaveNode(t, gw, "测试组", "改址节点", oldUp.url(), true, 0)

	errCh := make(chan error, 1)
	go func() { errCh <- gw.embyHealth.CheckNow(context.Background(), id) }()
	oldUp.waitStarted(t)

	// Admin changes the address while the old-generation probe is in flight.
	updated, err := normalizeEmbyHealthServerFull("测试组", "改址节点", "", "", newUp.URL, "", true)
	if err != nil {
		t.Fatal(err)
	}
	updated.ID = id
	updated.RetryCount = 0
	if _, err := gw.telemetry.SaveEmbyHealthServer(context.Background(), updated); err != nil {
		t.Fatal(err)
	}
	oldUp.releaseGate()
	select {
	case err := <-errCh:
		// The stale outcome keeps the historical sql.ErrNoRows identity (the
		// admin handler maps it to 404) and additionally carries the explicit
		// stale-generation sentinel.
		if !errors.Is(err, errEmbyHealthStaleGeneration) || !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("old-generation CheckNow error=%v, want stale sentinel joined with sql.ErrNoRows", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("old-generation flight never completed")
	}

	if rows := embyHardeningCountChecks(t, gw, id); rows != 0 {
		t.Fatalf("stale generation wrote %d check rows, want 0", rows)
	}
	srv := embyHardeningFindServer(t, gw, id)
	if srv.BaseURL != newUp.URL || srv.ServerVersion != "" || srv.DetectedName != "" {
		t.Fatalf("old result polluted current node history/version: %#v", srv)
	}

	// A check initiated after the change is attributed to the new generation and
	// probes the new address.
	if err := gw.embyHealth.CheckNow(context.Background(), id); err != nil {
		t.Fatalf("new-generation check failed: %v", err)
	}
	if rows := embyHardeningCountChecks(t, gw, id); rows != 1 {
		t.Fatalf("new-generation rows=%d, want 1", rows)
	}
	srv = embyHardeningFindServer(t, gw, id)
	if srv.Status != "online" || srv.DetectedName != "新配置节点" || srv.ServerVersion != "3.0" {
		t.Fatalf("new-generation result wrong: %#v", srv)
	}
}

func TestEmbyHardeningDisableAndDeleteMidFlightWriteNothing(t *testing.T) {
	for _, mode := range []string{"disable", "delete"} {
		t.Run(mode, func(t *testing.T) {
			gw := newAdminTestGateway(t)
			gw.embyHealth.resolver = newSafeResolver(time.Minute, true)
			up := newEmbyHardeningGate(http.StatusOK, `{"ServerName":"x","Version":"1"}`)
			defer up.close()
			id := embyHardeningSaveNode(t, gw, "测试组", "停用删除", up.url(), true, 0)

			errCh := make(chan error, 1)
			go func() { errCh <- gw.embyHealth.CheckNow(context.Background(), id) }()
			up.waitStarted(t)

			if mode == "disable" {
				updated, err := normalizeEmbyHealthServerFull("测试组", "停用删除", "", "", up.url(), "", false)
				if err != nil {
					t.Fatal(err)
				}
				updated.ID = id
				updated.RetryCount = 0
				if _, err := gw.telemetry.SaveEmbyHealthServer(context.Background(), updated); err != nil {
					t.Fatal(err)
				}
			} else if err := gw.telemetry.DeleteEmbyHealthServer(context.Background(), id); err != nil {
				t.Fatal(err)
			}

			up.releaseGate()
			select {
			case err := <-errCh:
				if mode == "delete" && !errors.Is(err, errEmbyHealthStaleGeneration) && !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("delete flight error=%v", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("flight stuck after " + mode)
			}
			// Allow the flight's persistence step (and cascade cleanup) to settle.
			time.Sleep(200 * time.Millisecond)
			if mode == "disable" {
				if rows := embyHardeningCountChecks(t, gw, id); rows != 0 {
					t.Fatalf("disabled in-flight probe wrote %d rows, want 0", rows)
				}
			}
		})
	}
}

func TestEmbyHardeningShutdownCancelsInFlightWithoutRecord(t *testing.T) {
	gw := newAdminTestGateway(t)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)
	up := newEmbyHardeningGate(http.StatusOK, `{"ServerName":"关闭中","Version":"1"}`)
	defer up.close()
	id := embyHardeningSaveNode(t, gw, "测试组", "关闭节点", up.url(), true, 0)

	errCh := make(chan error, 1)
	go func() { errCh <- gw.embyHealth.CheckNow(context.Background(), id) }()
	up.waitStarted(t)

	// Simulate service shutdown: the monitor root context is canceled and Close
	// waits for shared flights to unwind.
	gw.embyHealth.Close()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight CheckNow during close error=%v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CheckNow did not return after monitor Close")
	}
	if rows := embyHardeningCountChecks(t, gw, id); rows != 0 {
		t.Fatalf("shutdown wrote %d check rows, want 0", rows)
	}
	// Closing again must be safe (the gateway cleanup closes the monitor too).
	gw.embyHealth.Close()
}

func TestEmbyHardeningCheckAllCompletesDespiteNodeFailures(t *testing.T) {
	gw := newAdminTestGateway(t)
	cookie := loginAdmin(t, gw)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)

	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ServerName":"好节点","Version":"1"}`))
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	deadURL := dead.URL
	dead.Close() // listener gone -> connection refused

	for _, u := range []string{good.URL, bad.URL, deadURL} {
		embyHardeningSaveNode(t, gw, "测试组", "节点-"+u, u, true, 0)
	}

	rec := adminRequest(t, gw, http.MethodPost, "/_admin/api/emby-health/check-all", map[string]any{}, cookie, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("check-all status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list []embyHealthServer
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("check-all returned %d servers, want 3: %s", len(list), rec.Body.String())
	}
	byURL := make(map[string]embyHealthServer, len(list))
	for _, s := range list {
		byURL[s.BaseURL] = s
	}
	if byURL[good.URL].Status != "online" {
		t.Fatalf("healthy node status=%q, want online: %#v", byURL[good.URL].Status, byURL[good.URL])
	}
	if byURL[bad.URL].Status != "offline" || byURL[bad.URL].LastStatusCode != http.StatusInternalServerError {
		t.Fatalf("500 node wrong: %#v", byURL[bad.URL])
	}
	if byURL[deadURL].Status != "offline" {
		t.Fatalf("dead node status=%q, want offline: %#v", byURL[deadURL].Status, byURL[deadURL])
	}
}

func TestEmbyHardeningTimingCapturesGenerationSettings(t *testing.T) {
	target := embyHealthProbeTarget{ID: 1, RetryCount: 2, RetryDelaySec: 2}
	rc, perAttempt, delay, budget := embyProbeTiming(target, embyProbeSettings{ProbeTimeoutSec: 8})
	if rc != 2 || perAttempt != 8*time.Second || delay != 2*time.Second || budget != 34*time.Second {
		t.Fatalf("default captured timing wrong: rc=%d perAttempt=%s delay=%s budget=%s", rc, perAttempt, delay, budget)
	}

	// A settings edit produces different values for a new generation but the
	// captured tuple above is untouched.
	_, perAttemptNew, _, budgetNew := embyProbeTiming(target, embyProbeSettings{ProbeTimeoutSec: 15})
	if perAttemptNew != 15*time.Second || budgetNew != 55*time.Second {
		t.Fatalf("new settings timing wrong: perAttempt=%s budget=%s", perAttemptNew, budgetNew)
	}

	// Retry/delay inputs are clamped and the total budget is capped.
	rc3, _, delay3, budget3 := embyProbeTiming(
		embyHealthProbeTarget{RetryCount: 99, RetryDelaySec: 99},
		embyProbeSettings{ProbeTimeoutSec: 100},
	)
	if rc3 != embyHealthMaxRetry || delay3 != time.Duration(embyHealthMaxDelaySec)*time.Second || budget3 != embyHealthMaxBudget {
		t.Fatalf("clamp/cap wrong: rc=%d delay=%s budget=%s", rc3, delay3, budget3)
	}
}

func TestEmbyHardeningInFlightKeepsCapturedRetryPlan(t *testing.T) {
	gw := newAdminTestGateway(t)
	gw.embyHealth.resolver = newSafeResolver(time.Minute, true)

	var attempts atomic.Int64
	firstAttempt := make(chan struct{}, 1)
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			select {
			case firstAttempt <- struct{}{}:
			default:
			}
		}
		if n <= 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ServerName":"重试恢复","Version":"4.1.0"}`))
	}))
	defer flaky.Close()

	node, err := normalizeEmbyHealthServerFull("测试组", "重试计划", "", "", flaky.URL, "", true)
	if err != nil {
		t.Fatal(err)
	}
	node.RetryCount = 2
	node.RetryDelaySec = 1
	id, err := gw.telemetry.SaveEmbyHealthServer(context.Background(), node)
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- gw.embyHealth.CheckNow(context.Background(), id) }()
	select {
	case <-firstAttempt:
	case <-time.After(20 * time.Second):
		t.Fatal("first retry-plan attempt never reached upstream")
	}

	// Change the per-node retry plan while the captured flight is waiting out
	// its first retry delay. Retry fields are not identity fields, so the
	// config version does not move and the in-flight flight finishes with the
	// plan it started with.
	changed := node
	changed.ID = id
	changed.RetryCount = 0
	changed.RetryDelaySec = 1
	if _, err := gw.telemetry.SaveEmbyHealthServer(context.Background(), changed); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("in-flight retry check failed: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("in-flight retry check hung")
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("in-flight probe issued %d attempts, want 3 (captured retry_count=2)", got)
	}
	srv := embyHardeningFindServer(t, gw, id)
	if srv.Status != "online" || srv.DetectedName != "重试恢复" || srv.ServerVersion != "4.1.0" {
		t.Fatalf("in-flight retry result wrong: %#v", srv)
	}

	// A newly started generation uses the updated retry_count=0 against an
	// always-failing endpoint: exactly one request, recorded offline.
	var badHits atomic.Int64
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer bad.Close()

	newGeneration := changed
	newGeneration.BaseURL = bad.URL
	newGeneration.RetryCount = 0
	if _, err := gw.telemetry.SaveEmbyHealthServer(context.Background(), newGeneration); err != nil {
		t.Fatal(err)
	}
	if err := gw.embyHealth.CheckNow(context.Background(), id); err != nil {
		t.Fatalf("new-generation check returned error: %v", err)
	}
	if got := badHits.Load(); got != 1 {
		t.Fatalf("new-generation requests=%d, want 1 (retry_count=0)", got)
	}
	srv = embyHardeningFindServer(t, gw, id)
	if srv.Status != "offline" || srv.LastStatusCode != http.StatusBadGateway {
		t.Fatalf("new-generation offline state wrong: %#v", srv)
	}
}
