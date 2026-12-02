package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/chararch/gobatch"
	"github.com/chararch/gobatch/status"
)

type checkFailure struct{ msg string }

func (f *checkFailure) Error() string { return f.msg }

func failf(format string, args ...interface{}) error {
	return &checkFailure{msg: fmt.Sprintf(format, args...)}
}

// assert aborts the current scenario on the first failed expectation.
func assert(cond bool, format string, args ...interface{}) {
	if !cond {
		panic(failf(format, args...))
	}
}

var ctx = context.Background()

// db is the shared connection used by all scenarios; assigned in main.
var db *sql.DB

// waitFor polls until cond() is true or the timeout elapses.
func waitFor(desc string, timeout time.Duration, cond func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ok, err := cond()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return failf("timeout waiting for %s", desc)
}

func waitJobTerminal(db *sql.DB, jobExecId int64) (string, error) {
	var st string
	err := waitFor(fmt.Sprintf("job %d terminal", jobExecId), 15*time.Second, func() (bool, error) {
		err := db.QueryRow("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", jobExecId).Scan(&st)
		if err != nil {
			return false, err
		}
		return status.BatchStatus(st).IsTerminal(), nil
	})
	return st, err
}

func main() {
	dsn := envOrDefault("GOBATCH_DSN", "root:gobatch@tcp(127.0.0.1:13306)/gobatch?parseTime=true&loc=Local")
	if len(os.Args) > 1 && os.Args[1] == "debug" {
		if err := runDebug(dsn); err != nil {
			fmt.Printf("DEBUG ERROR: %v\n", err)
			os.Exit(1)
		}
		return
	}
	var err error
	db, err = openDB(dsn)
	if err != nil {
		fmt.Printf("FATAL: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()
	gobatch.SetDB(db)

	scenarios := []struct {
		name string
		fn   func() error
	}{
		{"normal_completion", scenarioNormal},
		{"stop_and_restart", scenarioStopAndRestart},
		{"duplicate_and_invalid_stop", scenarioDuplicateStop},
		{"concurrent_stop_and_save", scenarioConcurrentStopSave},
	}
	failed := 0
	for _, sc := range scenarios {
		fmt.Printf("\n========== scenario: %s ==========\n", sc.name)
		if err := resetData(db); err != nil {
			fmt.Printf("[FAIL] reset: %v\n", err)
			failed++
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					if f, ok := r.(*checkFailure); ok {
						fmt.Printf("[FAIL] %s: %v\n", sc.name, f)
						failed++
					} else {
						panic(r)
					}
				}
			}()
			if err := sc.fn(); err != nil {
				fmt.Printf("[FAIL] %s: %v\n", sc.name, err)
				failed++
				return
			}
			fmt.Printf("[PASS] %s\n", sc.name)
		}()
	}
	fmt.Printf("\n==== summary: %d/%d scenarios passed ====\n", len(scenarios)-failed, len(scenarios))
	if failed > 0 {
		os.Exit(1)
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// scenarioNormal: a full uninterrupted run reaches COMPLETED and every
// non-filtered source item is written exactly once.
func scenarioNormal() error {
	const total, filterEvery = 30, 5
	if err := seedSource(db, total, filterEvery); err != nil {
		return err
	}
	job := buildChunkJob(db, "chunk_demo_normal", &itemWriter{})
	jobName := "chunk_demo_normal"
	assert(nil == gobatch.Register(job), "register job")
	defer gobatch.Unregister(job)

	jobId, err := gobatch.Start(ctx, jobName, `{"run":"normal"}`)
	assert(err == nil, "start job: %v", err)

	st, err := waitJobTerminal(db, jobId)
	assert(err == nil, "wait terminal: %v", err)
	assert(st == string(status.COMPLETED), "job status = %s, want COMPLETED", st)

	steps, err := queryStepRows(db)
	assert(err == nil, "query steps: %v", err)
	assert(len(steps) == 1, "expected 1 step execution, got %d", len(steps))
	s := steps[0]
	assert(s.Status == string(status.COMPLETED), "step status = %s, want COMPLETED", s.Status)
	//chunk size 5, 30 items -> 6 commits, 30 reads; 6 filtered -> 24 writes.
	assert(s.CommitCount == 6, "commit count = %d, want 6", s.CommitCount)
	assert(s.ReadCount == 30, "read count = %d, want 30", s.ReadCount)
	assert(s.FilterCount == 6, "filter count = %d, want 6", s.FilterCount)
	assert(s.WriteCount == 24, "write count = %d, want 24", s.WriteCount)
	assert(s.ReadCount == s.WriteCount+s.FilterCount, "read(%d) != write(%d)+filter(%d)", s.ReadCount, s.WriteCount, s.FilterCount)

	processed, err := countProcessed(db)
	assert(err == nil, "count processed: %v", err)
	assert(processed == 24, "processed rows = %d, want 24", processed)
	//Coverage check: every non-filtered source id is present in the output
	//(min/max alone is wrong because the last item id=30 is filtered).
	missing, extra, err := coverageDiff(db, total, filterEvery)
	assert(err == nil, "coverage diff: %v", err)
	assert(missing == 0 && extra == 0, "coverage mismatch: missing=%d extra=%d", missing, extra)
	return nil
}

// scenarioStopAndRestart: stop a running job, prove the stop is stable and a
// repeat stop is rejected, then restart and verify counters/context continue
// and the processed range is gap-free with no overlap.
func scenarioStopAndRestart() error {
	const total, filterEvery = 100, 10
	if err := seedSource(db, total, filterEvery); err != nil {
		return err
	}
	writer := &slowWriter{inner: &itemWriter{}, perChunkDelay: 15 * time.Millisecond}
	jobName := "chunk_demo_stop"
	job := buildChunkJob(db, jobName, writer)
	assert(nil == gobatch.Register(job), "register job")
	defer gobatch.Unregister(job)

	jobId, err := gobatch.StartAsync(ctx, jobName, `{"run":"stop"}`)
	assert(err == nil, "start async: %v", err)

	//Wait until at least 3 chunks (15 items) are committed before stopping.
	err = waitFor("at least 3 committed chunks", 15*time.Second, func() (bool, error) {
		s, e := queryLatestStep(db)
		if e != nil || s == nil {
			return false, e
		}
		return s.CommitCount >= 3, nil
	})
	assert(err == nil, "wait commits: %v", err)

	stopErr := gobatch.Stop(ctx, jobId)
	assert(stopErr == nil, "first stop should be accepted: %v", stopErr)

	//A second, immediate stop must be rejected explicitly (row is STOPPING
	//or already STOPPED, never silently "success").
	dupErr := gobatch.Stop(ctx, jobId)
	assert(dupErr != nil, "duplicate stop must return an error")
	fmt.Printf("  duplicate stop rejected with: %v\n", dupErr)

	st, err := waitJobTerminal(db, jobId)
	assert(err == nil, "wait terminal: %v", err)
	assert(st == string(status.STOPPED), "job status = %s, want STOPPED", st)

	//The stopped state must be stable: nothing may resurrect it to STARTED.
	time.Sleep(50 * time.Millisecond)
	var stableStatus string
	err = db.QueryRow("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", jobId).Scan(&stableStatus)
	assert(err == nil, "re-query job: %v", err)
	assert(stableStatus == string(status.STOPPED), "job status drifted to %s", stableStatus)

	stepsBefore, err := queryStepRows(db)
	assert(err == nil, "query steps: %v", err)
	assert(len(stepsBefore) == 1, "expected 1 step before restart, got %d", len(stepsBefore))
	sb := stepsBefore[0]
	assert(sb.Status == string(status.STOPPED), "stopped step status = %s", sb.Status)
	assert(sb.CommitCount >= 3, "commits preserved = %d", sb.CommitCount)
	//Reads include filtered items: read == write + filter, and every chunk is
	//a full size-5 chunk at the stop point.
	assert(sb.ReadCount == sb.CommitCount*5, "read %d vs commits*5 %d", sb.ReadCount, sb.CommitCount*5)
	assert(sb.WriteCount+sb.FilterCount == sb.ReadCount, "counts do not balance: r=%d w=%d f=%d", sb.ReadCount, sb.WriteCount, sb.FilterCount)
	processedAtStop, err := countProcessed(db)
	assert(err == nil, "count processed at stop: %v", err)
	assert(int64(processedAtStop) == sb.WriteCount, "processed rows %d != step write count %d", processedAtStop, sb.WriteCount)
	fmt.Printf("  at stop: commits=%d reads=%d writes=%d filtered=%d processedRows=%d\n",
		sb.CommitCount, sb.ReadCount, sb.WriteCount, sb.FilterCount, processedAtStop)

	//Restart while the old execution is terminal STOPPED -> allowed.
	newJobId, err := gobatch.Restart(ctx, jobName)
	assert(err == nil, "restart: %v", err)
	assert(newJobId != jobId, "restart must create a new job execution")

	st2, err := waitJobTerminal(db, newJobId)
	assert(err == nil, "wait restart terminal: %v", err)
	assert(st2 == string(status.COMPLETED), "restarted job status = %s, want COMPLETED", st2)

	allSteps, err := queryStepRows(db)
	assert(err == nil, "query all steps: %v", err)
	assert(len(allSteps) == 2, "expected 2 step executions (stopped + restarted), got %d", len(allSteps))
	//First (oldest) step remains STOPPED forever.
	assert(allSteps[0].Status == string(status.STOPPED), "old step must stay STOPPED, got %s", allSteps[0].Status)
	resumed := allSteps[1]
	assert(resumed.Status == string(status.COMPLETED), "resumed step = %s", resumed.Status)

	//Counters must be continued, not zeroed: resumed step starts from the
	//carried-over counts and ends at the full totals.
	filteredTotal, err := countFilteredSource(db)
	assert(err == nil, "count filtered: %v", err)
	assert(resumed.ReadCount == int64(total), "resumed read count = %d, want %d", resumed.ReadCount, total)
	assert(resumed.FilterCount == int64(filteredTotal), "resumed filter count = %d, want %d", resumed.FilterCount, filteredTotal)
	assert(resumed.WriteCount == int64(total-filteredTotal), "resumed write count = %d, want %d", resumed.WriteCount, total-filteredTotal)
	assert(resumed.CommitCount > sb.CommitCount, "commit count did not advance: old=%d new=%d", sb.CommitCount, resumed.CommitCount)

	//The resumed step must start exactly where the stopped one committed:
	//its execution context carries the reader index forward.
	assert(contains(resumed.ExecContext, fmt.Sprintf(`"%s":%d`, gobatch.ItemReaderCurrentIndex, total)),
		"resumed execution context should end at index %d, got %s", total, resumed.ExecContext)

	//Range continuity: every non-filtered item processed exactly once, no
	//duplicates (PK would have rejected them) and no gaps.
	processed, err := countProcessed(db)
	assert(err == nil, "count processed: %v", err)
	assert(processed == total-filteredTotal, "final processed = %d, want %d", processed, total-filteredTotal)
	missing, extra, err := coverageDiff(db, total, filterEvery)
	assert(err == nil, "coverage diff: %v", err)
	assert(missing == 0 && extra == 0, "range not continuous: missing=%d extra=%d", missing, extra)
	var dup int
	err = db.QueryRow("SELECT COUNT(*) FROM (SELECT ITEM_ID FROM demo_processed_item GROUP BY ITEM_ID HAVING COUNT(*) > 1) t").Scan(&dup)
	assert(err == nil, "dup query: %v", err)
	assert(dup == 0, "found %d duplicated item ids", dup)
	return nil
}

// scenarioDuplicateStop: stopping a completed job and a never-run job must
// both return explicit errors.
func scenarioDuplicateStop() error {
	const total, filterEvery = 20, 4
	if err := seedSource(db, total, filterEvery); err != nil {
		return err
	}
	jobName := "chunk_demo_dup"
	job := buildChunkJob(db, jobName, &itemWriter{})
	assert(nil == gobatch.Register(job), "register job")
	defer gobatch.Unregister(job)

	//1. stop a job that has never run -> explicit error, no execution created.
	err := gobatch.Stop(ctx, jobName)
	assert(err != nil, "stopping a never-run job must fail")
	fmt.Printf("  never-run stop rejected with: %v\n", err)
	var n int
	assert(db.QueryRow("SELECT COUNT(*) FROM BATCH_JOB_EXECUTION").Scan(&n) == nil && n == 0,
		"no execution row should exist, got %d", n)

	//2. run to completion, then stop -> explicit error.
	jobId, err := gobatch.Start(ctx, jobName, `{"run":"dup"}`)
	assert(err == nil, "start: %v", err)
	st, err := waitJobTerminal(db, jobId)
	assert(err == nil, "wait terminal: %v", err)
	assert(st == string(status.COMPLETED), "job = %s", st)

	err = gobatch.Stop(ctx, jobId)
	assert(err != nil, "stopping a COMPLETED job must fail")
	fmt.Printf("  completed-job stop rejected with: %v\n", err)

	//3. stop by name after completion -> explicit error as well.
	err = gobatch.Stop(ctx, jobName)
	assert(err != nil, "stopping a COMPLETED job by name must fail")
	fmt.Printf("  completed-job-by-name stop rejected with: %v\n", err)

	//4. unknown job name / unknown execution id.
	assert(gobatch.Stop(ctx, "no_such_job") != nil, "unknown job name must fail")
	assert(gobatch.Stop(ctx, int64(999999)) != nil, "unknown execution id must fail")

	//5. restarting a COMPLETED job must skip the already-completed step and
	//not reprocess any item (no duplicate writes, counts unchanged).
	rowsBefore, err := countProcessed(db)
	assert(err == nil, "count before restart: %v", err)
	restartId, err := gobatch.Restart(ctx, jobName)
	assert(err == nil, "restart completed job should be allowed: %v", err)
	rst, err := waitJobTerminal(db, restartId)
	assert(err == nil, "wait restart terminal: %v", err)
	assert(rst == string(status.COMPLETED), "restarted completed job = %s", rst)
	stepsAfter, err := queryStepRows(db)
	assert(err == nil, "query steps: %v", err)
	//The new job execution must not have created another step execution, i.e.
	//the completed step was skipped.
	assert(len(stepsAfter) == 1, "completed step must be skipped, found %d step executions", len(stepsAfter))
	rowsAfter, err := countProcessed(db)
	assert(err == nil, "count after restart: %v", err)
	assert(rowsAfter == rowsBefore, "restart reprocessed items: before=%d after=%d", rowsBefore, rowsAfter)
	fmt.Printf("  completed-step skip verified: %d rows, no extra step execution\n", rowsAfter)
	return nil
}

// scenarioConcurrentStopSave: a stop request lands while a chunk is being
// written/saved. The durable state must converge to STOPPED and stay there,
// and committed counters/rows must remain internally consistent.
func scenarioConcurrentStopSave() error {
	const total, filterEvery = 100, 10
	if err := seedSource(db, total, filterEvery); err != nil {
		return err
	}
	//Block the 3rd chunk (after 2 commits = 10 items) inside Write.
	barrier := newBarrierWriter(&itemWriter{}, 2)
	jobName := "chunk_demo_conc"
	job := buildChunkJob(db, jobName, barrier)
	assert(nil == gobatch.Register(job), "register job")
	defer gobatch.Unregister(job)

	jobId, err := gobatch.StartAsync(ctx, jobName, `{"run":"conc"}`)
	assert(err == nil, "start async: %v", err)
	barrier.arm()

	select {
	case <-barrier.entered():
	case <-time.After(15 * time.Second):
		return failf("barrier was never entered")
	}

	//While the chunk Write is in flight: accept the stop, then prove a
	//duplicate stop is rejected while the row sits at STOPPING.
	stopErr := gobatch.Stop(ctx, jobId)
	assert(stopErr == nil, "stop during in-flight save should be accepted: %v", stopErr)
	var midStatus string
	assert(db.QueryRow("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", jobId).Scan(&midStatus) == nil, "query mid status")
	fmt.Printf("  status while save in flight: %s\n", midStatus)

	dupErr := gobatch.Stop(ctx, jobId)
	assert(dupErr != nil, "second stop during STOPPING must fail: %v", dupErr)
	fmt.Printf("  stop-while-stopping rejected with: %v\n", dupErr)

	//Restart must be rejected while the previous execution is still STOPPING
	//(its goroutine has not converged yet), so two executions can never own
	//the same step context concurrently.
	if _, rErr := gobatch.Restart(ctx, jobName); rErr == nil {
		return failf("restart while previous execution is STOPPING must be rejected")
	} else {
		fmt.Printf("  restart-while-stopping rejected with: %v\n", rErr)
	}

	barrier.unblock()

	st, err := waitJobTerminal(db, jobId)
	assert(err == nil, "wait terminal: %v", err)
	assert(st == string(status.STOPPED), "job = %s, want STOPPED", st)

	//Give any straggler goroutine a chance to attempt a late write, then
	//confirm the terminal states are stable.
	time.Sleep(100 * time.Millisecond)
	var jobStatus, stepStatus string
	assert(db.QueryRow("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", jobId).Scan(&jobStatus) == nil, "query job")
	assert(jobStatus == string(status.STOPPED), "job status drifted to %s", jobStatus)
	assert(db.QueryRow("SELECT STATUS FROM BATCH_STEP_EXECUTION WHERE JOB_EXECUTION_ID=? ORDER BY STEP_EXECUTION_ID DESC LIMIT 1", jobId).Scan(&stepStatus) == nil, "query step")
	assert(stepStatus == string(status.STOPPED), "step status drifted to %s", stepStatus)

	steps, err := queryStepRows(db)
	assert(err == nil, "query steps: %v", err)
	assert(len(steps) == 1, "expected 1 step execution, got %d", len(steps))
	s := steps[0]
	//The blocked chunk either committed before the stop was observed (then 3
	//commits) or rolled back; either way rows and counters must agree.
	processed, err := countProcessed(db)
	assert(err == nil, "count processed: %v", err)
	assert(int64(processed) == s.WriteCount, "processed rows %d disagree with write count %d", processed, s.WriteCount)
	assert(s.WriteCount+s.FilterCount == s.ReadCount, "counts unbalanced: r=%d w=%d f=%d", s.ReadCount, s.WriteCount, s.FilterCount)
	assert(s.ReadCount == s.CommitCount*5, "reads %d not aligned with commits %d", s.ReadCount, s.CommitCount*5)
	fmt.Printf("  at converged stop: commits=%d reads=%d writes=%d filtered=%d processedRows=%d\n",
		s.CommitCount, s.ReadCount, s.WriteCount, s.FilterCount, processed)

	//Restart after the concurrent stop: range must continue from the exact
	//committed boundary without overlap (PK enforces uniqueness).
	newJobId, err := gobatch.Restart(ctx, jobName)
	assert(err == nil, "restart after concurrent stop: %v", err)
	st2, err := waitJobTerminal(db, newJobId)
	assert(err == nil, "wait restart: %v", err)
	assert(st2 == string(status.COMPLETED), "restarted job = %s", st2)

	filteredTotal, err := countFilteredSource(db)
	assert(err == nil, "filtered count: %v", err)
	processed, err = countProcessed(db)
	assert(err == nil, "final processed count: %v", err)
	assert(processed == total-filteredTotal, "final processed = %d, want %d", processed, total-filteredTotal)
	missing, extra, err := coverageDiff(db, total, filterEvery)
	assert(err == nil, "coverage diff: %v", err)
	assert(missing == 0 && extra == 0, "range overlap/gap after restart: missing=%d extra=%d", missing, extra)
	var dup int
	assert(db.QueryRow("SELECT COUNT(*) FROM (SELECT ITEM_ID FROM demo_processed_item GROUP BY ITEM_ID HAVING COUNT(*) > 1) t").Scan(&dup) == nil, "dup query")
	assert(dup == 0, "overlap detected: %d duplicated ids", dup)
	return nil
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
