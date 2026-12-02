package servicediscovery

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Trendyol/go-dcp/config"
	"github.com/Trendyol/go-dcp/helpers"
	"github.com/Trendyol/go-dcp/membership"
	"github.com/Trendyol/go-dcp/models"
	"github.com/asaskevich/EventBus"
)

const (
	testWaitTimeout  = 2 * time.Second
	testTickInterval = 5 * time.Millisecond
)

func waitFor(t *testing.T, timeout time.Duration, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(testTickInterval)
	}
	t.Fatal(message)
}

func modelCollector() (EventBus.Bus, chan *membership.Model) {
	bus := EventBus.New()
	ch := make(chan *membership.Model, 32)
	_ = bus.Subscribe(helpers.MembershipChangedBusEventName, func(m *membership.Model) {
		ch <- m
	})
	return bus, ch
}

func drainModels(ch chan *membership.Model) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// countingClient records topology pushes and barrier notifications so tests can
// assert that a deposed leader stops emitting events.
type countingClient struct {
	mockRPCClient
	rebalanceMu     sync.Mutex
	rebalanceEpochs []uint64
	barrierMu       sync.Mutex
	barrierEpochs   []uint64
}

func (c *countingClient) RebalanceTopologyContext(_ context.Context, _, _ int, _ []string, epoch uint64, _ string) error {
	c.rebalanceMu.Lock()
	c.rebalanceEpochs = append(c.rebalanceEpochs, epoch)
	c.rebalanceMu.Unlock()
	return nil
}

func (c *countingClient) NotifyBarrierReadyContext(_ context.Context, epoch uint64) error {
	c.barrierMu.Lock()
	c.barrierEpochs = append(c.barrierEpochs, epoch)
	c.barrierMu.Unlock()
	return nil
}

func (c *countingClient) rebalanceCount() int {
	c.rebalanceMu.Lock()
	defer c.rebalanceMu.Unlock()
	return len(c.rebalanceEpochs)
}

func (c *countingClient) barrierCount() int {
	c.barrierMu.Lock()
	defer c.barrierMu.Unlock()
	return len(c.barrierEpochs)
}

func (c *countingClient) snapshotBarrierEpochs() []uint64 {
	c.barrierMu.Lock()
	defer c.barrierMu.Unlock()
	return append([]uint64(nil), c.barrierEpochs...)
}

func newTestLeaderSD(t *testing.T, selfName string) (*serviceDiscovery, chan *membership.Model, *config.Dcp) {
	t.Helper()
	cfg := &config.Dcp{}
	cfg.ApplyDefaults()
	cfg.Dcp.Group.Membership.RebalanceDelay = 100 * time.Millisecond
	bus, modelsCh := modelCollector()
	sd := NewServiceDiscovery(cfg, bus).(*serviceDiscovery)
	sd.SetSelfIdentity(selfName)
	sd.BeLeader()
	return sd, modelsCh, cfg
}

func newTestFollowerSD(t *testing.T) (*serviceDiscovery, chan *membership.Model) {
	t.Helper()
	bus, modelsCh := modelCollector()
	sd := NewServiceDiscovery(&config.Dcp{}, bus).(*serviceDiscovery)
	return sd, modelsCh
}

func connectFollower(
	t *testing.T,
	port int,
	leaderID *models.Identity,
	followerID *models.Identity,
	fSD *serviceDiscovery,
) Client {
	t.Helper()
	cli, err := NewClient(
		port, followerID, leaderID,
		WithClientServiceDiscovery(fSD),
		WithClientAssignmentStrategy(config.VBucketAssignmentConsistent),
	)
	if err != nil {
		t.Fatalf("NewClient(%s) failed: %v", followerID.Name, err)
	}
	fSD.AssignLeader(NewService(cli, leaderID.Name, leaderID.ClusterJoinTime))
	if err := cli.Register(); err != nil {
		t.Fatalf("Register(%s) failed: %v", followerID.Name, err)
	}
	return cli
}

// TestConsistency_SameNameReregistrationPublishesNewEpochToAllFollowers verifies
// that a follower restarting under an identical member name always produces a new
// topology epoch even when the member list is byte-for-byte unchanged, and that
// every surviving member receives the MembershipChanged event for the new epoch.
func TestConsistency_SameNameReregistrationPublishesNewEpochToAllFollowers(t *testing.T) {
	port := getFreePort(t)
	leaderID := &models.Identity{IP: "127.0.0.1", Name: "pod-leader", ClusterJoinTime: 1}
	leaderSD, leaderModels, _ := newTestLeaderSD(t, "pod-leader")
	srv := NewServer(port, leaderID, leaderSD)
	srv.Listen()
	defer srv.Shutdown()

	f1SD, f1Models := newTestFollowerSD(t)
	f1ID := &models.Identity{IP: "127.0.0.1", Name: "pod-f1", ClusterJoinTime: 2}
	f1Cli := connectFollower(t, port, leaderID, f1ID, f1SD)
	defer func() { _ = f1Cli.Close() }()

	// Re-registering member keeps the same name AND the same ClusterJoinTime:
	// without registration-seq fencing the leader would compute an identical epoch.
	f2SD, f2Models := newTestFollowerSD(t)
	f2ID := &models.Identity{IP: "127.0.0.1", Name: "pod-f2", ClusterJoinTime: 3}
	f2Cli := connectFollower(t, port, leaderID, f2ID, f2SD)

	leaderSD.monitorStep()
	var firstEpoch uint64
	waitFor(t, testWaitTimeout, func() bool {
		select {
		case m := <-leaderModels:
			firstEpoch = m.Epoch
			return true
		default:
			return false
		}
	}, "leader did not publish initial topology")
	waitFor(t, testWaitTimeout, func() bool { return len(f1Models) >= 1 }, "f1 missed initial topology")
	waitFor(t, testWaitTimeout, func() bool { return len(f2Models) >= 1 }, "f2 missed initial topology")
	if firstEpoch == 0 {
		t.Fatal("initial epoch must be non-zero")
	}

	// f2 disconnects and re-registers under the exact same identity (name + join time).
	_ = f2Cli.Close()
	waitFor(t, testWaitTimeout, func() bool {
		return !slices.Contains(leaderSD.GetAll(), "pod-f2")
	}, "leader did not evict disconnected pod-f2")
	drainModels(leaderModels)
	drainModels(f1Models)
	drainModels(f2Models)

	f2Cli2 := connectFollower(t, port, leaderID, f2ID, f2SD)
	defer func() { _ = f2Cli2.Close() }()
	waitFor(t, testWaitTimeout, func() bool {
		return slices.Contains(leaderSD.GetAll(), "pod-f2")
	}, "leader did not accept re-registered pod-f2")

	// Member list is identical to before ([pod-f1 pod-f2 pod-leader]); the epoch
	// must still advance because the registration generation changed.
	leaderSD.monitorStep()
	var secondEpoch uint64
	waitFor(t, testWaitTimeout, func() bool {
		select {
		case m := <-leaderModels:
			secondEpoch = m.Epoch
			return true
		default:
			return false
		}
	}, "leader did not publish topology after same-name re-registration")
	if secondEpoch == 0 || secondEpoch == firstEpoch {
		t.Fatalf("re-registration must produce a fresh non-ABA epoch: first=%d second=%d", firstEpoch, secondEpoch)
	}

	waitFor(t, testWaitTimeout, func() bool {
		select {
		case m := <-f1Models:
			return m.Epoch == secondEpoch
		default:
			return false
		}
	}, "surviving follower f1 did not receive the new epoch")
	waitFor(t, testWaitTimeout, func() bool {
		select {
		case m := <-f2Models:
			return m.Epoch == secondEpoch
		default:
			return false
		}
	}, "re-registered follower f2 did not receive the new epoch")

	// The barrier for the new epoch must still complete normally: all members
	// release, followers report over the active bidi stream, leader fans out ready.
	// f2's disconnect opened a departure safety window (RebalanceDelay=100ms); wait
	// for it to elapse and run another monitor tick so the window is cleared before
	// members release. The member list (and epoch) are unchanged, so no new event.
	time.Sleep(120 * time.Millisecond)
	drainModels(leaderModels)
	drainModels(f1Models)
	drainModels(f2Models)
	leaderSD.monitorStep()
	leaderSD.barrierMu.Lock()
	departureHeld := leaderSD.barrierHasDeparture
	leaderSD.barrierMu.Unlock()
	if departureHeld {
		t.Fatal("departure safety window should have cleared after RebalanceDelay elapsed")
	}
	_ = leaderSD.MarkReleased(context.Background(), secondEpoch)
	_ = f1SD.MarkReleased(context.Background(), secondEpoch)
	_ = f2SD.MarkReleased(context.Background(), secondEpoch)

	barrierCtx, cancel := context.WithTimeout(context.Background(), testWaitTimeout)
	defer cancel()
	if !leaderSD.WaitAllReleased(barrierCtx, secondEpoch) {
		t.Fatal("leader barrier never satisfied after re-registration")
	}
	barrierCtx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	if !f1SD.WaitAllReleased(barrierCtx2, secondEpoch) {
		t.Fatal("f1 barrier not released within 500ms")
	}
	barrierCtx3, cancel3 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel3()
	if !f2SD.WaitAllReleased(barrierCtx3, secondEpoch) {
		t.Fatal("f2 barrier not released within 500ms")
	}

	leaderSD.RemoveAll()
}

// TestConsistency_StaleSessionReleaseReportIsFenced covers the leader side: a
// release report arriving on a session that was already replaced by a newer
// registration under the same member name must not touch the current barrier.
func TestConsistency_StaleSessionReleaseReportIsFenced(t *testing.T) {
	leaderID := &models.Identity{IP: "127.0.0.1", Name: "pod-leader", ClusterJoinTime: 1}
	sd, _, _ := newTestLeaderSD(t, "pod-leader")

	srv := &server{handler: &Handler{myIdentity: leaderID, serviceDiscovery: sd}}
	var stateMu sync.Mutex
	var registered *Service

	oldSvc := NewService(&mockRPCClient{connected: true}, "pod-f1", 100)
	oldSvc.AssignmentStrategy = config.VBucketAssignmentConsistent
	sd.Add(oldSvc)

	// Establish barrier epoch E1 with the old session active.
	sd.monitorStep()
	epoch1 := sd.barrierEpoch
	if epoch1 == 0 {
		t.Fatal("expected non-zero barrier epoch after first monitorStep")
	}

	// New session for the same member name supersedes the old service.
	newSvc := NewService(&mockRPCClient{connected: true}, "pod-f1", 100)
	newSvc.AssignmentStrategy = config.VBucketAssignmentConsistent
	registered = newSvc
	sd.Add(newSvc) // closes oldSvc.Client and replaces the map entry
	sd.monitorStep()
	epoch2 := sd.barrierEpoch
	if epoch2 == epoch1 {
		t.Fatalf("re-registration must advance the epoch: e1=%d e2=%d", epoch1, epoch2)
	}

	// A late release report riding the OLD session (epoch1) must be discarded.
	oldRegistered := oldSvc
	srv.handleReleasedReport(newBidiSession(nil, nil, nil, nil), &sessionMessage{
		Kind: messageKindReleasedReport, Epoch: epoch1,
	}, &stateMu, &oldRegistered)
	sd.barrierMu.Lock()
	_, recorded := sd.peerReleasedEpochs["pod-f1"]
	sd.barrierMu.Unlock()
	if recorded {
		t.Fatal("stale session release report polluted the current barrier state")
	}

	// Even a report carrying the current epoch but arriving on the stale session
	// must be rejected: the session itself is no longer authoritative.
	srv.handleReleasedReport(newBidiSession(nil, nil, nil, nil), &sessionMessage{
		Kind: messageKindReleasedReport, Epoch: epoch2,
	}, &stateMu, &oldRegistered)
	sd.barrierMu.Lock()
	staleEpoch := sd.peerReleasedEpochs["pod-f1"]
	sd.barrierMu.Unlock()
	if staleEpoch != 0 {
		t.Fatalf("superseded session must never record releases, got epoch=%d", staleEpoch)
	}

	// The active session reporting the current epoch is accepted and, together
	// with the leader's own release, satisfies the barrier.
	srv.handleReleasedReport(newBidiSession(nil, nil, nil, nil), &sessionMessage{
		Kind: messageKindReleasedReport, Epoch: epoch2,
	}, &stateMu, &registered)
	sd.barrierMu.Lock()
	activeEpoch := sd.peerReleasedEpochs["pod-f1"]
	sd.barrierMu.Unlock()
	if activeEpoch != epoch2 {
		t.Fatalf("active session release must be recorded: got=%d want=%d", activeEpoch, epoch2)
	}

	_ = sd.MarkReleased(context.Background(), epoch2)
	ctx, cancel := context.WithTimeout(context.Background(), testWaitTimeout)
	defer cancel()
	if !sd.WaitAllReleased(ctx, epoch2) {
		t.Fatal("barrier did not satisfy through the active session release")
	}
}

// TestConsistency_FollowerDropsStaleLeaderPushes covers the follower side:
// topology pushes and barrier-ready notifications from a superseded leader
// session must not affect the barrier of the current leader relationship.
func TestConsistency_FollowerDropsStaleLeaderPushes(t *testing.T) {
	fSD, fModels := newTestFollowerSD(t)

	staleLeader := &countingClient{mockRPCClient: mockRPCClient{connected: true}}
	activeLeader := &countingClient{mockRPCClient: mockRPCClient{connected: true}}

	// Old leader relationship first.
	fSD.AssignLeader(NewService(staleLeader, "pod-leader", 1))
	baseTopology := func(epoch uint64) *membership.Model {
		return &membership.Model{
			MemberNumber:       2,
			TotalMembers:       2,
			MemberID:           "pod-f1",
			MemberIDs:          []string{"pod-f1", "pod-leader"},
			Epoch:              epoch,
			AssignmentStrategy: config.VBucketAssignmentConsistent,
		}
	}
	fSD.setFollowerTopologyInfo(staleLeader, baseTopology(100))
	waitFor(t, testWaitTimeout, func() bool { return len(fModels) == 1 }, "initial topology not published")
	drainModels(fModels)

	// Leadership moves to a new session; the stale leader is superseded.
	fSD.AssignLeader(NewService(activeLeader, "pod-leader", 2))
	fSD.setFollowerTopologyInfo(activeLeader, baseTopology(200))
	waitFor(t, testWaitTimeout, func() bool { return len(fModels) == 1 }, "new leader topology not published")
	drainModels(fModels)

	// Late topology push from the stale leader: no new event, barrier epoch untouched.
	fSD.setFollowerTopologyInfo(staleLeader, baseTopology(100))
	select {
	case m := <-fModels:
		t.Fatalf("stale leader topology push produced a MembershipChanged event: %+v", m)
	case <-time.After(50 * time.Millisecond):
	}
	fSD.barrierMu.Lock()
	barrierEpoch := fSD.barrierEpoch
	readyEpoch := fSD.barrierReadyEpoch
	fSD.barrierMu.Unlock()
	if barrierEpoch != 200 {
		t.Fatalf("stale topology clobbered barrier epoch: got=%d want=200", barrierEpoch)
	}

	// Late barrier-ready notification from the stale leader must not release us.
	fSD.onClientBarrierReady(staleLeader, 100)
	fSD.barrierMu.Lock()
	readyEpoch = fSD.barrierReadyEpoch
	fSD.barrierMu.Unlock()
	if readyEpoch == 100 {
		t.Fatal("stale leader barrier-ready notification satisfied the current barrier")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if fSD.WaitAllReleased(ctx, 200) {
		t.Fatal("WaitAllReleased(200) returned true from a stale leader notification")
	}

	// The active leader's barrier-ready for the current epoch releases promptly.
	fSD.onClientBarrierReady(activeLeader, 200)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel2()
	if !fSD.WaitAllReleased(ctx2, 200) {
		t.Fatal("active leader barrier-ready did not release the barrier within 500ms")
	}
}

// TestConsistency_DeposedLeaderStopsTopologyAndBarrierBroadcasts verifies that
// losing leadership aborts in-flight broadcasts and prevents any further
// old-term topology/barrier events from reaching followers.
func TestConsistency_DeposedLeaderStopsTopologyAndBarrierBroadcasts(t *testing.T) {
	sd, _, _ := newTestLeaderSD(t, "pod-leader")

	stalledStarted := make(chan struct{})
	unblock := make(chan struct{})
	stalled := &blockingRebalanceClient{
		mockRPCClient: mockRPCClient{connected: true},
		onRebalanceCtx: func(ctx context.Context) error {
			close(stalledStarted)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	healthy := &countingClient{mockRPCClient: mockRPCClient{connected: true}}
	svcStalled := NewService(stalled, "pod-stalled", 2)
	svcStalled.AssignmentStrategy = config.VBucketAssignmentConsistent
	svcHealthy := NewService(healthy, "pod-healthy", 3)
	svcHealthy.AssignmentStrategy = config.VBucketAssignmentConsistent
	sd.Add(svcStalled)
	sd.Add(svcHealthy)

	stepDone := make(chan struct{})
	go func() {
		defer close(stepDone)
		sd.monitorStep()
	}()
	select {
	case <-stalledStarted:
	case <-time.After(testWaitTimeout):
		t.Fatal("stalled follower never received the topology broadcast")
	}
	waitFor(t, testWaitTimeout, func() bool { return healthy.rebalanceCount() >= 1 },
		"healthy follower did not receive the topology broadcast")

	// Depose the leader: the in-flight stalled RPC is canceled via the term context
	// and monitorStep returns promptly without emitting any further events.
	sd.DontBeLeader()
	select {
	case <-stepDone:
	case <-time.After(testWaitTimeout):
		t.Fatal("monitorStep did not abort after DontBeLeader")
	}
	rebalancesAfterDemotion := healthy.rebalanceCount()

	// Any barrier fan-out started after demotion must not produce notifications.
	sd.broadcastBarrierReady(999)
	if got := healthy.barrierCount(); got != 0 {
		t.Fatalf("deposed leader emitted %d barrier notification(s) after stepping down", got)
	}

	// A subsequent monitorStep while deposed must be a no-op (no new pushes).
	sd.monitorStep()
	time.Sleep(50 * time.Millisecond)
	if got := healthy.rebalanceCount(); got != rebalancesAfterDemotion {
		t.Fatalf("deposed leader emitted new topology events after demotion: before=%d after=%d",
			rebalancesAfterDemotion, got)
	}

	close(unblock)
}

// TestConsistency_DeposedLeaderSkipsLegacyBarrierClients covers the non-context
// legacy client branch: once the term rotates, legacy NotifyBarrierReady calls
// are skipped rather than issued with stale-term data.
func TestConsistency_DeposedLeaderSkipsLegacyBarrierClients(t *testing.T) {
	sd, _, _ := newTestLeaderSD(t, "pod-leader")

	legacy := &legacyBarrierClient{mockRPCClient: mockRPCClient{connected: true}}
	svc := NewService(legacy, "pod-legacy", 2)
	svc.AssignmentStrategy = config.VBucketAssignmentConsistent
	sd.Add(svc)

	// While leader, the legacy client is notified normally.
	sd.broadcastBarrierReady(111)
	waitFor(t, testWaitTimeout, func() bool {
		legacy.mu.Lock()
		defer legacy.mu.Unlock()
		return len(legacy.epochs) == 1 && legacy.epochs[0] == 111
	}, "legacy client did not receive barrier notification while leader")

	// After losing leadership, no further legacy notification may be issued.
	sd.DontBeLeader()
	sd.broadcastBarrierReady(222)
	time.Sleep(50 * time.Millisecond)
	legacy.mu.Lock()
	got := append([]uint64(nil), legacy.epochs...)
	legacy.mu.Unlock()
	if len(got) != 1 || got[0] != 111 {
		t.Fatalf("deposed leader notified legacy client with stale data: %v", got)
	}
}

// legacyBarrierClient only implements the non-context barrier interface,
// forcing the legacy branch in broadcastBarrierReady.
type legacyBarrierClient struct {
	mockRPCClient
	mu     sync.Mutex
	epochs []uint64
}

func (l *legacyBarrierClient) NotifyBarrierReady(epoch uint64) error {
	l.mu.Lock()
	l.epochs = append(l.epochs, epoch)
	l.mu.Unlock()
	return nil
}

// TestConsistency_BarrierClearsWithinHundredsOfMilliseconds pins the normal-path
// latency: once every surviving member has released, all barriers open quickly.
func TestConsistency_BarrierClearsWithinHundredsOfMilliseconds(t *testing.T) {
	sd, _, _ := newTestLeaderSD(t, "pod-leader")

	followerClients := make([]*countingClient, 0, 3)
	for i, name := range []string{"pod-f1", "pod-f2", "pod-f3"} {
		cli := &countingClient{mockRPCClient: mockRPCClient{connected: true}}
		svc := NewService(cli, name, int64(10+i))
		svc.AssignmentStrategy = config.VBucketAssignmentConsistent
		sd.Add(svc)
		followerClients = append(followerClients, cli)
	}

	sd.monitorStep()
	epoch := sd.barrierEpoch
	if epoch == 0 {
		t.Fatal("expected non-zero barrier epoch")
	}

	// Simulate followers releasing with small staggered delays, as real members do.
	for i, name := range []string{"pod-f1", "pod-f2", "pod-f3"} {
		go func(peer string, delay time.Duration) {
			time.Sleep(delay)
			sd.onPeerReleased(peer, epoch)
		}(name, time.Duration(10*(i+1))*time.Millisecond)
	}

	start := time.Now()
	_ = sd.MarkReleased(context.Background(), epoch)
	ctx, cancel := context.WithTimeout(context.Background(), testWaitTimeout)
	defer cancel()
	if !sd.WaitAllReleased(ctx, epoch) {
		t.Fatal("barrier never satisfied after all members released")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("barrier took %s to clear, want <= 500ms", elapsed)
	}

	// Every follower must have been notified exactly once for the satisfied epoch.
	for i, cli := range followerClients {
		waitFor(t, testWaitTimeout, func() bool { return cli.barrierCount() >= 1 },
			"follower barrier notification missing")
		got := cli.snapshotBarrierEpochs()
		if len(got) != 1 || got[0] != epoch {
			t.Fatalf("follower %d got unexpected barrier epochs: %v", i, got)
		}
	}
}

// TestConsistency_RereregistrationEpochAdvancesWithIdenticalMemberList is a
// fast, server-less regression for the epoch guarantee: repeated identical
// registrations under the same name + join time keep advancing epochs because
// each registration allocates a new monotonic sequence number.
func TestConsistency_RereregistrationEpochAdvancesWithIdenticalMemberList(t *testing.T) {
	sd, modelsCh, _ := newTestLeaderSD(t, "pod-leader")
	seenEpochs := make(map[uint64]struct{})

	for round := 0; round < 3; round++ {
		svc := NewService(&mockRPCClient{connected: true}, "pod-f1", 100)
		svc.AssignmentStrategy = config.VBucketAssignmentConsistent
		sd.Add(svc)
		sd.monitorStep()

		var m *membership.Model
		select {
		case m = <-modelsCh:
		case <-time.After(testWaitTimeout):
			t.Fatalf("round %d: no topology published", round)
		}
		if m.Epoch == 0 {
			t.Fatalf("round %d: zero epoch", round)
		}
		if _, dup := seenEpochs[m.Epoch]; dup {
			t.Fatalf("round %d: repeated ABA epoch %d with identical member list", round, m.Epoch)
		}
		seenEpochs[m.Epoch] = struct{}{}
	}
}
