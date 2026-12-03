package scheduler

/**
 * scheduler_lifecycle_test.go - exact-once accounting, removal alignment
 * and stop semantics for the scheduler actor.
 */

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/yyyar/gobetween/balance"
	"github.com/yyyar/gobetween/config"
	"github.com/yyyar/gobetween/core"
	"github.com/yyyar/gobetween/discovery"
	"github.com/yyyar/gobetween/healthcheck"
	"github.com/yyyar/gobetween/metrics"
	"github.com/yyyar/gobetween/stats"
)

/* ---- tiny core.Context for scheduler tests ---- */

type lcContext struct{}

func (lcContext) String() string  { return "lc-test-client" }
func (lcContext) Ip() net.IP     { return net.IPv4(127, 0, 0, 1) }
func (lcContext) Port() int      { return 12345 }
func (lcContext) Sni() string    { return "" }

/* ---- helpers ---- */

func lcDisableMetrics() {
	metrics.Start(config.MetricsConfig{Enabled: false})
}

func lcNewHandler(t *testing.T, name string, start bool) *stats.Handler {
	t.Helper()
	sh := stats.NewHandler(name)
	if start {
		sh.Start()
	}
	t.Cleanup(func() { sh.Stop() })
	return sh
}

func lcTestScheduler(t *testing.T, name string, balancer core.Balancer) *Scheduler {
	t.Helper()
	lcDisableMetrics()
	sh := lcNewHandler(t, name, false)

	s := &Scheduler{
		Balancer:    balancer,
		Discovery:   discovery.New("static", config.DiscoveryConfig{Kind: "static", Interval: "0", StaticDiscoveryConfig: &config.StaticDiscoveryConfig{StaticList: []string{"127.0.0.1:19999"}}}),
		Healthcheck: healthcheck.New("none", config.HealthcheckConfig{Kind: "none", Interval: "0", Timeout: "0"}),
		StatsHandler: sh,
		backends:    make(map[core.Target]*core.Backend),
	}
	return s
}

func lcBackend(host, port string, maxConn int, live, discovered bool, active uint) *core.Backend {
	return &core.Backend{
		Target:         core.Target{Host: host, Port: port},
		MaxConnections: maxConn,
		Stats: core.BackendStats{
			Live:              live,
			Discovered:        discovered,
			ActiveConnections: active,
		},
	}
}

// lcElectDirect runs HandleBackendElect synchronously (the test owns the
// actor goroutine in these white-box cases) and returns the result.
func lcElectDirect(s *Scheduler, ctx core.Context, reserve bool) (*core.Backend, error) {
	r := ElectRequest{
		Context:  ctx,
		Response: make(chan core.Backend, 1),
		Err:      make(chan error, 1),
		reserve:  reserve,
	}
	s.HandleBackendElect(r)
	select {
	case b := <-r.Response:
		return &b, nil
	case err := <-r.Err:
		return nil, err
	}
}

// waitForSnapshot polls the stats handler snapshot until cond holds or
// the deadline expires. The snapshot is published by the scheduler actor
// via the locked stats handler, so this is race-free.
func lcWaitSnapshot(t *testing.T, sh *stats.Handler, timeout time.Duration, cond func([]core.Backend) bool) []core.Backend {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b := sh.Snapshot().Backends
		if cond(b) {
			return b
		}
		time.Sleep(20 * time.Millisecond)
	}
	return sh.Snapshot().Backends
}

/* ---- tests (actor not running: direct handler calls) ---- */

// Reservation at election increments exactly once; release decrements
// exactly once; extra decrements never underflow the unsigned counter.
func TestLeaseReservationExactCount(t *testing.T) {
	s := lcTestScheduler(t, "lc-exact", balance.New(nil, "leastconn"))

	b1 := lcBackend("10.0.0.1", "80", 0, true, true, 0)
	b2 := lcBackend("10.0.0.2", "80", 1, true, true, 0)
	s.backends[b1.Target] = b1
	s.backends[b2.Target] = b2

	got, err := lcElectDirect(s, lcContext{}, true)
	if err != nil {
		t.Fatalf("elect failed: %v", err)
	}
	elected := s.backends[got.Target]
	if elected.Stats.ActiveConnections != 1 {
		t.Fatalf("expected exactly one reserved active connection, got %d", elected.Stats.ActiveConnections)
	}

	// One matching release.
	s.HandleOp(Op{target: got.Target, op: DecrementConnection})
	if elected.Stats.ActiveConnections != 0 {
		t.Fatalf("expected count back to 0 after release, got %d", elected.Stats.ActiveConnections)
	}

	// A spurious/duplicate decrement must be clamped, never go negative.
	s.HandleOp(Op{target: got.Target, op: DecrementConnection})
	if elected.Stats.ActiveConnections != 0 {
		t.Fatalf("extra decrement must not underflow, got %d", elected.Stats.ActiveConnections)
	}
}

// max_connections is enforced against the reserved counters.
func TestMaxConnectionsUsesReservedCount(t *testing.T) {
	s := lcTestScheduler(t, "lc-maxconn", balance.New(nil, "roundrobin"))

	full := lcBackend("10.0.0.1", "80", 1, true, true, 0)
	open := lcBackend("10.0.0.2", "80", 10, true, true, 0)
	s.backends[full.Target] = full
	s.backends[open.Target] = open

	first, err := lcElectDirect(s, lcContext{}, true)
	if err != nil {
		t.Fatal(err)
	}
	// Round-robin sorts by address and starts at index 0 -> full first.
	if first.Target != full.Target {
		t.Fatalf("expected first election %s, got %s", full.Target, first.Target)
	}
	if full.Stats.ActiveConnections != 1 {
		t.Fatalf("full backend should hold one reservation, got %d", full.Stats.ActiveConnections)
	}

	// full is now at its limit; every subsequent reservation election
	// must land on the open backend. Each loop iteration releases its
	// reservation immediately, modelling short-lived leases.
	for i := 0; i < 20; i++ {
		b, err := lcElectDirect(s, lcContext{}, true)
		if err != nil {
			t.Fatalf("election %d failed: %v", i, err)
		}
		if b.Target == full.Target {
			t.Fatalf("limited backend %s elected at count %d", full.Target, full.Stats.ActiveConnections)
		}
		if b.Target != open.Target {
			t.Fatalf("expected open backend %s, got %s", open.Target, b.Target)
		}
		s.HandleOp(Op{target: b.Target, op: DecrementConnection})
	}

	// Release the initial reservation on full and drain any remainder.
	s.HandleOp(Op{target: first.Target, op: DecrementConnection})
	for _, b := range s.backends {
		for b.Stats.ActiveConnections > 0 {
			s.HandleOp(Op{target: b.Target, op: DecrementConnection})
		}
	}
	for _, b := range s.backends {
		if b.Stats.ActiveConnections != 0 {
			t.Fatalf("backend %s left at %d", b.Target, b.Stats.ActiveConnections)
		}
	}
}

// Removal alignment: a backend dropped from discovery with active leases
// stays tracked but is immediately ineligible; after the last release it
// is reaped; a stale snapshot can never bring it back into election.
func TestRemovalLifecycleAlignment(t *testing.T) {
	s := lcTestScheduler(t, "lc-removal", balance.New(nil, "leastconn"))

	b := lcBackend("10.0.0.9", "80", 0, true, true, 1) // one active lease
	s.backends[b.Target] = b

	// Discovery now reports an empty list (backend摘除).
	s.HandleBackendsUpdate(nil)

	if b.Stats.Discovered {
		t.Fatal("backend should be marked undiscovered after update")
	}
	if _, stillTracked := s.backends[b.Target]; !stillTracked {
		t.Fatal("backend with active connections must not be removed from map")
	}

	// Election must not return it even if a caller still holds the
	// previous (stale) backend snapshot slice.
	if _, err := lcElectDirect(s, lcContext{}, true); err == nil {
		t.Fatal("undiscovered backend must not be elected")
	}

	// Last lease released -> eager reap.
	s.HandleOp(Op{target: b.Target, op: DecrementConnection})
	if b.Stats.ActiveConnections != 0 {
		t.Fatalf("count should be zero, got %d", b.Stats.ActiveConnections)
	}
	if _, stillTracked := s.backends[b.Target]; stillTracked {
		t.Fatal("backend with zero connections should be reaped after release")
	}

	// Further elections still fail (no stale resurrection).
	if _, err := lcElectDirect(s, lcContext{}, false); err == nil {
		t.Fatal("reaped backend must not be elected")
	}
}

// A backend removed with zero connections is deleted immediately.
func TestRemovalDeletesIdleBackend(t *testing.T) {
	s := lcTestScheduler(t, "lc-removal-idle", balance.New(nil, "leastconn"))

	b := lcBackend("10.0.0.9", "80", 0, true, true, 0)
	s.backends[b.Target] = b

	s.HandleBackendsUpdate(nil)
	if _, ok := s.backends[b.Target]; ok {
		t.Fatal("idle removed backend should be deleted from map")
	}
}

/* ---- tests with the real actor running ---- */

// After Stop, TakeBackend/Acquire return ErrSchedulerStopped promptly,
// Stop is idempotent and accounting submissions do not block.
func TestSchedulerStopRejectsRequests(t *testing.T) {
	lcDisableMetrics()
	sh := lcNewHandler(t, "lc-stop", true)

	s := &Scheduler{
		Balancer:    balance.New(nil, "leastconn"),
		Discovery:   discovery.New("static", config.DiscoveryConfig{Kind: "static", Interval: "0", StaticDiscoveryConfig: &config.StaticDiscoveryConfig{StaticList: []string{"127.0.0.1:19998"}}}),
		Healthcheck: healthcheck.New("none", config.HealthcheckConfig{Kind: "none", Interval: "0", Timeout: "0"}),
		StatsHandler: sh,
	}
	s.Start()

	// Before stopping, an Acquire must eventually succeed once the static
	// discovery update has been processed (retry instead of touching the
	// actor-owned map from the test goroutine).
	var lease *Lease
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		l, err := s.Acquire(lcContext{})
		if err == nil {
			lease = l
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lease == nil {
		t.Fatal("expected a successful Acquire before stop")
	}
	lease.Release()

	s.Stop()
	s.Stop() // idempotent

	done := make(chan error, 2)
	go func() {
		_, err := s.TakeBackend(lcContext{})
		done <- err
	}()
	go func() {
		_, err := s.Acquire(lcContext{})
		done <- err
	}()

	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if !errors.Is(err, ErrSchedulerStopped) {
				t.Fatalf("expected ErrSchedulerStopped, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("election request hung after scheduler stop")
		}
	}

	// Accounting calls after stop must return promptly.
	finished := make(chan struct{})
	go func() {
		target := core.Backend{Target: core.Target{Host: "127.0.0.1", Port: "19998"}}
		s.IncrementConnection(target)
		s.DecrementConnection(target)
		s.IncrementRx(target, 1)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("accounting operation blocked after scheduler stop")
	}
}

// Concurrent Acquire/Release through the actor must never panic/block and
// the REST-visible counts must converge back to zero.
func TestConcurrentLeasesConvergeToZero(t *testing.T) {
	lcDisableMetrics()
	sh := lcNewHandler(t, "lc-concurrent", true)

	s := &Scheduler{
		Balancer:    balance.New(nil, "leastconn"),
		Discovery:   discovery.New("static", config.DiscoveryConfig{Kind: "static", Interval: "0", StaticDiscoveryConfig: &config.StaticDiscoveryConfig{StaticList: []string{"127.0.0.1:20001", "127.0.0.1:20002"}}}),
		Healthcheck: healthcheck.New("none", config.HealthcheckConfig{Kind: "none", Interval: "0", Timeout: "0"}),
		StatsHandler: sh,
	}
	s.Start()
	defer s.Stop()

	// Wait until the scheduler has published the discovered backends
	// through the stats snapshot (the periodic push runs every 2s).
	published := lcWaitSnapshot(t, sh, 5*time.Second, func(bs []core.Backend) bool {
		return len(bs) >= 2
	})
	if len(published) < 2 {
		t.Fatalf("backends not published: %+v", sh.Snapshot().Backends)
	}

	const goroutines = 64
	const iterations = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				lease, err := s.Acquire(lcContext{})
				if err != nil {
					t.Errorf("acquire: %v", err)
					return
				}
				time.Sleep(time.Microsecond)
				lease.Release()
			}
		}()
	}
	wg.Wait()

	// The next periodic stats push must report every counter at zero.
	final := lcWaitSnapshot(t, sh, 5*time.Second, func(bs []core.Backend) bool {
		if len(bs) < 2 {
			return false
		}
		for _, b := range bs {
			if b.Stats.ActiveConnections != 0 {
				return false
			}
		}
		return true
	})
	for _, b := range final {
		if b.Stats.ActiveConnections != 0 {
			t.Fatalf("backend %s active=%d, expected 0", b.Target, b.Stats.ActiveConnections)
		}
	}
}
