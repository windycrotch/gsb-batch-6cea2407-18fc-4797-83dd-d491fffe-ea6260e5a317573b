package engine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"freud/internal/db"
	"freud/internal/runner"
	"freud/internal/workflow"
)

// gateRunner is a controllable TaskRunner for termination tests. Every task blocks until
// either its context is cancelled or its per-task gate is released, letting tests drive
// precise interleavings between a Kill and subflow registration/execution.
type gateRunner struct {
	mu       sync.Mutex
	entered  map[string]chan struct{}
	gates    map[string]chan struct{}
	failIDs  map[string]bool
	exitCode int64
	executed []string
}

func newGateRunner() *gateRunner {
	return &gateRunner{
		entered: map[string]chan struct{}{},
		gates:   map[string]chan struct{}{},
		failIDs: map[string]bool{},
	}
}

func (r *gateRunner) gateFor(taskID string) (entered, gate chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	en, ok := r.entered[taskID]
	if !ok {
		en = make(chan struct{})
		r.entered[taskID] = en
	}
	gate, ok = r.gates[taskID]
	if !ok {
		gate = make(chan struct{})
		r.gates[taskID] = gate
	}
	return en, gate
}

func (r *gateRunner) RunTask(ctx context.Context, _ string, _ string, task workflow.Task) (*runner.Result, error) {
	entered, gate := r.gateFor(task.ID)
	r.mu.Lock()
	r.executed = append(r.executed, task.ID)
	select {
	case <-entered:
	default:
		close(entered)
	}
	fail := r.failIDs[task.ID]
	exit := r.exitCode
	r.mu.Unlock()

	select {
	case <-gate:
		if fail {
			return &runner.Result{ExitCode: exit, Logs: "task " + task.ID + " failed"}, nil
		}
		return &runner.Result{ExitCode: 0, Logs: "ok: " + task.ID}, nil
	case <-ctx.Done():
		return &runner.Result{ExitCode: -1, Logs: "partial output for " + task.ID}, ctx.Err()
	}
}

func (r *gateRunner) waitEntered(taskID string, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		ch, ok := r.entered[taskID]
		r.mu.Unlock()
		if ok {
			select {
			case <-ch:
				return true
			default:
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func (r *gateRunner) release(taskID string) {
	r.mu.Lock()
	if ch, ok := r.gates[taskID]; ok {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	r.mu.Unlock()
}

func writeTestFlow(t *testing.T, dir, name, body string) *workflow.Workflow {
	t.Helper()
	path := filepath.Join(dir, name+".yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write flow %s: %v", name, err)
	}
	wf, err := workflow.ParseFile(path)
	if err != nil {
		t.Fatalf("parse flow %s: %v", name, err)
	}
	return wf
}

// assertRunTreeSettled walks the persisted run tree and fails when any run or task row is
// still RUNNING, or when a task in a killed run recorded success after termination. A run
// that legitimately completed before the kill arrived may keep its own terminal status, so
// only "no RUNNING record" is enforced globally; tests additionally assert KILLED on the
// runs that were active at kill time.
func assertRunTreeSettled(t *testing.T, store *db.Store, rootID string) {
	t.Helper()
	ctx := context.Background()
	rootRec, err := store.GetRun(ctx, rootID)
	if err != nil {
		t.Fatalf("get root run %s: %v", rootID, err)
	}
	if rootRec.Status == db.StatusRunning {
		t.Fatalf("root run %s is still RUNNING", rootID)
	}

	var walk func(id string, ancestorKilled bool)
	walk = func(id string, ancestorKilled bool) {
		rec, err := store.GetRun(ctx, id)
		if err != nil {
			t.Fatalf("get run %s: %v", id, err)
		}
		if rec.Status == db.StatusRunning {
			t.Fatalf("run %s (%s) is still RUNNING", id, rec.WorkflowName)
		}
		tasks, err := store.ListTaskRuns(ctx, id)
		if err != nil {
			t.Fatalf("list task runs for %s: %v", id, err)
		}
		for _, tr := range tasks {
			if tr.Status == db.StatusRunning {
				t.Fatalf("task %q in run %s is still RUNNING", tr.TaskID, id)
			}
			// A container task that writes "ok:" logs after the tree was terminated is a
			// lifecycle violation; dispatch tasks complete at dispatch time and are exempt.
			if tr.Status == db.StatusSuccess && ancestorKilled && strings.Contains(tr.Logs.String, "ok:") {
				t.Fatalf("task %q in killed run %s succeeded after termination", tr.TaskID, id)
			}
		}
		children, err := store.ListChildRuns(ctx, id)
		if err != nil {
			t.Fatalf("list child runs for %s: %v", id, err)
		}
		for _, child := range children {
			walk(child.ID, ancestorKilled || rec.Status == db.StatusKilled || child.Status == db.StatusKilled)
		}
	}
	walk(rootID, rootRec.Status == db.StatusKilled)
}

func newKillTestEngine(t *testing.T, cron *gateRunner) (*Engine, *db.Store, string) {
	t.Helper()
	tmp := t.TempDir()
	flowsDir := filepath.Join(tmp, "flows")
	if err := os.MkdirAll(flowsDir, 0o755); err != nil {
		t.Fatalf("mkdir flows: %v", err)
	}
	store, err := db.Open(filepath.Join(tmp, "kill.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	eng := New(store, cron, filepath.Join(tmp, "workspaces"))
	eng.SetFlowsDir(flowsDir)
	eng.SetOutput(io.Discard, io.Discard)
	return eng, store, flowsDir
}

// TestKillParentTerminatesAsyncChildSubflow reproduces the reported bug: killing a parent
// run whose async (wait: false) subflow is already executing must stop that child and leave
// every record in the tree terminal (KILLED), with no child success logs written afterwards.
func TestKillParentTerminatesAsyncChildSubflow(t *testing.T) {
	child := `name: async-child
tasks:
  - id: child_work
    runtime: python
    script: print("child")
`
	parent := `name: async-parent
tasks:
  - id: fire
    flow: async-child
    wait: false
  - id: parent_hold
    runtime: python
    script: print("parent")
    depends_on:
      - fire
`
	r := newGateRunner()
	eng, store, flowsDir := newKillTestEngine(t, r)
	defer store.Close()
	writeTestFlow(t, flowsDir, "async-child", child)
	parentWF := writeTestFlow(t, flowsDir, "async-parent", parent)

	runID, doneCh, err := eng.StartAsync(context.Background(), parentWF)
	if err != nil {
		t.Fatalf("start parent: %v", err)
	}
	if !r.waitEntered("child_work", 2*time.Second) {
		t.Fatalf("async child task never started")
	}
	if !r.waitEntered("parent_hold", 2*time.Second) {
		t.Fatalf("parent task never started")
	}

	if err := eng.Kill(runID); err != nil {
		t.Fatalf("kill parent: %v", err)
	}
	if err := <-doneCh; err != nil && !isKilledErr(err) {
		t.Fatalf("parent finished with unexpected error: %v", err)
	}
	eng.Wait()

	assertRunTreeSettled(t, store, runID)

	children, err := store.ListChildRuns(context.Background(), runID)
	if err != nil || len(children) != 1 {
		t.Fatalf("expected 1 child run, got %+v err=%v", children, err)
	}
	if children[0].Status != db.StatusKilled {
		t.Fatalf("async child run status = %s, want KILLED", children[0].Status)
	}
	childTasks, _ := store.ListTaskRuns(context.Background(), children[0].ID)
	for _, tr := range childTasks {
		if tr.Status != db.StatusKilled {
			t.Fatalf("child task %q status = %s, want KILLED", tr.TaskID, tr.Status)
		}
		if strings.Contains(tr.Logs.String, "ok: child_work") {
			t.Fatalf("child task retained success logs after kill: %q", tr.Logs.String)
		}
	}
}

// TestKillArrivesBetweenChildInsertAndRegistration pins the narrow window where a child
// run row is already persisted but not yet registered as active. The parent is killed in
// that window; the child must still end KILLED rather than lingering RUNNING forever.
func TestKillArrivesBetweenChildInsertAndRegistration(t *testing.T) {
	child := `name: window-child
tasks:
  - id: child_work
    runtime: python
    script: print("child")
`
	parent := `name: window-parent
tasks:
  - id: fire
    flow: window-child
    wait: false
  - id: parent_hold
    runtime: python
    depends_on: [fire]
    script: print("parent")
`
	r := newGateRunner()
	eng, store, flowsDir := newKillTestEngine(t, r)
	defer store.Close()
	writeTestFlow(t, flowsDir, "window-child", child)
	parentWF := writeTestFlow(t, flowsDir, "window-parent", parent)

	childInserted := make(chan string, 1)
	releaseChild := make(chan struct{})
	eng.runHookMu.Lock()
	eng.postPrepareHook = func(id string) {
		// Only intercept the child subflow; the root run has no parent and must proceed.
		rec, getErr := store.GetRun(context.Background(), id)
		if getErr != nil || rec.WorkflowName != "window-child" {
			return
		}
		select {
		case childInserted <- id:
		default:
		}
		<-releaseChild
	}
	eng.runHookMu.Unlock()

	runID, doneCh, err := eng.StartAsync(context.Background(), parentWF)
	if err != nil {
		t.Fatalf("start parent: %v", err)
	}

	var childID string
	select {
	case childID = <-childInserted:
	case <-time.After(3 * time.Second):
		t.Fatalf("child never reached the insert/register window")
	}

	// Kill the parent while the child row exists but is not yet in the active registry.
	if err := eng.Kill(runID); err != nil {
		t.Fatalf("kill parent: %v", err)
	}
	close(releaseChild)

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("parent did not finish after kill")
	}
	eng.Wait()
	assertRunTreeSettled(t, store, runID)
	rec, err := store.GetRun(context.Background(), childID)
	if err != nil {
		t.Fatalf("child run missing: %v", err)
	}
	if rec.Status != db.StatusKilled {
		t.Fatalf("child inserted during kill window ended as %s, want KILLED", rec.Status)
	}
}

// TestKillRacesWithSubflowRegistration drives Kill at many offsets while the async subflow
// is being registered, and asserts that no interleaving leaves a RUNNING record behind.
func TestKillRacesWithSubflowRegistration(t *testing.T) {
	child := `name: race-child
tasks:
  - id: child_work
    runtime: python
    script: print("child")
`
	parent := `name: race-parent
tasks:
  - id: p
    runtime: python
    script: print("p")
  - id: fire
    flow: race-child
    wait: false
    depends_on:
      - p
`
	tmp := t.TempDir()
	flowsDir := filepath.Join(tmp, "flows")
	if err := os.MkdirAll(flowsDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeTestFlow(t, flowsDir, "race-child", child)
	parentWF := writeTestFlow(t, flowsDir, "race-parent", parent)
	store, err := db.Open(filepath.Join(tmp, "race.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	for i := 0; i < 40; i++ {
		r := newGateRunner()
		eng := New(store, r, filepath.Join(tmp, "ws"))
		eng.SetFlowsDir(flowsDir)
		eng.SetOutput(io.Discard, io.Discard)
		r.release("p")

		runID, doneCh, err := eng.StartAsync(context.Background(), parentWF)
		if err != nil {
			t.Fatalf("iter %d start: %v", i, err)
		}
		time.Sleep(time.Duration(i) * time.Millisecond)
		if err := eng.Kill(runID); err != nil && !isKilledErr(err) {
			// A kill that loses the race to natural completion is an explicit non-active
			// error; that is acceptable, but then the run must be fully settled anyway.
			t.Logf("iter %d kill returned: %v", i, err)
		}
		// An async child survives a parent that completed before the kill arrived (that is
		// expected wait:false semantics), so release every gate to let such a child finish.
		r.release("p")
		r.release("fire")
		r.release("child_work")
		select {
		case <-doneCh:
		case <-time.After(15 * time.Second):
			t.Fatalf("iter %d parent did not finish", i)
		}
		eng.Wait()
		assertRunTreeSettled(t, store, runID)
	}
}

// TestKillNestedAsyncSubflowAfterIntermediateParentFinished covers a multi-level tree where
// the intermediate parent completes while its async grandchild keeps running. Killing the
// root must still reach the grandchild through the persisted parent chain.
func TestKillNestedAsyncSubflowAfterIntermediateParentFinished(t *testing.T) {
	leaf := `name: leaf-flow
tasks:
  - id: leaf_work
    runtime: python
    script: print("leaf")
`
	mid := `name: mid-flow
tasks:
  - id: fire_leaf
    flow: leaf-flow
    wait: false
`
	root := `name: root-flow
tasks:
  - id: fire_mid
    flow: mid-flow
    wait: false
  - id: root_hold
    runtime: python
    script: print("root")
    depends_on:
      - fire_mid
`
	r := newGateRunner()
	eng, store, flowsDir := newKillTestEngine(t, r)
	defer store.Close()
	writeTestFlow(t, flowsDir, "leaf-flow", leaf)
	writeTestFlow(t, flowsDir, "mid-flow", mid)
	rootWF := writeTestFlow(t, flowsDir, "root-flow", root)

	r.release("fire_leaf") // allow mid-flow's dispatch task to complete

	runID, doneCh, err := eng.StartAsync(context.Background(), rootWF)
	if err != nil {
		t.Fatalf("start root: %v", err)
	}
	if !r.waitEntered("leaf_work", 3*time.Second) {
		t.Fatalf("leaf task never started")
	}
	if !r.waitEntered("root_hold", 2*time.Second) {
		t.Fatalf("root task never started")
	}

	// Wait for mid-flow to finish so its run unregisters, leaving the leaf run reachable
	// only through the persisted tree.
	deadline := time.Now().Add(3 * time.Second)
	var midID string
	for time.Now().Before(deadline) {
		children, _ := store.ListChildRuns(context.Background(), runID)
		for _, c := range children {
			if c.WorkflowName == "mid-flow" && c.Status != db.StatusRunning {
				midID = c.ID
			}
		}
		if midID != "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if midID == "" {
		t.Fatalf("intermediate parent run did not finish")
	}

	if err := eng.Kill(runID); err != nil {
		t.Fatalf("kill root: %v", err)
	}
	if err := <-doneCh; err != nil && !isKilledErr(err) {
		t.Fatalf("root finished with unexpected error: %v", err)
	}
	eng.Wait()
	assertRunTreeSettled(t, store, runID)

	leaves, _ := store.ListChildRuns(context.Background(), midID)
	if len(leaves) != 1 || leaves[0].Status != db.StatusKilled {
		t.Fatalf("expected the leaf grandchild to be KILLED, got %+v", leaves)
	}
}

func isKilledErr(err error) bool {
	return err == nil || strings.Contains(err.Error(), ErrRunKilled.Error()) ||
		strings.Contains(err.Error(), ErrRunNotActive.Error())
}
