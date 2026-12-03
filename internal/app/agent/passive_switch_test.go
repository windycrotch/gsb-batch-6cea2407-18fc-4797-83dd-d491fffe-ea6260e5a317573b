package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mosona-manager/internal/app/agent/connection"
	switchstate "mosona-manager/internal/connect/switch"
	"mosona-manager/internal/db"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gorilla/websocket"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
)

// setupPassiveWSMockDB wires an sqlmock database for passiveWS and returns the
// mock plus a function to configure the monitoring-enabled response.
func setupPassiveWSMockDB(t *testing.T) sqlmock.Sqlmock {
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

func expectMonitoringEnabled(mock sqlmock.Sqlmock, serverID int64) {
	mock.ExpectQuery("SELECT type = 2 AND allow_monitor FROM servers WHERE id =").
		WithArgs(int64(serverID)).
		WillReturnRows(sqlmock.NewRows([]string{"enabled"}).AddRow(true))
}

func servePassiveWSTestServer(t *testing.T, generation int64) *httptest.Server {
	t.Helper()
	e := echo.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := e.NewContext(r, w)
		c.Set("server_id", int64(91))
		c.Set("credential_generation", generation)
		_ = passiveWS(c)
	}))
	t.Cleanup(server.Close)
	return server
}

func dialPassiveWS(t *testing.T, server *httptest.Server) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial passive ws: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func waitForMainConnection(t *testing.T, serverID int64) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if _, ok := connection.MainGet(serverID); ok {
			return
		}
		select {
		case <-deadline:
			t.Fatal("Agent main connection never registered")
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
}

func waitForNoMainConnection(t *testing.T, serverID int64) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if _, ok := connection.MainGet(serverID); !ok {
			return
		}
		select {
		case <-deadline:
			t.Fatal("Agent main connection remained registered after eviction")
		default:
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// TestPassiveWSCredentialSwitchEndToEnd drives the real websocket entry:
// an old Agent is evicted on reinstall, cannot reconnect with its generation,
// and the new Agent registers and completes the switch.
func TestPassiveWSCredentialSwitchEndToEnd(t *testing.T) {
	const serverID = int64(91)
	mock := setupPassiveWSMockDB(t)
	switchstate.FinishSwitch(serverID)
	t.Cleanup(func() { switchstate.FinishSwitch(serverID) })
	connection.MainClose(serverID)

	// Phase 1: old Agent (generation 2) connects and becomes the main conn.
	expectMonitoringEnabled(mock, serverID)
	oldServer := servePassiveWSTestServer(t, 2)
	oldConn := dialPassiveWS(t, oldServer)
	waitForMainConnection(t, serverID)
	if ma, ok := connection.MainGet(serverID); !ok || ma.Generation() != 2 {
		t.Fatalf("main connection generation = %v, want 2", ma)
	}

	// Phase 2: reinstall begins and evicts the old main connection.
	if err := switchstate.BeginSwitch(serverID, 3); err != nil {
		t.Fatal(err)
	}
	connection.MainClose(serverID)
	waitForNoMainConnection(t, serverID)
	// The old websocket must observe a close frame, not a silent hang.
	oldConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := oldConn.ReadMessage(); err == nil {
		t.Fatal("old Agent websocket was not closed by the switch")
	}

	// Phase 3: the old Agent retries with its superseded generation and must
	// be rejected without becoming the main connection.
	oldRetry := dialPassiveWS(t, oldServer)
	oldRetry.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := oldRetry.ReadMessage(); err == nil {
		t.Fatal("superseded Agent reconnect was not closed")
	}
	if _, ok := connection.MainGet(serverID); ok {
		t.Fatal("superseded Agent re-registered as the main connection")
	}

	// Phase 4: the new Agent (generation 3) connects, registers, and completes
	// the switch so terminals can reopen.
	expectMonitoringEnabled(mock, serverID)
	newServer := servePassiveWSTestServer(t, 3)
	newConn := dialPassiveWS(t, newServer)
	t.Cleanup(func() {
		connection.MainClose(serverID)
		_ = newConn.Close()
	})
	waitForMainConnection(t, serverID)
	if ma, ok := connection.MainGet(serverID); !ok || ma.Generation() != 3 {
		t.Fatalf("main connection generation = %v, want 3", ma)
	}
	if switchstate.IsSwitching(serverID) {
		t.Fatal("new Agent registration did not complete the switch")
	}
}

// TestPassiveWSTerminalSessionEvictedOnSwitch verifies that a browser waiting
// for a terminal session gets disconnected promptly when the switch evicts
// sessions, instead of hanging until its 30s timeout.
func TestPassiveWSTerminalSessionEvictedOnSwitch(t *testing.T) {
	const serverID = int64(91)
	setupPassiveWSMockDB(t)
	switchstate.FinishSwitch(serverID)
	t.Cleanup(func() { switchstate.FinishSwitch(serverID) })
	connection.MainClose(serverID)

	// A real browser-side websocket stands in for the user terminal; the
	// session registry closes it on eviction.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		browserWS, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		done, remove := connection.UserSet("switch-eviction-session", serverID, browserWS)
		defer remove()
		<-done
	}))
	t.Cleanup(srv.Close)

	browserConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browserConn.Close()

	// Wait until the handler has registered the session before evicting it.
	waitForSessionRegistered := func() bool {
		deadline := time.After(time.Second)
		for {
			// UserTake is atomic: it only succeeds if the session is present.
			if _, finish, ok := connection.UserTake("switch-eviction-session", serverID); ok {
				finish()
				return true
			}
			select {
			case <-deadline:
				return false
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}
	}
	if !waitForSessionRegistered() {
		t.Fatal("terminal session never registered")
	}
	// Re-register so the eviction under test has something to close.
	done2, remove2 := connection.UserSet("switch-eviction-session", serverID, browserConn)
	defer remove2()
	if n := connection.CloseServerSessions(serverID); n != 1 {
		t.Fatalf("eviction count = %d, want 1", n)
	}
	select {
	case <-done2:
	default:
		t.Fatal("eviction did not signal the session done channel")
	}
	if n := connection.CloseServerSessions(serverID); n != 0 {
		t.Fatalf("second eviction returned %d, want 0 (already consumed)", n)
	}
	browserConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := browserConn.ReadMessage(); err == nil {
		t.Fatal("browser terminal session was not closed on eviction")
	}
}

// TestPassiveWSRejectedRegistrationLeavesNoSwitchParticipant ensures a
// superseded connection that fails registration is not counted as a switch
// participant.
func TestPassiveWSRejectedRegistrationLeavesNoSwitchParticipant(t *testing.T) {
	const serverID = int64(91)
	switchstate.FinishSwitch(serverID)
	t.Cleanup(func() { switchstate.FinishSwitch(serverID) })
	if err := switchstate.BeginSwitch(serverID, 5); err != nil {
		t.Fatal(err)
	}
	if err := switchstate.RegisterConnection(serverID, 4, 99); !errors.Is(err, switchstate.ErrGenerationSuperseded) {
		t.Fatalf("RegisterConnection old gen = %v", err)
	}
	if got := switchstate.ActiveConnectionCount(serverID); got != 0 {
		t.Fatalf("active participants = %d, want 0", got)
	}
}
