package connection

import (
	"errors"
	"sync/atomic"
	"testing"

	switchstate "mosona-manager/internal/connect/switch"
)

func resetSwitchState(t *testing.T) {
	t.Helper()
	// Exercise the public surface to leave a clean slate.
	switchstate.FinishSwitch(91)
	t.Cleanup(func() { switchstate.FinishSwitch(91) })
}

func TestMainSetGenerationAdmitsNewGenerationAndEvictsOld(t *testing.T) {
	resetMainConnections(t)
	resetSwitchState(t)
	if err := switchstate.BeginSwitch(91, 3); err != nil {
		t.Fatal(err)
	}

	// An old-generation Agent must not be allowed to register.
	var oldCloses atomic.Int32
	oldConn := testManagedConn(&oldCloses)
	_ = oldConn
	if _, err := MainSetGeneration(91, 2, nil); !errors.Is(err, switchstate.ErrGenerationSuperseded) {
		t.Fatalf("old generation MainSetGeneration() = %v, want ErrGenerationSuperseded", err)
	}
	if _, ok := MainGet(91); ok {
		t.Fatal("rejected connection was registered anyway")
	}

	// The new generation registers and completes the switch.
	var newCloses atomic.Int32
	newManaged := testManagedConn(&newCloses)
	newManaged.serverID = 91
	newManaged.generation = 3
	registered, err := MainSetGeneration(91, 3, nil)
	if err != nil {
		t.Fatalf("new generation MainSetGeneration() = %v", err)
	}
	if registered.Generation() != 3 {
		t.Fatalf("generation = %d, want 3", registered.Generation())
	}
	if switchstate.IsSwitching(91) {
		t.Fatal("new Agent registration did not complete the switch")
	}
	if got, ok := MainGet(91); !ok || got != registered {
		t.Fatal("new connection not retrievable")
	}
	MainRemove(91, registered)
}

func TestMainSetGenerationWithoutSwitchRegistersAnyGeneration(t *testing.T) {
	resetMainConnections(t)
	resetSwitchState(t)
	var closes atomic.Int32
	managed, err := MainSetGeneration(91, 1, nil)
	if err != nil {
		t.Fatalf("MainSetGeneration without switch = %v", err)
	}
	if got, ok := MainGet(91); !ok || got != managed {
		t.Fatal("connection not registered")
	}
	MainRemove(91, managed)
	if closes.Load() != 0 {
		t.Fatalf("unexpected close calls = %d", closes.Load())
	}
}

func TestMainCloseEvictsTerminalSessions(t *testing.T) {
	resetMainConnections(t)
	const sessionID = "evicted-on-main-close"
	done, remove := UserSet(sessionID, 91, nil)
	t.Cleanup(remove)

	MainClose(91)

	select {
	case <-done:
	default:
		t.Fatal("MainClose did not evict the pending terminal session")
	}
	if _, _, ok := UserTake(sessionID, 91); ok {
		t.Fatal("evicted session remained claimable")
	}
}

func TestCloseServerSessionsOnlyAffectsTargetServer(t *testing.T) {
	targetDone, targetRemove := UserSet("target-session", 91, nil)
	t.Cleanup(targetRemove)
	otherDone, otherRemove := UserSet("other-session", 42, nil)
	t.Cleanup(otherRemove)

	if evicted := CloseServerSessions(91); evicted != 1 {
		t.Fatalf("evicted = %d, want 1", evicted)
	}
	select {
	case <-targetDone:
	default:
		t.Fatal("target session was not evicted")
	}
	select {
	case <-otherDone:
		t.Fatal("session of another server was evicted")
	default:
	}
}

func TestMainCloseAlsoClosesActiveTerminals(t *testing.T) {
	resetMainConnections(t)
	var relayClosed atomic.Bool
	_, untrack := TrackActiveTerminal(91, func() { relayClosed.Store(true) })
	t.Cleanup(untrack)

	MainClose(91)

	if !relayClosed.Load() {
		t.Fatal("MainClose did not close the established terminal relay")
	}
	if n := CloseServerActiveTerminals(91); n != 0 {
		t.Fatalf("relay remained tracked after MainClose: %d", n)
	}
}

func TestCloseServerActiveTerminalsIsScopedToServer(t *testing.T) {
	var target, other atomic.Bool
	_, removeTarget := TrackActiveTerminal(91, func() { target.Store(true) })
	_, removeOther := TrackActiveTerminal(42, func() { other.Store(true) })
	t.Cleanup(func() {
		removeTarget()
		removeOther()
	})

	if n := CloseServerActiveTerminals(91); n != 1 {
		t.Fatalf("evicted = %d, want 1", n)
	}
	if !target.Load() {
		t.Fatal("target relay was not closed")
	}
	if other.Load() {
		t.Fatal("relay of another server was closed")
	}
}
