package database

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests pin down the durable claim/ownership semantics every driver
// must honor, exercised against SQLite (the driver the acceptance suite uses).

func TestClaimFileOnlyOneWinnerUnderConcurrency(t *testing.T) {
	driver := newTestSQLiteDriver(t)

	const month = "2026-08"
	const file = "Empresas0.zip"

	var winners int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ok, err := driver.ClaimFile(month, file, fmt.Sprintf("run-%d", i), "worker")
			if err != nil {
				t.Errorf("ClaimFile erro: %v", err)
				return
			}
			if ok {
				atomic.AddInt32(&winners, 1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := atomic.LoadInt32(&winners); got != 1 {
		t.Fatalf("expected exactly one claim winner, got %d", got)
	}
}

func TestClaimFileRejectsSecondLiveClaim(t *testing.T) {
	driver := newTestSQLiteDriver(t)
	const month, file = "2026-08", "Empresas0.zip"

	ok, err := driver.ClaimFile(month, file, "run-A", "w")
	if err != nil || !ok {
		t.Fatalf("run-A first claim: ok=%v err=%v", ok, err)
	}

	// A different live run must not be able to claim it.
	if ok, err := driver.ClaimFile(month, file, "run-B", "w"); err != nil || ok {
		t.Fatalf("run-B should have been rejected, got ok=%v err=%v", ok, err)
	}

	// Same run re-entering is also a no-op (idempotent).
	if ok, err := driver.ClaimFile(month, file, "run-A", "w"); err != nil || ok {
		t.Fatalf("run-A re-claim should be no-op, got ok=%v err=%v", ok, err)
	}
}

func TestClaimFileAfterSuccessIsNeverReclaimed(t *testing.T) {
	driver := newTestSQLiteDriver(t)
	const month, file = "2026-08", "Empresas0.zip"

	if ok, _ := driver.ClaimFile(month, file, "run-A", "w"); !ok {
		t.Fatal("claim failed")
	}
	if err := driver.MarkFileSuccess(month, file, "run-A"); err != nil {
		t.Fatalf("mark success: %v", err)
	}

	// Even a different run must be refused: the file is terminal SUCCESS.
	if ok, err := driver.ClaimFile(month, file, "run-B", "w"); err != nil || ok {
		t.Fatalf("SUCCESS file must not be re-claimable, got ok=%v err=%v", ok, err)
	}
	if processed, _ := driver.IsFileProcessed(month, file); !processed {
		t.Fatal("SUCCESS file should be IsFileProcessed")
	}
}

func TestMarkFileFailedCountsAsPendingNotProcessed(t *testing.T) {
	driver := newTestSQLiteDriver(t)
	const month, file = "2026-08", "Empresas0.zip"

	if ok, _ := driver.ClaimFile(month, file, "run-A", "w"); !ok {
		t.Fatal("claim failed")
	}
	if err := driver.MarkFileFailed(month, file, "run-A"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	if processed, _ := driver.IsFileProcessed(month, file); processed {
		t.Fatal("FAILED file must not count as processed")
	}
	n, err := driver.CountProcessedFiles(month)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("FAILED file must not be counted as processed, got %d", n)
	}
	// A later run may retry it.
	if ok, err := driver.ClaimFile(month, file, "run-B", "w"); err != nil || !ok {
		t.Fatalf("FAILED file should be claimable by a later run, got ok=%v err=%v", ok, err)
	}
}

func TestRecoverInterruptedRunsReleasesStaleClaimsOnly(t *testing.T) {
	driver := newTestSQLiteDriver(t)
	const month = "2026-08"

	// run-A owns two files, one of them already SUCCESS.
	if ok, _ := driver.ClaimFile(month, "A.zip", "run-A", "w"); !ok {
		t.Fatal("claim A.zip failed")
	}
	if ok, _ := driver.ClaimFile(month, "B.zip", "run-A", "w"); !ok {
		t.Fatal("claim B.zip failed")
	}
	if err := driver.MarkFileSuccess(month, "B.zip", "run-A"); err != nil {
		t.Fatalf("mark success: %v", err)
	}

	// Stale threshold in the past → A.zip (CLAIMED, stale) is recoverable.
	// B.zip (SUCCESS) must be untouched.
	released, err := driver.RecoverInterruptedRuns("run-B", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(released) != 1 || released[0].Filename != "A.zip" || released[0].RunID != "run-A" {
		t.Fatalf("expected to release A.zip/run-A, got %+v", released)
	}
	if processed, _ := driver.IsFileProcessed(month, "B.zip"); !processed {
		t.Fatal("recovery must not touch a SUCCESS file")
	}

	// The released file is claimable again by the new run.
	if ok, err := driver.ClaimFile(month, "A.zip", "run-B", "w"); err != nil || !ok {
		t.Fatalf("released file should be re-claimable, got ok=%v err=%v", ok, err)
	}
}

func TestRecoverInterruptedRunsLeavesFreshClaimsAlone(t *testing.T) {
	driver := newTestSQLiteDriver(t)
	const month, file = "2026-08", "Empresas0.zip"

	if ok, _ := driver.ClaimFile(month, file, "run-A", "w"); !ok {
		t.Fatal("claim failed")
	}
	// Threshold far enough in the past that the (just-created) claim is fresh.
	released, err := driver.RecoverInterruptedRuns("run-B", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(released) != 0 {
		t.Fatalf("fresh claim from a live run must not be recovered, got %+v", released)
	}
}

func TestCountProcessedFilesMatchesSuccessRows(t *testing.T) {
	driver := newTestSQLiteDriver(t)
	const month = "2026-08"

	for i := 0; i < 3; i++ {
		f := fmt.Sprintf("Good%d.zip", i)
		if ok, _ := driver.ClaimFile(month, f, "run-A", "w"); !ok {
			t.Fatalf("claim %s failed", f)
		}
		if err := driver.MarkFileSuccess(month, f, "run-A"); err != nil {
			t.Fatalf("mark success %s: %v", f, err)
		}
	}
	// One failed and one still claimed must not be counted.
	if ok, _ := driver.ClaimFile(month, "Bad.zip", "run-A", "w"); !ok {
		t.Fatal("claim Bad.zip failed")
	}
	_ = driver.MarkFileFailed(month, "Bad.zip", "run-A")
	if ok, _ := driver.ClaimFile(month, "Live.zip", "run-A", "w"); !ok {
		t.Fatal("claim Live.zip failed")
	}

	n, err := driver.CountProcessedFiles(month)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 3 {
		t.Fatalf("expected 3 processed files, got %d", n)
	}

	summary, err := driver.GetClaimSummary(month)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if summary[FileStatusSuccess] != 3 || summary[FileStatusFailed] != 1 || summary[FileStatusClaimed] != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
}
