package conn

import (
	"sync"
	"testing"
)

func TestMultipleInboundStoppersAllRun(t *testing.T) {
	setupReconcileTest(t)

	var mu sync.Mutex
	calls := make([]int64, 0)
	RegisterInboundStopper(func(serverID int64) {
		mu.Lock()
		calls = append(calls, serverID)
		mu.Unlock()
	})
	RegisterInboundStopper(func(serverID int64) {
		mu.Lock()
		calls = append(calls, serverID+1000)
		mu.Unlock()
	})

	stopInboundServer(55)

	mu.Lock()
	defer mu.Unlock()
	if len(calls) < 2 {
		t.Fatalf("stoppers invoked %d times, want at least 2: %v", len(calls), calls)
	}
	foundFirst, foundSecond := false, false
	for _, v := range calls {
		if v == 55 {
			foundFirst = true
		}
		if v == 1055 {
			foundSecond = true
		}
	}
	if !foundFirst || !foundSecond {
		t.Fatalf("both registered stoppers must run, got %v", calls)
	}
}
