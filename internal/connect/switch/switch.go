// Package switch implements the observable credential switch used by Agent
// reinstalls. A switch is the single coordination point between the reinstall
// HTTP handler, inbound Agent main connections, and terminal sessions.
//
// Invariants:
//   - At most one switch per server is active at a time. A second reinstall
//     while one is pending fails with ErrSwitchInProgress instead of silently
//     replacing it, so the credentials returned to the caller always match the
//     switch that actually took effect.
//   - BeginSwitch only runs after the database transaction has committed, so a
//     failed reinstall never disturbs running connections or sessions.
//   - Every connection or session opened under an older generation is evicted
//     and cannot re-register until the new generation is observed.
//   - A switch completes as soon as a new-generation Agent main connection
//     registers, or when the timeout window elapses, so a server whose Agent
//     never comes back stays retryable instead of permanently locked.
package switchstate

import (
	"errors"
	"sync"
	"time"
)

var (
	// ErrSwitchInProgress means a credential switch for this server has not
	// been finished yet; the caller must surface this as a conflict.
	ErrSwitchInProgress = errors.New("agent credential switch already in progress")
	// ErrGenerationSuperseded means the connection or session was created for
	// an older credential generation and must not register on the new one.
	ErrGenerationSuperseded = errors.New("agent credential generation superseded")
)

// DefaultSwitchTimeout bounds how long a switch keeps terminals gated even if
// the new Agent never connects. After it elapses the gate opens; old
// generations remain rejected because their database records no longer exist.
const DefaultSwitchTimeout = 2 * time.Minute

type serverSwitch struct {
	generation int64
	active     map[uint64]struct{}
	timer      switchTimer
}

// switchTimer is the timer surface used by a switch, modeled on *time.Timer.
type switchTimer interface {
	Stop() bool
}

var (
	mu       sync.Mutex
	switches = make(map[int64]*serverSwitch)
	// afterFunc is indirected so tests can drive the timeout deterministically.
	afterFunc = func(d time.Duration, fn func()) switchTimer {
		return time.AfterFunc(d, fn)
	}
	// opMu guards opLocks. Each server's reinstall holds its own operation
	// lock for the whole validate-transact-switch sequence so a concurrent
	// reinstall observes the active switch before touching the database.
	opMu    sync.Mutex
	opLocks = make(map[int64]*sync.Mutex)
)

// LockOperation serializes reinstall operations for one server within this Hub
// process. It returns the unlock function. Holding it makes the pre-transaction
// IsSwitching check authoritative: the loser of a concurrent reinstall is
// rejected with a conflict without modifying any database row, so the
// credentials that take effect are always the ones the winner returned.
func LockOperation(serverID int64) func() {
	opMu.Lock()
	lock, ok := opLocks[serverID]
	if !ok {
		lock = &sync.Mutex{}
		opLocks[serverID] = lock
	}
	opMu.Unlock()
	lock.Lock()
	return func() {
		lock.Unlock()
		// Drop an idle entry so the map stays bounded by live servers rather
		// than every server ever reinstalled. Recreate on next use.
		opMu.Lock()
		if current, ok := opLocks[serverID]; ok && current == lock && lock.TryLock() {
			delete(opLocks, serverID)
			lock.Unlock()
		}
		opMu.Unlock()
	}
}

// BeginSwitch marks a credential switch in progress for serverID at the
// committed generation. The generation is owned by the database (incremented
// inside the reinstall transaction), so it survives process restarts; this
// in-memory gate only coordinates live connections. It fails with
// ErrSwitchInProgress while another switch is active.
func BeginSwitch(serverID int64, generation int64) error {
	mu.Lock()
	defer mu.Unlock()
	if _, exists := switches[serverID]; exists {
		return ErrSwitchInProgress
	}
	sw := &serverSwitch{
		generation: generation,
		active:     make(map[uint64]struct{}),
	}
	sw.timer = afterFunc(DefaultSwitchTimeout, func() { FinishSwitch(serverID) })
	switches[serverID] = sw
	return nil
}

// FinishSwitch releases the gate for the given server. Connections carrying
// the switch generation may register again afterwards. Calling it without an
// active switch is a no-op, so cleanup paths stay idempotent.
func FinishSwitch(serverID int64) {
	mu.Lock()
	sw, exists := switches[serverID]
	if exists {
		delete(switches, serverID)
	}
	mu.Unlock()
	if exists && sw.timer != nil {
		sw.timer.Stop()
	}
}

// IsSwitching reports whether a switch is currently in progress.
func IsSwitching(serverID int64) bool {
	mu.Lock()
	defer mu.Unlock()
	_, exists := switches[serverID]
	return exists
}

// CompleteSwitch marks the switch finished because the new Agent has proven
// the new credentials work (a successful authenticated connection). It is
// idempotent and a no-op without an active switch, so callers may invoke it on
// every successful handshake unconditionally.
func CompleteSwitch(serverID int64) {
	FinishSwitch(serverID)
}

// RegisterConnection admits an inbound Agent main connection that
// authenticated against generation. While a switch is active, only
// connections of the switch's own (new) generation are admitted; older
// generations receive ErrGenerationSuperseded so a stale Agent cannot
// re-establish itself after being evicted. A successfully registered
// new-generation connection completes the switch, reopening terminals.
func RegisterConnection(serverID int64, generation int64, id uint64) error {
	mu.Lock()
	sw, exists := switches[serverID]
	if !exists {
		mu.Unlock()
		return nil
	}
	if generation != sw.generation {
		mu.Unlock()
		return ErrGenerationSuperseded
	}
	sw.active[id] = struct{}{}
	if sw.timer != nil {
		sw.timer.Stop()
	}
	delete(switches, serverID)
	mu.Unlock()
	return nil
}

// UnregisterConnection removes a connection from the active switch. It is
// safe to call for connections that were never admitted.
func UnregisterConnection(serverID int64, id uint64) {
	mu.Lock()
	defer mu.Unlock()
	if sw, exists := switches[serverID]; exists {
		delete(sw.active, id)
	}
}

// AdmitTerminal gates an Agent-side terminal websocket during a switch. It
// fails while a switch is in progress (the new Agent is not fully registered
// yet) and for any terminal dial carrying an old credential generation.
// Terminal dials are not counted as switch participants, so they never keep
// a switch from completing.
func AdmitTerminal(serverID int64, generation int64) error {
	mu.Lock()
	defer mu.Unlock()
	sw, exists := switches[serverID]
	if !exists {
		return nil
	}
	if generation != sw.generation {
		return ErrGenerationSuperseded
	}
	return ErrSwitchInProgress
}

// ActiveConnectionCount reports how many new-generation connections are
// registered during an active switch. Zero when no switch is in progress.
func ActiveConnectionCount(serverID int64) int {
	mu.Lock()
	defer mu.Unlock()
	if sw, exists := switches[serverID]; exists {
		return len(sw.active)
	}
	return 0
}

// CurrentGeneration returns the generation of the active switch and whether a
// switch is in progress.
func CurrentGeneration(serverID int64) (int64, bool) {
	mu.Lock()
	defer mu.Unlock()
	return latestGenerationLocked(serverID)
}

// latestGenerationLocked returns the generation of the active switch. Callers
// must hold mu.
func latestGenerationLocked(serverID int64) (int64, bool) {
	sw, exists := switches[serverID]
	if !exists {
		return 0, false
	}
	return sw.generation, true
}

// resetForTesting clears all switch state. Test-only helper.
func resetForTesting() {
	mu.Lock()
	defer mu.Unlock()
	switches = make(map[int64]*serverSwitch)
}
