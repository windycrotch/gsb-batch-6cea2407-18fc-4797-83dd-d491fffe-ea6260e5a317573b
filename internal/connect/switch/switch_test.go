package switchstate

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// manualTimer records Stop calls and lets a test fire the callback on demand.
type manualTimer struct {
	fn      func()
	stopped atomic.Bool
}

func (m *manualTimer) Stop() bool {
	return m.stopped.CompareAndSwap(false, true)
}

func (m *manualTimer) fire() {
	if !m.stopped.Load() {
		m.fn()
	}
}

func resetSwitch(t *testing.T) {
	t.Helper()
	resetForTesting()
	oldAfter := afterFunc
	t.Cleanup(func() {
		afterFunc = oldAfter
		resetForTesting()
	})
}

func useManualTimers() *atomic.Pointer[manualTimer] {
	var current atomic.Pointer[manualTimer]
	afterFunc = func(_ time.Duration, fn func()) switchTimer {
		m := &manualTimer{fn: fn}
		current.Store(m)
		return m
	}
	return &current
}

func TestBeginSwitchRejectsConcurrentSecondSwitch(t *testing.T) {
	resetSwitch(t)
	if err := BeginSwitch(91, 2); err != nil {
		t.Fatalf("BeginSwitch() = %v", err)
	}
	err := BeginSwitch(91, 3)
	if !errors.Is(err, ErrSwitchInProgress) {
		t.Fatalf("second BeginSwitch() = %v, want ErrSwitchInProgress", err)
	}
	if !IsSwitching(91) {
		t.Fatal("switch not reported as in progress")
	}
	gen, ok := CurrentGeneration(91)
	if !ok || gen != 2 {
		t.Fatalf("CurrentGeneration() = (%d, %v), want (2, true)", gen, ok)
	}
}

func TestFinishSwitchAllowsNextSwitch(t *testing.T) {
	resetSwitch(t)
	if err := BeginSwitch(91, 2); err != nil {
		t.Fatal(err)
	}
	FinishSwitch(91)
	if IsSwitching(91) {
		t.Fatal("FinishSwitch did not clear the switch")
	}
	if err := BeginSwitch(91, 3); err != nil {
		t.Fatalf("BeginSwitch after finish = %v", err)
	}
	gen, ok := CurrentGeneration(91)
	if !ok || gen != 3 {
		t.Fatalf("CurrentGeneration() = (%d, %v), want (3, true)", gen, ok)
	}
	// Idempotent: finishing with no active switch must not panic.
	FinishSwitch(91)
	FinishSwitch(91)
}

func TestRegisterConnectionRejectsOldGeneration(t *testing.T) {
	resetSwitch(t)
	if err := BeginSwitch(91, 3); err != nil {
		t.Fatal(err)
	}
	if err := RegisterConnection(91, 2, 1); !errors.Is(err, ErrGenerationSuperseded) {
		t.Fatalf("old generation RegisterConnection() = %v, want ErrGenerationSuperseded", err)
	}
	if got := ActiveConnectionCount(91); got != 0 {
		t.Fatalf("ActiveConnectionCount = %d, want 0 after rejection", got)
	}
}

func TestNewGenerationRegistrationCompletesSwitchAndStopsTimer(t *testing.T) {
	resetSwitch(t)
	timers := useManualTimers()
	if err := BeginSwitch(91, 3); err != nil {
		t.Fatal(err)
	}
	if err := RegisterConnection(91, 3, 7); err != nil {
		t.Fatalf("new generation RegisterConnection() = %v", err)
	}
	// A successful new-generation registration completes the switch so
	// terminals can reopen once the new Agent is online.
	if IsSwitching(91) {
		t.Fatal("switch remained active after new Agent registered")
	}
	if m := timers.Load(); m == nil || !m.stopped.Load() {
		t.Fatal("registration did not stop the switch timeout timer")
	}
}

func TestUnregisterConnectionWithoutActiveSwitchIsSafe(t *testing.T) {
	resetSwitch(t)
	UnregisterConnection(91, 1)
	UnregisterConnection(42, 1)
}

func TestAdmitTerminalDuringSwitch(t *testing.T) {
	resetSwitch(t)
	if err := BeginSwitch(91, 4); err != nil {
		t.Fatal(err)
	}
	// Old-generation Agent terminals are rejected as superseded.
	if err := AdmitTerminal(91, 3); !errors.Is(err, ErrGenerationSuperseded) {
		t.Fatalf("old generation AdmitTerminal() = %v, want ErrGenerationSuperseded", err)
	}
	// Even the new generation cannot open a terminal until the main
	// connection registers and completes the switch.
	if err := AdmitTerminal(91, 4); !errors.Is(err, ErrSwitchInProgress) {
		t.Fatalf("new generation AdmitTerminal() = %v, want ErrSwitchInProgress", err)
	}
	if err := RegisterConnection(91, 4, 1); err != nil {
		t.Fatal(err)
	}
	if err := AdmitTerminal(91, 4); err != nil {
		t.Fatalf("AdmitTerminal after switch completed = %v, want nil", err)
	}
}

func TestAdmitTerminalWithoutSwitchPasses(t *testing.T) {
	resetSwitch(t)
	if err := AdmitTerminal(91, 1); err != nil {
		t.Fatalf("AdmitTerminal without switch = %v", err)
	}
}

func TestCompleteSwitchReopensGateAndIsIdempotent(t *testing.T) {
	resetSwitch(t)
	// No active switch: CompleteSwitch must be a safe no-op.
	CompleteSwitch(91)

	if err := BeginSwitch(91, 8); err != nil {
		t.Fatal(err)
	}
	if !IsSwitching(91) {
		t.Fatal("switch should be active")
	}
	CompleteSwitch(91)
	if IsSwitching(91) {
		t.Fatal("CompleteSwitch did not finish the switch")
	}
	// Repeated completion after the gate is open must not panic or re-lock.
	CompleteSwitch(91)
	CompleteSwitch(91)
	if err := AdmitTerminal(91, 8); err != nil {
		t.Fatalf("terminal still gated after CompleteSwitch: %v", err)
	}
}

func TestConcurrentBeginSwitchSingleWinner(t *testing.T) {
	resetSwitch(t)
	const contenders = 64
	start := make(chan struct{})
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := range contenders {
		wg.Add(1)
		go func(gen int64) {
			defer wg.Done()
			<-start
			if err := BeginSwitch(91, gen); err == nil {
				winners.Add(1)
			}
		}(int64(i + 2))
	}
	close(start)
	wg.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("successful BeginSwitch calls = %d, want 1", got)
	}
}

func TestLockOperationSerializesSameServer(t *testing.T) {
	resetSwitch(t)
	unlockFirst := LockOperation(91)
	acquired := make(chan struct{})
	go func() {
		unlock := LockOperation(91)
		close(acquired)
		unlock()
	}()
	select {
	case <-acquired:
		t.Fatal("second operation lock for the same server was granted concurrently")
	case <-time.After(50 * time.Millisecond):
	}
	unlockFirst()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("second operation lock never granted after release")
	}
}

func TestLockOperationIndependentAcrossServers(t *testing.T) {
	resetSwitch(t)
	unlock91 := LockOperation(91)
	t.Cleanup(unlock91)
	unlock42 := LockOperation(42)
	unlock42()
}

func TestSwitchTimeoutReopensGate(t *testing.T) {
	resetSwitch(t)
	timers := useManualTimers()
	if err := BeginSwitch(91, 5); err != nil {
		t.Fatal(err)
	}
	if !IsSwitching(91) {
		t.Fatal("switch should be active before timeout")
	}
	timers.Load().fire()
	deadline := time.After(time.Second)
	for IsSwitching(91) {
		select {
		case <-deadline:
			t.Fatal("gate did not reopen after the switch window elapsed")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	// After timing out, old generations stay blocked only at the database
	// layer; a fresh switch for a later reinstall remains possible.
	if err := BeginSwitch(91, 6); err != nil {
		t.Fatalf("BeginSwitch after timeout = %v", err)
	}
}
