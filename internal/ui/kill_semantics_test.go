package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"freud/internal/db"
	"freud/internal/engine"
	"freud/internal/workflow"
)

// strictKillRunner accepts only one live run ID and reports ErrRunNotActive for every other
// ID, mirroring the engine contract. It records every attempted ID so tests can prove a
// rejected kill never fell through to a different run.
type strictKillRunner struct {
	store  *db.Store
	liveID string
	mu     sync.Mutex
	calls  []string
}

func (m *strictKillRunner) StartAsync(_ context.Context, _ *workflow.Workflow) (string, <-chan error, error) {
	ch := make(chan error, 1)
	close(ch)
	return "unused", ch, nil
}

func (m *strictKillRunner) Kill(runID string) error {
	m.mu.Lock()
	m.calls = append(m.calls, runID)
	m.mu.Unlock()
	if runID != m.liveID {
		return engine.ErrRunNotActive
	}
	return m.store.FinishRun(context.Background(), runID, db.StatusKilled)
}

func (m *strictKillRunner) attempted() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	copy(out, m.calls)
	return out
}

func TestKillInactiveRunReturnsConflictAndDoesNotTouchOtherRuns(t *testing.T) {
	tmp := t.TempDir()
	flowsDir := filepath.Join(tmp, "flows")
	if err := os.MkdirAll(flowsDir, 0o755); err != nil {
		t.Fatalf("mkdir flows: %v", err)
	}
	store, err := db.Open(filepath.Join(tmp, "kill-semantics.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	// Two runs share the same workflow name; only one is active.
	if err := store.CreateRunFull(ctx, "finished-run", "same-flow", "", "", "", "admin"); err != nil {
		t.Fatalf("create finished run: %v", err)
	}
	if err := store.FinishRun(ctx, "finished-run", db.StatusSuccess); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	if err := store.CreateRunFull(ctx, "other-copy", "same-flow", "", "", "", "admin"); err != nil {
		t.Fatalf("create other run: %v", err)
	}
	if err := store.CreateRunFull(ctx, "live-run", "same-flow", "", "", "", "admin"); err != nil {
		t.Fatalf("create live run: %v", err)
	}

	kr := &strictKillRunner{store: store, liveID: "live-run"}
	srv, err := NewServer(store, Config{FlowsDir: flowsDir, Runner: kr})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// A finished run must yield a clear 409 "not active" error and never reach another run.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/executions/finished-run/kill", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for finished run, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "is not an active run") {
		t.Fatalf("expected explicit not-active message, got %s", rec.Body.String())
	}
	for _, id := range kr.attempted() {
		if id != "finished-run" {
			t.Fatalf("kill request for finished-run touched %q instead", id)
		}
	}

	// Neither same-named sibling may have been altered by the rejected kill.
	for _, id := range []string{"other-copy", "live-run"} {
		rec2, getErr := store.GetRun(ctx, id)
		if getErr != nil {
			t.Fatalf("get %s: %v", id, getErr)
		}
		if rec2.Status == db.StatusKilled {
			t.Fatalf("run %s was killed by a request targeting finished-run", id)
		}
	}

	// A non-existent run is a 404, not a conflict.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/executions/never-existed/kill", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown run, got %d: %s", rec.Code, rec.Body.String())
	}

	// The genuinely live run still terminates cleanly and reports its persisted status.
	req = httptest.NewRequest(http.MethodPost, "/api/v1/executions/live-run/kill", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status": "KILLED"`) {
		t.Fatalf("expected 200 KILLED for live run, got %d: %s", rec.Code, rec.Body.String())
	}
}
