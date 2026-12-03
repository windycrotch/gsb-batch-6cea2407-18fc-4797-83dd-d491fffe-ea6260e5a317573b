// SPDX-License-Identifier: GPL-3.0-or-later

package core_test

// Lifecycle-axis acceptance tests. They drive a real core with a fake
// docker and REAL unix-socket egg clients (the same nodeclient the egg
// uses), so what is asserted here is the externally observable state:
// status/top snapshots, notices, connection flags and socket files.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/K4ryuu/CS2-Egg-Go/internal/egg/nodeclient"
	"github.com/K4ryuu/CS2-Egg-Go/internal/node/core"
	"github.com/K4ryuu/CS2-Egg-Go/internal/node/nodeconfig"
	"github.com/K4ryuu/CS2-Egg-Go/internal/proto"
)

// scriptedDocker is a fake whose event stream can be reconnected, so the
// docker-event-drop/reconnect path is exercisable.
type scriptedDocker struct {
	mu      sync.Mutex
	running []core.Container
	events  chan core.Event
	errc    chan error
}

func newScripted(running ...core.Container) *scriptedDocker {
	// buffered so the core never blocks delivering an event while the test
	// is still consuming the previous one
	return &scriptedDocker{running: running, events: make(chan core.Event, 64), errc: make(chan error, 1)}
}

func (f *scriptedDocker) Running(context.Context, []string) ([]core.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]core.Container(nil), f.running...), nil
}

func (f *scriptedDocker) Inspect(_ context.Context, id string) (core.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.running {
		if c.ID == id {
			return c, nil
		}
	}
	return core.Container{}, os.ErrNotExist
}

func (f *scriptedDocker) Events(context.Context, []string) (<-chan core.Event, <-chan error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.events, f.errc
}

func (f *scriptedDocker) setRunning(cs ...core.Container) {
	f.mu.Lock()
	f.running = cs
	f.mu.Unlock()
}

// replaceStream swaps in a fresh event channel, simulating docker's stream
// reconnecting. It is safe to call while Run holds the previous channel.
func (f *scriptedDocker) replaceStream() chan core.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan core.Event, 64)
	f.events = ch
	return ch
}

func (f *scriptedDocker) send(ev core.Event) {
	f.mu.Lock()
	ch := f.events
	f.mu.Unlock()
	ch <- ev
}

// noticeLog collects every notice with a mutex for cross-goroutine reads.
type noticeLog struct {
	mu sync.Mutex
	ns []core.Notice
}

func (l *noticeLog) add(n core.Notice) {
	l.mu.Lock()
	l.ns = append(l.ns, n)
	l.mu.Unlock()
}

func (l *noticeLog) kinds() []core.Notice {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]core.Notice(nil), l.ns...)
}

func (l *noticeLog) count(kind string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, x := range l.ns {
		if x.Kind == kind {
			n++
		}
	}
	return n
}

func (l *noticeLog) last(kind string) (core.Notice, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.ns) - 1; i >= 0; i-- {
		if l.ns[i].Kind == kind {
			return l.ns[i], true
		}
	}
	return core.Notice{}, false
}

// waitNotice polls for an async notice of kind (notices are fanned out on
// their own goroutine, so an immediate read can race the delivery).
func (l *noticeLog) waitNotice(t *testing.T, kind string) core.Notice {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := l.last(kind); ok {
			return n
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %s notice; saw %+v", kind, l.kinds())
	return core.Notice{}
}

func newTestCore(t *testing.T, d core.Docker) (*core.Core, <-chan core.Event, func()) {
	t.Helper()
	c := core.New(d, nodeconfig.Default(), []string{"metrics"},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	events, unsub := c.Subscribe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	return c, events, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("core did not stop")
		}
		unsub()
	}
}

func eggConnect(t *testing.T, ctx context.Context, vol, boot string) *nodeclient.Client {
	t.Helper()
	cl, err := nodeclient.Connect(ctx, filepath.Join(vol, "egg", nodeclient.SocketName), 2*time.Second,
		proto.Hello{BootID: boot})
	if err != nil {
		t.Fatalf("egg connect: %v", err)
	}
	return cl
}

func snapRow(c *core.Core, name string) core.ContainerStatus {
	st := c.Status("v", "b")
	for _, cs := range st.Containers {
		if cs.Name == name {
			return cs
		}
	}
	return core.ContainerStatus{}
}

func waitSnap(t *testing.T, c *core.Core, name string, ok func(core.ContainerStatus) bool) core.ContainerStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if row := snapRow(c, name); ok(row) {
			return row
		}
		time.Sleep(5 * time.Millisecond)
	}
	row := snapRow(c, name)
	t.Fatalf("snapshot for %q never matched: %+v", name, row)
	return row
}

// A fresh container shows only its uuid until the egg connects and reports;
// every phase of the axis must be reflected by Connected/Reported and the
// name/map/players fields, all from the same snapshot instant.
func TestLifecycleAxisPhases(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	c, events, stop := newTestCore(t, d)
	defer stop()
	waitFor(t, events, core.Start)

	// phase 1: container up, egg not there yet
	row := snapRow(c, "uuid-A")
	if row.Connected || row.Reported || row.Server != "" || row.Map != "" || row.Players != 0 {
		t.Fatalf("fresh container must carry no egg facts: %+v", row)
	}
	if c.Connected("uuid-A") {
		t.Fatal("must not be connected before the egg joins")
	}
	if _, reported := c.State("uuid-A"); reported {
		t.Fatal("must not be reported before a server.state")
	}
	if err := c.Send("uuid-A", &proto.VpkStatus{}); err != core.ErrNotConnected {
		t.Fatalf("send before connect must fail, got %v", err)
	}

	// phase 2: egg connected, still nothing reported
	ctx := context.Background()
	cl := eggConnect(t, ctx, vol, "b1")
	defer cl.Close()
	waitFor(t, events, core.EggConnected)
	row = waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Connected })
	if !row.Connected || row.Reported {
		t.Fatalf("connected but unreported phase wrong: %+v", row)
	}
	if !c.Connected("uuid-A") {
		t.Fatal("Connected must match the snapshot")
	}

	// phase 3: egg reports, snapshot and direct reads agree at one instant
	cl.Send(&proto.ServerState{Name: "Retake #1", Map: "de_dust2", Players: 5, Up: true})
	row = waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported })
	if !row.Connected || !row.Reported || row.Server != "Retake #1" || row.Map != "de_dust2" || row.Players != 5 || !row.Up {
		t.Fatalf("reported phase wrong: %+v", row)
	}
	st, reported := c.State("uuid-A")
	if !reported || st.Name != "Retake #1" || st.Map != "de_dust2" || st.Players != 5 {
		t.Fatalf("State() disagrees with snapshot: %+v reported=%v", st, reported)
	}
}

// When the egg drops, the snapshot must immediately stop showing it online
// and must drop the previous connection's map and players: no "disconnected
// yet still online" and no stale numbers while the next egg connects.
func TestDisconnectClearsTheConnectionFacts(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	c, events, stop := newTestCore(t, d)
	defer stop()
	waitFor(t, events, core.Start)

	ctx := context.Background()
	cl := eggConnect(t, ctx, vol, "b1")
	waitFor(t, events, core.EggConnected)
	cl.Send(&proto.ServerState{Name: "Retake #1", Map: "de_dust2", Players: 9, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported && r.Players == 9 })

	cl.Close()
	waitFor(t, events, core.EggGone)
	row := waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return !r.Connected })
	if row.Connected {
		t.Fatalf("a gone egg must read offline: %+v", row)
	}
	if row.Reported || row.Map != "" || row.Players != 0 || row.Server != "" || row.Up {
		t.Fatalf("the old connection's facts must be cleared: %+v", row)
	}
	if c.Connected("uuid-A") {
		t.Fatal("Connected must be false once the egg left")
	}
	if st, reported := c.State("uuid-A"); reported || st.Map != "" || st.Players != 0 {
		t.Fatalf("State must reset on disconnect: %+v reported=%v", st, reported)
	}

	// the egg reconnects: it starts clean and its own first report wins,
	// with nothing carried over from the previous connection
	cl2 := eggConnect(t, ctx, vol, "b2")
	defer cl2.Close()
	waitFor(t, events, core.EggConnected)
	row = waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Connected && !r.Reported })
	if row.Reported || row.Map != "" || row.Players != 0 {
		t.Fatalf("a new connection starts unreported and empty: %+v", row)
	}
	cl2.Send(&proto.ServerState{Name: "Retake #1", Map: "de_mirage", Players: 2, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported && r.Map == "de_mirage" && r.Players == 2 })
}

// A container restart rebuilds the entry from zero: the new run never shows
// the previous run's map, players or name until its own egg reports them.
func TestContainerRestartStartsFromACleanEntry(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	c, events, stop := newTestCore(t, d)
	defer stop()
	waitFor(t, events, core.Start)

	ctx := context.Background()
	cl := eggConnect(t, ctx, vol, "b1")
	waitFor(t, events, core.EggConnected)
	cl.Send(&proto.ServerState{Name: "Retake #1", Map: "de_dust2", Players: 11, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported })
	cl.Close()

	// the container exits and starts again (same name, fresh run)
	d.setRunning()
	d.send(core.Event{Kind: core.Die, Container: cont, ExitCode: 0})
	waitFor(t, events, core.Die)
	d.setRunning(cont)
	d.send(core.Event{Kind: core.Start, Container: cont})
	waitFor(t, events, core.Start)

	if rows := c.Status("v", "b").Containers; len(rows) != 1 {
		t.Fatalf("one container expected, got %+v", rows)
	}
	row := snapRow(c, "uuid-A")
	if row.Connected || row.Reported || row.Server != "" || row.Map != "" || row.Players != 0 {
		t.Fatalf("the restarted container must inherit no run facts: %+v", row)
	}
	// the socket for the new generation exists and accepts a fresh egg
	if _, err := os.Stat(core.SocketPath(vol)); err != nil {
		t.Fatalf("socket must be re-listed after restart: %v", err)
	}
	cl2 := eggConnect(t, ctx, vol, "b2")
	defer cl2.Close()
	waitFor(t, events, core.EggConnected)
	cl2.Send(&proto.ServerState{Name: "Retake #1", Map: "de_nuke", Players: 1, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported && r.Map == "de_nuke" })
}

// On container removal (docker destroy) the remembered name must be
// forgotten, so it can never label a later, different container, and the
// socket file/listener must be cleaned up.
func TestDestroyForgetsNameAndFreesTheSocket(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	var logs noticeLog
	c, events, stop := newTestCore(t, d)
	c.OnNotify(logs.add)
	defer stop()
	waitFor(t, events, core.Start)

	ctx := context.Background()
	cl := eggConnect(t, ctx, vol, "b1")
	waitFor(t, events, core.EggConnected)
	cl.Send(&proto.ServerState{Name: "Retake #1", Map: "de_dust2", Players: 3, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported })
	cl.Close()

	// die then destroy, as docker emits for a removed container
	d.setRunning()
	d.send(core.Event{Kind: core.Die, Container: cont, ExitCode: 0})
	waitFor(t, events, core.Die)
	d.send(core.Event{Kind: core.Destroy, Container: cont})
	waitFor(t, events, core.Destroy)

	if len(c.Containers()) != 0 {
		t.Fatal("registry must be empty after destroy")
	}
	if _, err := os.Stat(core.SocketPath(vol)); !os.IsNotExist(err) {
		t.Fatalf("socket file must be gone after destroy, stat err=%v", err)
	}
	// a notice referencing the now-dead container must not borrow its name
	c.Notify(core.NoticeCleanupDone, "uuid-A", nil)
	n := logs.waitNotice(t, core.NoticeCleanupDone)
	if n.Server != "" {
		t.Fatalf("a destroyed container must resolve to no name, got %+v", n)
	}

	// a DIFFERENT container reusing the same volume slot must not inherit
	// the old server name, before or after its own egg reports
	other := core.Container{ID: "2", Name: "uuid-B", Image: "img", Volume: vol}
	d.setRunning(other)
	d.send(core.Event{Kind: core.Start, Container: other})
	waitFor(t, events, core.Start)
	if row := snapRow(c, "uuid-B"); row.Server != "" || row.Map != "" {
		t.Fatalf("the new container must not inherit the old name: %+v", row)
	}
	c.Notify(core.NoticeServerStart, "uuid-B", nil)
	if n := logs.waitNotice(t, core.NoticeServerStart); n.Server != "" {
		t.Fatalf("a new container with no report must have an empty label, got %+v", n)
	}
}

// A plain Die (container stopped but not removed) keeps the remembered name
// for the same container's next run, but only that same container.
func TestRememberedNameIsScopedToTheSameContainer(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	var logs noticeLog
	c, events, stop := newTestCore(t, d)
	c.OnNotify(logs.add)
	defer stop()
	waitFor(t, events, core.Start)

	ctx := context.Background()
	cl := eggConnect(t, ctx, vol, "b1")
	waitFor(t, events, core.EggConnected)
	cl.Send(&proto.ServerState{Name: "Retake #1", Map: "de_dust2", Players: 3, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported })
	cl.Close()

	d.setRunning()
	d.send(core.Event{Kind: core.Die, Container: cont, ExitCode: 0})
	waitFor(t, events, core.Die)

	// same container, new run: a start notice before the egg reports may
	// use the remembered name
	d.setRunning(cont)
	d.send(core.Event{Kind: core.Start, Container: cont})
	waitFor(t, events, core.Start)
	c.Notify(core.NoticeServerStart, "uuid-A", nil)
	if n := logs.waitNotice(t, core.NoticeServerStart); n.Server != "Retake #1" {
		t.Fatalf("same container may reuse its remembered name, got %+v", n)
	}
	// but the snapshot itself stays empty until this run's egg reports
	if row := snapRow(c, "uuid-A"); row.Server != "" || row.Reported {
		t.Fatalf("the snapshot must not show a remembered name as a fact: %+v", row)
	}
}

// Notices and snapshots must tell the same story: the name on a stop notice
// is exactly what the last live snapshot carried (or the remembered name
// when nothing was reported this run).
func TestNoticeNamesMatchTheSnapshot(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	var logs noticeLog
	c, events, stop := newTestCore(t, d)
	c.OnNotify(logs.add)
	defer stop()
	waitFor(t, events, core.Start)

	ctx := context.Background()
	cl := eggConnect(t, ctx, vol, "b1")
	waitFor(t, events, core.EggConnected)
	cl.Send(&proto.ServerState{Name: "Retake #1", Map: "de_dust2", Players: 4, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported })

	// the egg reports a real crash on its way out, then the container dies
	cl.Send(&proto.Crash{ExitCode: 139, Map: "de_dust2", Players: 4})
	crash := logs.waitNotice(t, core.NoticeCrash)
	if crash.Server != "Retake #1" {
		t.Fatalf("crash notice name %q must match the snapshot", crash.Server)
	}
	cl.Close()
	waitFor(t, events, core.EggGone)

	d.setRunning()
	d.send(core.Event{Kind: core.Die, Container: cont, ExitCode: 139})
	waitFor(t, events, core.Die)
	n := logs.waitNotice(t, core.NoticeServerStop)
	if n.Server != "Retake #1" {
		t.Fatalf("stop notice name %q must match the reported name", n.Server)
	}
	if n.Fields["reason"] != core.StopCrash {
		t.Fatalf("an egg-reported crash must make the stop a crash, got %v", n.Fields["reason"])
	}
}

// Repeated reconcile Starts for an already-running container are idempotent:
// one socket listener, one entry, and no duplicate server.start notice.
func TestReconcileStartIsIdempotent(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	var logs noticeLog
	c, events, stop := newTestCore(t, d)
	c.OnNotify(logs.add)
	defer stop()
	waitFor(t, events, core.Start)

	// feed several more Start events the way a reconnecting reconcile would
	for i := 0; i < 3; i++ {
		d.send(core.Event{Kind: core.Start, Container: cont})
		waitFor(t, events, core.Start)
	}
	if rows := c.Status("v", "b").Containers; len(rows) != 1 {
		t.Fatalf("idempotent start must keep one row, got %d", len(rows))
	}
	if logs.count(core.NoticeServerStart) != 0 {
		t.Fatal("a reconcile Start must not re-fire server.start")
	}
	// exactly one listener: a second egg dial must be accepted, and there
	// must still be just the one socket file
	ctx := context.Background()
	cl := eggConnect(t, ctx, vol, "b1")
	waitFor(t, events, core.EggConnected)
	cl.Close()
	waitFor(t, events, core.EggGone)
	if entries, _ := os.ReadDir(filepath.Join(vol, "egg")); len(entries) != 1 || entries[0].Name() != core.SocketName {
		t.Fatalf("expected exactly the one socket file, got %v", entries)
	}
}

// Rapid egg reconnects must never leave a duplicate or leaked listener, and
// a connection from an old generation must not overwrite the new run.
func TestRapidReconnectAndRestartDoNotLeakOrStomp(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	c, events, stop := newTestCore(t, d)
	defer stop()
	waitFor(t, events, core.Start)
	ctx := context.Background()

	// hammer reconnects: each new connection replaces the previous one
	for i := 0; i < 6; i++ {
		cl := eggConnect(t, ctx, vol, "b")
		waitFor(t, events, core.EggConnected)
		cl.Send(&proto.ServerState{Map: "de_dust2", Players: i + 1, Up: true})
		waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported && r.Players == i+1 })
		cl.Close()
		waitFor(t, events, core.EggGone)
	}
	if entries, _ := os.ReadDir(filepath.Join(vol, "egg")); len(entries) != 1 {
		t.Fatalf("reconnects leaked socket files: %v", entries)
	}

	// restart: old socket closed, new generation's socket is the only file
	d.setRunning()
	d.send(core.Event{Kind: core.Die, Container: cont, ExitCode: 0})
	waitFor(t, events, core.Die)
	d.setRunning(cont)
	d.send(core.Event{Kind: core.Start, Container: cont})
	waitFor(t, events, core.Start)
	if entries, _ := os.ReadDir(filepath.Join(vol, "egg")); len(entries) != 1 || entries[0].Name() != core.SocketName {
		t.Fatalf("restart must leave exactly one socket, got %v", entries)
	}
	// the new run is empty and accepts a fresh egg; old generation messages
	// cannot reach it (the old client is closed and its gen is fenced)
	if row := snapRow(c, "uuid-A"); row.Reported || row.Players != 0 {
		t.Fatalf("new generation must start empty: %+v", row)
	}
	cl := eggConnect(t, ctx, vol, "b-new")
	waitFor(t, events, core.EggConnected)
	cl.Send(&proto.ServerState{Map: "de_mirage", Players: 7, Up: true})
	waitSnap(t, c, "uuid-A", func(r core.ContainerStatus) bool { return r.Reported && r.Map == "de_mirage" && r.Players == 7 })
}

// When the docker event stream drops and reconnects, the following
// reconcile must not duplicate listeners or fire spurious start notices for
// the containers that kept running throughout.
func TestEventStreamReconnectReconcilesWithoutDuplicates(t *testing.T) {
	vol := shortTempDir(t)
	cont := core.Container{ID: "1", Name: "uuid-A", Image: "img", Volume: vol}
	d := newScripted(cont)
	var logs noticeLog
	c, events, stop := newTestCore(t, d)
	c.OnNotify(logs.add)
	defer stop()
	waitFor(t, events, core.Start)

	// break the event stream: Run sleeps 5s then reconciles against the
	// still-running container and re-subscribes to a fresh channel
	d.errc <- io.EOF
	d.replaceStream() // swap under the lock; closing is unnecessary for the fake

	// give the reconnect/reconcile loop time to run its 5s backoff and
	// reconcile at least once against the still-running container
	deadline := time.Now().Add(12 * time.Second)
	reconciled := false
	for time.Now().Before(deadline) {
		if rows := c.Status("v", "b").Containers; len(rows) == 1 && logs.count(core.NoticeServerStart) == 0 {
			if entries, _ := os.ReadDir(filepath.Join(vol, "egg")); len(entries) == 1 {
				reconciled = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !reconciled {
		t.Fatal("reconnect/reconcile never settled")
	}
	if rows := c.Status("v", "b").Containers; len(rows) != 1 {
		t.Fatalf("reconcile after reconnect must keep one row, got %+v", rows)
	}
	if entries, _ := os.ReadDir(filepath.Join(vol, "egg")); len(entries) != 1 {
		t.Fatalf("reconnect must not leak listeners: %v", entries)
	}
	if logs.count(core.NoticeServerStart) != 0 {
		t.Fatal("reconcile must not fire server.start for an already-up container")
	}
}
