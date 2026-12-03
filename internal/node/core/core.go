// SPDX-License-Identifier: GPL-3.0-or-later

// Package core is what every node module builds on: the running CS2
// containers, their lifecycle events, and a socket into each one's egg.
// Modules never see docker or sockets, only this.
package core

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/K4ryuu/CS2-Egg-Go/internal/node/nodeconfig"
	"github.com/K4ryuu/CS2-Egg-Go/internal/proto"
)

// ErrNotConnected: the container's egg has no open socket connection.
var ErrNotConnected = errors.New("egg not connected")

// Handler receives one message from a container's egg.
type Handler func(container string, msg proto.Message)

// Core tracks containers and talks to their eggs.
type Core struct {
	docker  Docker
	cfg     nodeconfig.Config
	log     *slog.Logger
	modules []string // advertised in the node's hello

	// Passive cores (status, doctor) only watch docker; they never open
	// sockets in the volumes, those belong to the running daemon.
	Passive bool
	// ConfigPath is where cfg came from, for ConfigNow.
	ConfigPath string

	mu         sync.Mutex
	containers map[string]*entry
	// names is the last name each server reported, kept across restarts of
	// the SAME container. A container is up for a second or two before its
	// egg connects and asks the engine what the server is called, so
	// "server up" would otherwise never carry a name: the one from the last
	// run is the same server, unless somebody renamed it in between. The map
	// is keyed by container name (a panel uuid), so a remembered name can
	// never follow a different container, and it is deleted on Destroy.
	names     map[string]string
	nextGen   int // every container (re)start takes a fresh generation
	subs      map[int]chan Event
	nextSub   int
	handlers  map[proto.Type][]Handler
	providers map[string]func() any
	remote    *Status
	notifiers []chan Notice
	synced    bool // first reconcile done; servers found before it were already up
	closed    bool // Run returned: late socket callbacks must do nothing
}

// Phase is where one container sits on the lifecycle axis. It is the single
// source of truth that status, top and the snapshots derive from, so a
// container can never show "online" after its egg left or carry one run's
// numbers into the next run.
type Phase int

const (
	// PhaseStarting: the container exists but its egg has not connected yet.
	PhaseStarting Phase = iota
	// PhaseConnected: the egg is on the socket, no server.state arrived yet.
	PhaseConnected
	// PhaseReported: the current connection sent at least one server.state.
	PhaseReported
)

func (p Phase) String() string {
	return [...]string{"starting", "connected", "reported"}[p]
}

type entry struct {
	c    Container
	sock *sockServer
	// gen identifies this run of the container. A socket opened for an
	// earlier generation is fenced off when its callbacks land, so a dying
	// connection cannot overwrite the fresh entry built after a restart.
	gen int
	// connID identifies the live egg connection within this generation. It
	// increments on every accept, so a slow old connection can never clear
	// the state of the connection that replaced it.
	connID int

	egg       proto.Hello // the live egg's hello (version, build stamp)
	phase     Phase
	state     proto.ServerState // the live connection's last server.state
	connected bool              // the egg is on the socket right now
	// why the container is expected to go away, and until when the guess
	// holds: a restart the node asked for, or a crash the egg reported on
	// its way out
	expect      string
	expectUntil time.Time
	crashedAt   time.Time
	crashCode   int
}

// phaseView is the immutable answer a lifecycle callback carries back out
// of the lock, so the socket emits its event against the exact container
// facts it transitioned, never a newer run's.
type phaseView struct {
	container Container
	phase     Phase
	connected bool
	state     proto.ServerState
	egg       proto.Hello
}

// Notice is a fact one module publishes for others (alerts, crashes,
// metrics) without knowing who listens.
type Notice struct {
	Kind      string
	Container string // empty for node-wide facts
	Server    string // the name players see, when the egg has reported one
	Fields    map[string]any
	Time      time.Time
}

// Notice kinds. Every publisher uses one of these, so a listener (and the
// alerts wizard) can enumerate them.
const (
	NoticeServerStart     = "server.start"     // container up
	NoticeServerStop      = "server.stop"      // container gone
	NoticeCrash           = "crash"            // exit_code, map, players
	NoticeCS2Update       = "cs2.update"       // from, to
	NoticePushFailed      = "push.failed"      // err
	NoticeRestartDeferred = "restart.deferred" // until, reason
	NoticeGuardBlock      = "guard.block"      // ip, minutes, rule, why
	NoticeNodeUpdate      = "node.update"      // from, to
	NoticeBackupDone      = "backup.done"      // path, bytes
	NoticeBackupFailed    = "backup.failed"    // err
	NoticeCleanupDone     = "cleanup.done"     // files, bytes
	NoticeMaintenanceDone = "maintenance.done" // bytes
	NoticeDiskLow         = "disk.low"         // free_percent
	NoticeRebootRequired  = "reboot.required"
)

// NoticeKinds lists every kind with its one-line meaning, in display order.
var NoticeKinds = []struct{ Kind, Desc string }{
	{NoticeCrash, "a server crashed (exit code, map, players)"},
	{NoticeCS2Update, "the central CS2 install moved to a new build"},
	{NoticePushFailed, "a VPK push into a server volume failed"},
	{NoticeRestartDeferred, "a post-update restart waits for the window or an empty server"},
	{NoticeGuardBlock, "the host guard dropped an address"},
	{NoticeNodeUpdate, "cs2node updated itself"},
	{NoticeBackupDone, "a backup finished"},
	{NoticeBackupFailed, "a backup failed"},
	{NoticeCleanupDone, "a cleanup pass removed files from a volume"},
	{NoticeMaintenanceDone, "a maintenance pass freed host disk (images, build cache, journal)"},
	{NoticeDiskLow, "free disk on / dropped below the maintenance threshold"},
	{NoticeRebootRequired, "an upgrade is waiting for a reboot"},
	{NoticeServerStart, "a server container came up"},
	{NoticeServerStop, "a server container went away"},
}

// Notify publishes a notice to every OnNotify listener. Each listener gets
// notices in order on its own goroutine; a listener 256 behind drops them
// rather than blocking the publisher.
//
// The server label is resolved against the container's CURRENT run only:
// the name the live connection reported wins, then the name remembered for
// this same container. A container that no longer exists resolves to no
// name rather than borrowing one, so a notice about a fresh container can
// never be labelled with a deleted predecessor's data.
func (c *Core) Notify(kind, container string, fields map[string]any) {
	n := Notice{Kind: kind, Container: container, Fields: fields, Time: time.Now()}
	c.mu.Lock()
	if e, ok := c.containers[container]; ok {
		n.Server = e.state.Name
		if n.Server == "" {
			n.Server = c.names[container] // what it was called last time it ran
		}
	}
	c.mu.Unlock()
	c.notify(n)
}

func (e *entry) view() phaseView {
	return phaseView{
		container: e.c, phase: e.phase, connected: e.connected,
		state: e.state, egg: e.egg,
	}
}

// onHello is a new egg connection's first word. It starts a clean
// connection state: the previous connection's map, players and name are
// dropped, and nothing from an earlier generation can touch a newer entry.
// It returns the view the socket emits EggConnected from, or false when the
// generation is stale (the container already restarted or went away).
func (c *Core) onHello(container string, gen, connID int, h proto.Hello) (phaseView, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.containers[container]
	if !ok || e.gen != gen {
		return phaseView{}, false
	}
	e.connID = connID
	e.egg = h
	e.connected = true
	e.phase = PhaseConnected
	e.state = proto.ServerState{} // wait for this connection's own report
	return e.view(), true
}

// onDisconnect marks the egg gone and clears everything only this
// connection was allowed to own. A newer connection replacing this one is
// left untouched; an earlier generation cannot clear the new run's state.
func (c *Core) onDisconnect(container string, gen, connID int) (phaseView, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.containers[container]
	if !ok || e.gen != gen || e.connID != connID {
		return phaseView{}, false
	}
	e.connected = false
	e.phase = PhaseStarting
	e.egg = proto.Hello{}
	e.state = proto.ServerState{}
	return e.view(), true
}

// onCrash records that the live egg reported a crash on its way out, so the
// stop notice a moment later can say so. Called with the lock held.
func (c *Core) onCrashLocked(container string, gen int, exit int) {
	if e, ok := c.containers[container]; ok && e.gen == gen {
		e.crashedAt, e.crashCode = time.Now(), exit
	}
}

// notify fans one ready-made notice out to the listeners.
func (c *Core) notify(n Notice) {
	c.mu.Lock()
	chans := slices.Clone(c.notifiers)
	c.mu.Unlock()
	for _, ch := range chans {
		select {
		case ch <- n:
		default:
			c.log.Warn("notice listener too slow, notice dropped", "kind", n.Kind, "container", n.Container)
		}
	}
}

// OnNotify registers a listener for every notice.
func (c *Core) OnNotify(fn func(Notice)) {
	ch := make(chan Notice, 256)
	c.mu.Lock()
	c.notifiers = append(c.notifiers, ch)
	c.mu.Unlock()
	go func() {
		for n := range ch {
			fn(n)
		}
	}()
}

// State is the last server.state the CURRENT egg connection reported;
// reported is false until one arrived on this connection (an old image
// never sends any, and a reconnect starts reported=false again).
func (c *Core) State(container string) (st proto.ServerState, reported bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.remote != nil {
		for _, cs := range c.remote.Containers {
			if cs.Name == container {
				return proto.ServerState{Map: cs.Map, Players: cs.Players, Up: cs.Up}, cs.Reported
			}
		}
		return proto.ServerState{}, false
	}
	e, ok := c.containers[container]
	if !ok {
		return proto.ServerState{}, false
	}
	return e.state, e.phase == PhaseReported
}

// Exec types one command into the container's server console.
func (c *Core) Exec(container, cmd string) error {
	return c.Send(container, &proto.ConsoleExec{Cmd: cmd})
}

// New builds a core over docker with the node config.
func New(docker Docker, cfg nodeconfig.Config, modules []string, log *slog.Logger) *Core {
	return &Core{
		docker: docker, cfg: cfg, log: log, modules: modules,
		containers: map[string]*entry{}, subs: map[int]chan Event{}, handlers: map[proto.Type][]Handler{},
	}
}

// Disable stops advertising a module to eggs (it failed to start).
func (c *Core) Disable(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.modules = slices.DeleteFunc(slices.Clone(c.modules), func(m string) bool { return m == name })
}

// Config decodes a module's section of the node config into v.
func (c *Core) Config(section string, v any) error {
	_, err := c.cfg.Section(section, v)
	return err
}

// ConfigNow re-reads the config file before decoding the section, so a
// setting a CLI command changed takes effect without a daemon restart.
// Falls back to the loaded config when the path is unknown (tests).
func (c *Core) ConfigNow(section string, v any) error {
	if c.ConfigPath == "" {
		return c.Config(section, v)
	}
	cfg, err := nodeconfig.Load(c.ConfigPath)
	if err != nil {
		return err
	}
	_, err = cfg.Section(section, v)
	return err
}

// Containers is a snapshot of the running matching containers.
func (c *Core) Containers() []Container {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Container, 0, len(c.containers))
	for _, e := range c.containers {
		out = append(out, e.c)
	}
	return out
}

// Subscribe returns a channel of lifecycle events and a cancel function.
// Slow subscribers drop events: the channel is buffered, never blocking.
func (c *Core) Subscribe() (<-chan Event, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextSub
	c.nextSub++
	ch := make(chan Event, 64)
	c.subs[id] = ch
	return ch, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if _, ok := c.subs[id]; ok {
			delete(c.subs, id)
			close(ch)
		}
	}
}

// Handle registers fn for messages of type t from any egg.
func (c *Core) Handle(t proto.Type, fn Handler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers[t] = append(c.handlers[t], fn)
}

// Send delivers msg to the container's egg.
func (c *Core) Send(container string, msg proto.Message) error {
	c.mu.Lock()
	e, ok := c.containers[container]
	sock := e.sock
	connected := ok && e.connected
	c.mu.Unlock()
	if !ok || sock == nil || !connected {
		return ErrNotConnected
	}
	return sock.send(msg)
}

// Connected reports whether the container's egg is on the socket right now.
// A passive core answers from the daemon's snapshot.
func (c *Core) Connected(container string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.remote != nil {
		for _, cs := range c.remote.Containers {
			if cs.Name == container {
				return cs.Connected
			}
		}
		return false
	}
	e, ok := c.containers[container]
	return ok && e.connected
}

func (c *Core) emit(ev Event) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	for _, ch := range c.subs {
		select {
		case ch <- ev:
		default:
			c.log.Warn("subscriber too slow, event dropped", "event", ev.Kind.String(), "container", ev.Container.Name)
		}
	}
	c.mu.Unlock()
}

// dispatch is one message from a live, fenced egg connection. All state
// mutation goes through the generation-aware callbacks; user handlers run
// outside the lock.
func (c *Core) dispatch(container string, gen, connID int, msg proto.Message) {
	c.mu.Lock()
	if cr, ok := msg.(*proto.Crash); ok {
		c.onCrashLocked(container, gen, cr.ExitCode)
	}
	if st, ok := msg.(*proto.ServerState); ok {
		clean := *st // the egg's word, but the container can fake it
		clean.Map = Clean(clean.Map, 64)
		clean.Name = Clean(clean.Name, 64)
		clean.Players = max(0, min(clean.Players, 128))
		c.onStateLocked(container, gen, connID, clean)
	}
	hs := append([]Handler(nil), c.handlers[msg.Type()]...)
	c.mu.Unlock()
	if cr, ok := msg.(*proto.Crash); ok {
		c.Notify(NoticeCrash, container, map[string]any{"exit_code": cr.ExitCode, "map": cr.Map, "players": cr.Players})
	}
	for _, h := range hs {
		h(container, msg)
	}
}

// onStateLocked is the locked inner half of dispatch, so cleaning and the
// phase transition happen atomically with the surrounding crash bookkeeping.
func (c *Core) onStateLocked(container string, gen, connID int, st proto.ServerState) {
	e, ok := c.containers[container]
	if !ok || e.gen != gen || e.connID != connID {
		return
	}
	e.connected = true
	e.phase = PhaseReported
	e.state = st
	c.remember(container, st.Name)
}

// Run follows docker until ctx ends: reconcile on every (re)connect, then
// the event stream; a dropped stream reconnects after 5 s.
func (c *Core) Run(ctx context.Context) error {
	defer c.closeAll()
	for {
		if err := c.reconcile(ctx); err != nil {
			c.log.Warn("docker not reachable, retrying", "err", err)
			if !sleep(ctx, 5*time.Second) {
				return ctx.Err()
			}
			continue
		}
		events, errc := c.docker.Events(ctx, c.cfg.Images)
	stream:
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case ev, ok := <-events:
				if !ok {
					break stream
				}
				c.handle(ev)
			case err := <-errc:
				c.log.Warn("docker event stream ended, reconnecting in 5s", "err", err)
				break stream
			}
		}
		if !sleep(ctx, 5*time.Second) {
			return ctx.Err()
		}
	}
}

// reconcile syncs the registry with what is running right now. Every
// running container gets a Start event, so modules must treat Start as
// idempotent.
func (c *Core) reconcile(ctx context.Context) error {
	running, err := c.docker.Running(ctx, c.cfg.Images)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, cont := range running {
		seen[cont.Name] = true
		c.handle(Event{Kind: Start, Container: cont})
	}
	c.mu.Lock()
	var gone []Container
	for name, e := range c.containers {
		if !seen[name] {
			gone = append(gone, e.c)
		}
	}
	c.mu.Unlock()
	for _, cont := range gone {
		c.handle(Event{Kind: Die, Container: cont})
	}
	c.mu.Lock()
	c.synced = true
	c.mu.Unlock()
	return nil
}

// handle advances one container along the lifecycle axis. Start is
// idempotent: a reconcile over an already-running container refreshes its
// facts but never bumps the generation, reopens the socket or re-fires
// server.start. Die keeps the remembered name (the same container may come
// straight back); Destroy forgets everything and frees the socket.
func (c *Core) handle(ev Event) {
	switch ev.Kind {
	case Start:
		c.handleStart(ev.Container)
	case Die:
		c.handleFinish(ev, false)
	case Destroy:
		c.handleFinish(ev, true)
	}
}

// handleStart registers a running container or refreshes an existing one.
func (c *Core) handleStart(cont Container) {
	c.mu.Lock()
	e, known := c.containers[cont.Name]
	if !known {
		c.nextGen++
		e = &entry{c: cont, gen: c.nextGen, phase: PhaseStarting}
		c.containers[cont.Name] = e
	} else {
		e.c = cont // same run: pick up new ports/pid from a re-inspect
	}
	gen := e.gen
	needSock := e.sock == nil && cont.Volume != "" && !c.Passive
	synced := c.synced
	c.mu.Unlock()
	// opening a volume socket is a dozen filesystem calls plus a listen,
	// and this lock answers Containers, Send and State for every module: a
	// reconcile over twenty containers must not hold it across all of that
	if needSock {
		sock := c.openSocket(cont, gen)
		c.mu.Lock()
		if cur, ok := c.containers[cont.Name]; ok && cur.gen == gen {
			if cur.sock == nil {
				cur.sock = sock
			} else if sock != nil {
				sock.close() // someone got there first
			}
		} else if sock != nil {
			sock.close() // the container already left or restarted
		}
		c.mu.Unlock()
	}
	if !known {
		c.log.Info("container up", "container", cont.Name, "ports", cont.Ports)
	}
	// only a genuine post-reconcile start is a "server up"; containers the
	// daemon found already running, and repeated reconcile Starts, are not
	if !known && synced {
		c.Notify(NoticeServerStart, cont.Name, map[string]any{"image": cont.Image, "ports": cont.Ports})
	}
	c.emit(Event{Kind: Start, Container: cont})
}

// handleFinish removes a container. destroy=true means the container was
// deleted, so its remembered name is dropped too: it must never label a
// later, different container. On a plain Die the name survives for a
// same-name restart. The socket is closed exactly once and every listener
// goroutine is fenced out by the generation.
//
// Docker always sends Die then Destroy for a removed container, so Destroy
// normally lands after the live entry is already gone: it is still emitted
// (subscribers observe the removal) and still forgets the name, and is
// idempotent if the entry somehow remained.
func (c *Core) handleFinish(ev Event, destroy bool) {
	c.mu.Lock()
	e, known := c.containers[ev.Container.Name]
	if known {
		delete(c.containers, ev.Container.Name)
	}
	var reason, server string
	var cont Container
	if known {
		cont = e.c
		reason = e.stopReason(ev.ExitCode, time.Now())
		server = e.state.Name // the entry is gone by the time we notify
		if server == "" {
			server = c.names[ev.Container.Name] // what the last run called it
		}
	}
	if destroy {
		// every Destroy forgets the name, known entry or not
		delete(c.names, ev.Container.Name)
	}
	c.mu.Unlock()

	if !known {
		if destroy {
			// no live entry (Die already processed it): still let subscribers
			// see the removal so they can drop any lingering per-container state
			c.emit(Event{Kind: Destroy, Container: ev.Container})
		}
		return
	}
	if e.sock != nil {
		e.sock.close()
	}
	c.log.Info("container gone", "container", ev.Container.Name, "reason", reason, "exit", ev.ExitCode, "destroyed", destroy)
	if !destroy {
		c.notify(Notice{Kind: NoticeServerStop, Container: ev.Container.Name, Server: server, Time: time.Now(),
			Fields: map[string]any{"reason": reason, "exit_code": ev.ExitCode}})
	}
	c.emit(Event{Kind: ev.Kind, Container: cont})
}

func (c *Core) closeAll() {
	c.mu.Lock()
	c.closed = true
	socks := make([]*sockServer, 0, len(c.containers))
	for _, e := range c.containers {
		if e.sock != nil {
			socks = append(socks, e.sock)
		}
	}
	subs := c.subs
	c.subs = map[int]chan Event{}
	c.containers = map[string]*entry{}
	c.mu.Unlock()
	for _, s := range socks {
		s.close()
	}
	for _, ch := range subs {
		close(ch)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// clean makes text from a container safe to print in a root operator's
// terminal and bounds its length.
//
// Clean strips control bytes from egg-reported text and truncates by rune
// so a multi-byte character is never cut in half. A server name is whatever
// the container says it is, and it is printed by `cs2node status` and
// `cs2node top`: an escape sequence there can restyle the terminal, hide
// lines, or draw a convincing fake of another server's row.
func Clean(s string, max int) string {
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			continue
		}
		if n == max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// Stop reasons, as named in a server.stop notice.
const (
	StopCrash    = "crash"   // the egg reported one, or the exit says so
	StopRestart  = "restart" // the node asked for it
	StopStopped  = "stopped" // a clean shutdown
	StopKilled   = "killed"  // SIGKILL: out of memory, or a forced stop
	StopUnknown  = "unknown" // docker did not say and nothing else knows
	restartGuess = 5 * time.Minute
	crashGuess   = 60 * time.Second
)

// ExpectStop tells the core why a container is about to go away, so the
// stop notice can say "restart" rather than guessing from an exit code.
// The claim expires on its own: a restart that never happens must not
// relabel a crash an hour later.
func (c *Core) ExpectStop(container, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.containers[container]; ok {
		e.expect, e.expectUntil = why, time.Now().Add(restartGuess)
	}
}

// stopReason names why the container went away, best evidence first: what
// the node itself asked for, then what the egg reported on its way out,
// then what the exit code implies.
func (e *entry) stopReason(exit int, now time.Time) string {
	switch {
	case e.expect != "" && now.Before(e.expectUntil):
		return e.expect
	case !e.crashedAt.IsZero() && now.Sub(e.crashedAt) < crashGuess:
		return StopCrash
	case exit == 137:
		return StopKilled
	case e.phase == PhaseReported:
		// CS2 exits on a segfault on EVERY clean stop, so the exit code
		// says nothing here. The egg can tell the two apart, because it
		// knows whether it asked the server to quit, and it sends a crash
		// report when it did not. It sent none, so this was a stop.
		return StopStopped
	}
	return StopReasonFor(exit)
}

// StopReasonFor is what the exit code alone implies, for a container whose
// egg never reported: an old image, or one that died before it connected.
func StopReasonFor(exit int) string {
	switch {
	case exit == 0, exit == 143, exit == 15:
		return StopStopped
	case exit == 137:
		return StopKilled
	case exit < 0:
		return StopUnknown
	case exit > 128:
		return StopCrash
	}
	return StopCrash
}

// maxNames bounds the remembered names. A node runs a few dozen servers;
// this is only here so a long-lived daemon on a busy panel cannot grow the
// map forever as servers are created and deleted.
const maxNames = 512

// remember keeps a server's name for the next time it starts. Call with the
// lock held.
func (c *Core) remember(container, name string) {
	if name == "" || container == "" {
		return
	}
	if c.names == nil {
		c.names = map[string]string{}
	}
	if _, known := c.names[container]; !known && len(c.names) >= maxNames {
		for k := range c.names { // drop an arbitrary one: any is as good
			delete(c.names, k)
			break
		}
	}
	c.names[container] = name
}
