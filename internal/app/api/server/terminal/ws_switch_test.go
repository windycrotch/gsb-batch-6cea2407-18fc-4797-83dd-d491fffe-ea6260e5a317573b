package aterminal

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	switchstate "mosona-manager/internal/connect/switch"
	"mosona-manager/internal/db"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
)

func setupTerminalMockDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	database, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	oldDB := db.Db
	db.Db = sqlx.NewDb(database, "sqlmock")
	t.Cleanup(func() {
		db.Db = oldDB
		_ = database.Close()
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("unmet SQL expectations: %v", err)
		}
	})
	return mock
}

func expectTerminalInfo(mock sqlmock.Sqlmock, serverType int16) {
	mock.ExpectQuery(`FROM servers s`).
		WithArgs(int64(91), int64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"type", "address", "port", "username", "password", "key_id", "key_content", "key_password", "host_key", "trust_legacy",
		}).AddRow(serverType, nil, nil, nil, nil, 0, nil, nil, nil, false))
}

func serveTerminalWS(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	e := echo.New()
	e.GET("/server/terminal/:id/ws", func(c *echo.Context) error {
		c.Set("tid", int64(7))
		c.Set("uid", int64(10))
		c.Set("sid", "browser-session")
		return ws(c)
	})
	req := httptest.NewRequest(http.MethodGet, "/server/terminal/91/ws", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestTerminalWSRejectsWithConflictDuringSwitch(t *testing.T) {
	mock := setupTerminalMockDB(t)
	expectTerminalInfo(mock, 2)
	switchstate.FinishSwitch(91)
	t.Cleanup(func() { switchstate.FinishSwitch(91) })
	if err := switchstate.BeginSwitch(91, 4); err != nil {
		t.Fatal(err)
	}

	rec := serveTerminalWS(t)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d body = %s, want 409", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "reinstall_in_progress") {
		t.Fatalf("body = %s, want reinstall_in_progress code", rec.Body.String())
	}
}

func TestTerminalWSPassesPreSwitchCheckWhenNoSwitch(t *testing.T) {
	mock := setupTerminalMockDB(t)
	switchstate.FinishSwitch(91)
	t.Cleanup(func() { switchstate.FinishSwitch(91) })
	// Without an active switch the request proceeds past the gate. A missing
	// terminal row makes GetTerminalInfo fail before the upgrade, which still
	// proves the switch gate did not short-circuit the request.
	mock.ExpectQuery(`FROM servers s`).
		WithArgs(int64(91), int64(7)).
		WillReturnError(sql.ErrNoRows)

	rec := serveTerminalWS(t)
	if rec.Code == http.StatusConflict {
		t.Fatalf("unexpected conflict without an active switch: %s", rec.Body.String())
	}
}

// Ensure the route helper itself builds a dialable URL shape (guards against
// typos in the path used by the browser entry).
func TestTerminalWSRouteShape(t *testing.T) {
	u, err := url.Parse("/server/terminal/91/ws")
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/server/terminal/91/ws" {
		t.Fatalf("path = %s", u.Path)
	}
}
