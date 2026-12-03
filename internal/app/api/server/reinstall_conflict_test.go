package aserver

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	switchstate "mosona-manager/internal/connect/switch"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestReinstallConflictWhenSwitchInProgress proves the HTTP entry returns a
// 409 before opening any database transaction when another reinstall still
// owns the credential switch. Because the conflict is checked under the
// per-server operation lock, no SQL runs and no connection is touched, so the
// active switch's credentials stay authoritative.
func TestReinstallConflictWhenSwitchInProgress(t *testing.T) {
	setupReinstallTest(t)
	stopCalls, reconcileCalls := 0, 0
	oldStop := reinstallStopServer
	oldReconcile := reinstallReconcileServer
	oldBegin := reinstallBeginSwitch
	reinstallStopServer = func(int64) { stopCalls++ }
	reinstallReconcileServer = func(int64) error { reconcileCalls++; return nil }
	reinstallBeginSwitch = switchstate.BeginSwitch
	t.Cleanup(func() {
		reinstallStopServer = oldStop
		reinstallReconcileServer = oldReconcile
		reinstallBeginSwitch = oldBegin
	})

	// A switch is already open for this server from a concurrent reinstall.
	switchstate.FinishSwitch(91)
	t.Cleanup(func() { switchstate.FinishSwitch(91) })
	if err := switchstate.BeginSwitch(91, 9); err != nil {
		t.Fatal(err)
	}

	rec := serveReinstall(t, url.Values{"mode": {"2"}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("response = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "reinstall_conflict") {
		t.Fatalf("body = %s, want reinstall_conflict", rec.Body.String())
	}
	if stopCalls != 0 || reconcileCalls != 0 {
		t.Fatalf("lifecycle calls on conflict = stop %d reconcile %d, want 0", stopCalls, reconcileCalls)
	}
	if !switchstate.IsSwitching(91) {
		t.Fatal("conflicting reinstall disturbed the active switch")
	}
	if gen, ok := switchstate.CurrentGeneration(91); !ok || gen != 9 {
		t.Fatalf("active generation = (%d,%v), want 9", gen, ok)
	}
}

// TestReinstallBeginSwitchErrorSurfacesGenericFailure ensures an unexpected
// post-commit switch error (not the in-progress conflict) is reported as a
// server error rather than a false success.
func TestReinstallBeginSwitchErrorSurfacesGenericFailure(t *testing.T) {
	mock := setupReinstallTest(t)
	captureReinstallLifecycleCalls(t, mock)
	oldBegin := reinstallBeginSwitch
	reinstallBeginSwitch = func(int64, int64) error { return errors.New("switch subsystem unavailable") }
	t.Cleanup(func() { reinstallBeginSwitch = oldBegin })

	expectLockedServerType(mock, 2)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE servers SET type = $1, credential_generation = credential_generation + 1, updated_at = now() WHERE id = $2 AND team_id = $3")).
		WithArgs(2, int64(91), int64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT credential_generation FROM servers WHERE id = $1")).
		WithArgs(int64(91)).
		WillReturnRows(sqlmock.NewRows([]string{"credential_generation"}).AddRow(2))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM agents WHERE server_id = $1")).
		WithArgs(int64(91)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO enroll_tokens").
		WithArgs(int64(91), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	rec := serveReinstall(t, url.Values{"mode": {"2"}})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("response = %d %s, want 500", rec.Code, rec.Body.String())
	}
}
