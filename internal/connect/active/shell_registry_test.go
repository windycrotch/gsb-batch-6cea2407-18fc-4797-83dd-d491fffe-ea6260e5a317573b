package active

import (
	"sync/atomic"
	"testing"
)

func TestTrackAndStopServerShells(t *testing.T) {
	var closedA, closedB, closedOther atomic.Int32
	_, removeA := TrackShell(91, func() { closedA.Add(1) })
	_, removeB := TrackShell(91, func() { closedB.Add(1) })
	_, removeOther := TrackShell(42, func() { closedOther.Add(1) })
	t.Cleanup(func() {
		removeA()
		removeB()
		removeOther()
	})

	if n := StopServerShells(91); n != 2 {
		t.Fatalf("StopServerShells(91) = %d, want 2", n)
	}
	if closedA.Load() != 1 || closedB.Load() != 1 {
		t.Fatalf("target shells closed = A:%d B:%d, want 1 each", closedA.Load(), closedB.Load())
	}
	if closedOther.Load() != 0 {
		t.Fatal("shell of another server was closed")
	}
	// Already evicted shells are not closed a second time.
	if n := StopServerShells(91); n != 0 {
		t.Fatalf("second StopServerShells = %d, want 0", n)
	}
	if closedA.Load() != 1 {
		t.Fatal("shell cleanup ran twice")
	}
}

func TestUntrackShellRemovesWithoutClosing(t *testing.T) {
	var closed atomic.Int32
	_, remove := TrackShell(91, func() { closed.Add(1) })
	remove()
	if n := StopServerShells(91); n != 0 {
		t.Fatalf("removed shell was still tracked: %d", n)
	}
	if closed.Load() != 0 {
		t.Fatal("removing a shell should not close it")
	}
}

func TestRegisterShellStopperHook(t *testing.T) {
	var stoppedFor atomic.Int64
	shellMu.Lock()
	old := shellStopper
	shellMu.Unlock()
	t.Cleanup(func() {
		shellMu.Lock()
		shellStopper = old
		shellMu.Unlock()
	})
	RegisterShellStopper(func(serverID int64) { stoppedFor.Store(serverID) })
	stopShellsViaHook(77)
	if stoppedFor.Load() != 77 {
		t.Fatalf("hook received server %d, want 77", stoppedFor.Load())
	}
}
