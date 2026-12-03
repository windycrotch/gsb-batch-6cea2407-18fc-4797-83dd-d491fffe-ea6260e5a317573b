//go:build integration

/*
	Copyright (C) 2024 - 2025  Pagefault Games

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU Affero General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU Affero General Public License for more details.

	You should have received a copy of the GNU Affero General Public License
	along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

// Package savedatasync_test MySQL integration suite. It runs the REAL HTTP
// handler entry points (api.SavedataHandlers registered on a real
// http.ServeMux served by httptest) against the production db.Store backed by
// a real MySQL 8 database. It verifies the SQL transaction rollback, the FOR
// UPDATE active session fence and concurrent switch upserts on the actual
// engine.
//
// Run with:
//
//	go test -tags=integration ./api/ -run TestMySQL -v
//
// Connection parameters default to the dedicated test container started on
// 127.0.0.1:13307 and can be overridden with ROGUESERVER_TEST_MYSQL_* env vars.
// The suite skips itself when the database is unreachable.
package savedatasync_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	_ "github.com/go-sql-driver/mysql"

	"github.com/pagefaultgames/rogueserver/api"
	"github.com/pagefaultgames/rogueserver/db"
)

func mysqlTestConfig() (user, pass, addr, name, dsn string) {
	user = envOr("ROGUESERVER_TEST_MYSQL_USER", "root")
	pass = envOr("ROGUESERVER_TEST_MYSQL_PASS", "roguetest")
	addr = envOr("ROGUESERVER_TEST_MYSQL_ADDR", "127.0.0.1:13307")
	name = envOr("ROGUESERVER_TEST_MYSQL_NAME", "rogue_test")
	dsn = fmt.Sprintf("%s:%s@tcp(%s)/%s?parseTime=true&multiStatements=false", user, pass, addr, name)
	return
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// setupMySQLIntegration creates the minimal schema, seeds one authenticated
// account and returns a raw database handle plus an HTTP test environment
// wired to the production store.
func setupMySQLIntegration(t *testing.T) (*sql.DB, *testEnv) {
	t.Helper()

	user, pass, addr, name, dsn := mysqlTestConfig()

	raw, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Skipf("open mysql: %v", err)
	}
	if err := raw.Ping(); err != nil {
		_ = raw.Close()
		t.Skipf("MySQL integration database unavailable at %s: %v", addr, err)
	}

	schema := []string{
		`CREATE TABLE IF NOT EXISTS accounts (
			uuid BINARY(16) NOT NULL PRIMARY KEY,
			username VARCHAR(16) UNIQUE NOT NULL,
			hash BINARY(32) NOT NULL,
			salt BINARY(16) NOT NULL,
			registered TIMESTAMP NOT NULL,
			lastLoggedIn TIMESTAMP DEFAULT NULL,
			lastActivity TIMESTAMP DEFAULT NULL,
			banned TINYINT(1) NOT NULL DEFAULT 0,
			trainerId SMALLINT(5) UNSIGNED DEFAULT 0,
			secretId SMALLINT(5) UNSIGNED DEFAULT 0,
			discordId VARCHAR(32) UNIQUE DEFAULT NULL,
			googleId VARCHAR(32) UNIQUE DEFAULT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			token BINARY(32) NOT NULL PRIMARY KEY,
			uuid BINARY(16) NOT NULL,
			expire TIMESTAMP DEFAULT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS accountStats (
			uuid BINARY(16) NOT NULL PRIMARY KEY,
			playTime INT(11) NOT NULL DEFAULT 0,
			battles INT(11) NOT NULL DEFAULT 0,
			classicSessionsPlayed INT(11) NOT NULL DEFAULT 0,
			sessionsWon INT(11) NOT NULL DEFAULT 0,
			highestEndlessWave INT(11) NOT NULL DEFAULT 0,
			highestLevel INT(11) NOT NULL DEFAULT 0,
			pokemonSeen INT(11) NOT NULL DEFAULT 0,
			pokemonDefeated INT(11) NOT NULL DEFAULT 0,
			pokemonCaught INT(11) NOT NULL DEFAULT 0,
			pokemonHatched INT(11) NOT NULL DEFAULT 0,
			eggsPulled INT(11) NOT NULL DEFAULT 0,
			regularVouchers INT(11) NOT NULL DEFAULT 0,
			plusVouchers INT(11) NOT NULL DEFAULT 0,
			premiumVouchers INT(11) NOT NULL DEFAULT 0,
			goldenVouchers INT(11) NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS sessionSaveData (
			uuid BINARY(16),
			slot TINYINT,
			data LONGBLOB,
			timestamp TIMESTAMP,
			PRIMARY KEY (uuid, slot)
		)`,
		`CREATE TABLE IF NOT EXISTS systemSaveData (
			uuid BINARY(16) PRIMARY KEY,
			data LONGBLOB,
			timestamp TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS activeClientSessions (
			uuid BINARY(16) NOT NULL PRIMARY KEY,
			clientSessionId VARCHAR(32) NOT NULL
		)`,
	}
	for _, q := range schema {
		if _, err := raw.Exec(q); err != nil {
			_ = raw.Close()
			t.Fatalf("create schema: %v\nquery: %s", err, q)
		}
	}

	// Clean slate for the fixed test identity.
	for _, q := range []string{
		"DROP TRIGGER IF EXISTS trg_inject_system_failure",
		"DELETE FROM activeClientSessions",
		"DELETE FROM systemSaveData",
		"DELETE FROM sessionSaveData",
		"DELETE FROM accountStats",
		"DELETE FROM sessions",
		"DELETE FROM accounts",
	} {
		if _, err := raw.Exec(q); err != nil {
			_ = raw.Close()
			t.Fatalf("cleanup: %v", err)
		}
	}

	// Seed the authenticated account + session token.
	if _, err := raw.Exec(
		"INSERT INTO accounts (uuid, username, hash, salt, registered, trainerId, secretId) VALUES (?, 'integuser', ?, ?, UTC_TIMESTAMP(), 1001, 2002)",
		testUUID, bytesRepeat(0x01, 32), bytesRepeat(0x02, 16),
	); err != nil {
		_ = raw.Close()
		t.Fatalf("seed account: %v", err)
	}
	if _, err := raw.Exec(
		"INSERT INTO sessions (token, uuid, expire) VALUES (?, ?, DATE_ADD(UTC_TIMESTAMP(), INTERVAL 1 HOUR))",
		testToken, testUUID,
	); err != nil {
		_ = raw.Close()
		t.Fatalf("seed session: %v", err)
	}

	if err := db.Init(user, pass, "tcp", addr, name); err != nil {
		_ = raw.Close()
		t.Fatalf("db.Init: %v", err)
	}

	mux := http.NewServeMux()
	api.NewSavedataHandlers(db.Store).RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = raw.Close() })

	return raw, &testEnv{server: server}
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func rawActiveSession(t *testing.T, raw *sql.DB) string {
	t.Helper()
	var id string
	err := raw.QueryRow("SELECT clientSessionId FROM activeClientSessions WHERE uuid = ?", testUUID).Scan(&id)
	if err == sql.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatalf("query active session: %v", err)
	}
	return id
}

func rawActiveRowCount(t *testing.T, raw *sql.DB) int {
	t.Helper()
	var count int
	if err := raw.QueryRow("SELECT COUNT(*) FROM activeClientSessions WHERE uuid = ?", testUUID).Scan(&count); err != nil {
		t.Fatalf("count active rows: %v", err)
	}
	return count
}

func rawPlayTime(t *testing.T, raw *sql.DB) float64 {
	t.Helper()
	var pt float64
	err := raw.QueryRow("SELECT playTime FROM accountStats WHERE uuid = ?", testUUID).Scan(&pt)
	if err == sql.ErrNoRows {
		return -1
	}
	if err != nil {
		t.Fatalf("query playTime: %v", err)
	}
	return pt
}

// TestMySQLIntegrationSyncLifecycle runs the four required scenarios against
// real MySQL through the real HTTP handlers.
func TestMySQLIntegrationSyncLifecycle(t *testing.T) {
	raw, env := setupMySQLIntegration(t)

	// 1) Normal sync success: both saves land and the first session claims
	//    the active slot.
	code, body := env.updateAll(t, "mysql-A", 0,
		systemFixture(100, testVersion, nil),
		sessionFixture("mysql-seed", 3))
	if code != http.StatusOK {
		t.Fatalf("success updateall = %d, body: %s", code, body)
	}
	if got := rawActiveSession(t, raw); got != "mysql-A" {
		t.Fatalf("active session after success = %q, want mysql-A", got)
	}
	if got := rawPlayTime(t, raw); got != 100 {
		t.Errorf("accountStats playTime = %v, want 100", got)
	}
	system := env.getSystem(t, "mysql-A")
	if got := playTimeOf(system); got != 100 {
		t.Errorf("system playTime via HTTP = %v, want 100", got)
	}
	session := env.getSession(t, 0, "mysql-A")
	if session.Seed != "mysql-seed" || session.WaveIndex != 3 {
		t.Errorf("session via HTTP = seed %q wave %d, want mysql-seed/3", session.Seed, session.WaveIndex)
	}

	// 2) Switch to mysql-B through the real verify entry point; the old
	//    mysql-A must be rejected with no writes.
	if code, rawBody := env.request(t, http.MethodGet, "/savedata/system/verify?clientSessionId=mysql-B", nil); code != http.StatusOK {
		t.Fatalf("verify switch = %d, body: %s", code, rawBody)
	}
	if got := rawActiveSession(t, raw); got != "mysql-B" {
		t.Fatalf("active after verify = %q, want mysql-B", got)
	}
	code, body = env.updateAll(t, "mysql-A", 0,
		systemFixture(999, testVersion, nil),
		sessionFixture("mysql-seed", 99))
	if code != http.StatusBadRequest || !strings.Contains(body, "not active") {
		t.Fatalf("old session sync = %d %s, want 400 not active", code, body)
	}
	if got := env.getSystem(t, "mysql-B"); playTimeOf(got) != 100 {
		t.Errorf("system changed after rejected sync: playTime = %v, want 100", playTimeOf(got))
	}
	if got := env.getSession(t, 0, "mysql-B"); got.WaveIndex != 3 {
		t.Errorf("session changed after rejected sync: wave = %d, want 3", got.WaveIndex)
	}

	// 3) Mid-write failure on the system insert (injected by a trigger): the
	//    transaction must roll the slot write and stats update back too.
	if _, err := raw.Exec(`CREATE TRIGGER trg_inject_system_failure
		BEFORE INSERT ON systemSaveData
		FOR EACH ROW
		BEGIN
			SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'injected mysql system failure';
		END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}

	code, body = env.updateAll(t, "mysql-B", 0,
		systemFixture(200, testVersion, nil),
		sessionFixture("mysql-seed", 9))
	if code != http.StatusInternalServerError {
		t.Fatalf("failing updateall = %d, want 500; body: %s", code, body)
	}
	if !strings.Contains(body, "injected mysql system failure") {
		t.Errorf("error body %q does not surface injected trigger failure", body)
	}

	if _, err := raw.Exec("DROP TRIGGER IF EXISTS trg_inject_system_failure"); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	if got := env.getSystem(t, "mysql-B"); playTimeOf(got) != 100 {
		t.Errorf("system after rolled-back failure: playTime = %v, want 100", playTimeOf(got))
	}
	if got := env.getSession(t, 0, "mysql-B"); got.WaveIndex != 3 {
		t.Errorf("session after rolled-back failure: wave = %d, want 3", got.WaveIndex)
	}
	if got := rawPlayTime(t, raw); got != 100 {
		t.Errorf("stats after rolled-back failure: playTime = %v, want 100", got)
	}

	// 4a) Concurrent switch upserts at the DB layer: exactly one row and one
	//     winning id.
	const switchers = 40
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < switchers; i++ {
		id := "mysql-C"
		if i%2 == 1 {
			id = "mysql-D"
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			<-start
			if err := db.Store.UpdateActiveSession(testUUID, id); err != nil {
				t.Errorf("concurrent UpdateActiveSession(%s): %v", id, err)
			}
		}(id)
	}
	close(start)
	wg.Wait()

	if count := rawActiveRowCount(t, raw); count != 1 {
		t.Errorf("activeClientSessions rows for account = %d, want exactly 1", count)
	}
	winner := rawActiveSession(t, raw)
	if winner != "mysql-C" && winner != "mysql-D" {
		t.Fatalf("concurrent switches settled on %q, want mysql-C/mysql-D", winner)
	}

	// Only the winner can sync through HTTP; the loser is fenced.
	for _, id := range []string{"mysql-C", "mysql-D"} {
		code, body := env.updateAll(t, id, 0,
			systemFixture(400, testVersion, nil),
			sessionFixture("mysql-seed", 30))
		if id == winner {
			if code != http.StatusOK {
				t.Fatalf("winner %s sync = %d, body: %s", id, code, body)
			}
		} else if code != http.StatusBadRequest || !strings.Contains(body, "not active") {
			t.Fatalf("loser %s sync = %d %s, want 400 not active", id, code, body)
		}
	}

	// 4b) Concurrent HTTP switch requests through the named entry points must
	//     also converge on a single active id.
	start = make(chan struct{})
	var swWg sync.WaitGroup
	endpoints := []string{
		"/savedata/system/verify?clientSessionId=%s",
		"/savedata/system/get?clientSessionId=%s",
		"/savedata/session/get?slot=0&clientSessionId=%s",
	}
	for i := 0; i < 30; i++ {
		id := "mysql-E"
		if i%2 == 1 {
			id = "mysql-F"
		}
		path := fmt.Sprintf(endpoints[i%len(endpoints)], id)
		swWg.Add(1)
		go func(path string) {
			defer swWg.Done()
			<-start
			if c, b := env.request(t, http.MethodGet, path, nil); c != http.StatusOK {
				t.Errorf("concurrent switch %s = %d body: %s", path, c, b)
			}
		}(path)
	}
	close(start)
	swWg.Wait()

	httpWinner := rawActiveSession(t, raw)
	if httpWinner != "mysql-E" && httpWinner != "mysql-F" {
		t.Fatalf("HTTP concurrent switches settled on %q, want mysql-E/mysql-F", httpWinner)
	}
	if count := rawActiveRowCount(t, raw); count != 1 {
		t.Errorf("active rows after HTTP switches = %d, want 1", count)
	}

	// Concurrent sync burst: winner requests all commit, loser requests all
	// rejected, and the active value never changes.
	const burst = 12
	start = make(chan struct{})
	var burstWg sync.WaitGroup
	var resultMu sync.Mutex
	results := make([]struct {
		id   string
		code int
	}, 0, burst*2)
	loser := "mysql-E"
	if httpWinner == "mysql-E" {
		loser = "mysql-F"
	}
	for i := 0; i < burst; i++ {
		for _, id := range []string{httpWinner, loser} {
			burstWg.Add(1)
			go func(id string) {
				defer burstWg.Done()
				<-start
				c, _ := env.updateAll(t, id, 0,
					systemFixture(500, testVersion, nil),
					sessionFixture("mysql-seed", 40))
				resultMu.Lock()
				results = append(results, struct {
					id   string
					code int
				}{id: id, code: c})
				resultMu.Unlock()
			}(id)
		}
	}
	close(start)
	burstWg.Wait()

	winnerOK, loserRejected := 0, 0
	for _, result := range results {
		if result.id == httpWinner && result.code == http.StatusOK {
			winnerOK++
		}
		if result.id == loser && result.code == http.StatusBadRequest {
			loserRejected++
		}
	}
	if winnerOK != burst {
		t.Errorf("MySQL burst: %d/%d winner (%s) syncs succeeded", winnerOK, burst, httpWinner)
	}
	if loserRejected != burst {
		t.Errorf("MySQL burst: %d/%d loser (%s) syncs rejected", loserRejected, burst, loser)
	}

	if got := rawActiveSession(t, raw); got != httpWinner {
		t.Fatalf("active changed during burst to %q, want %q", got, httpWinner)
	}
	if code, body := env.updateAll(t, httpWinner, 0,
		systemFixture(501, testVersion, nil),
		sessionFixture("mysql-seed", 41)); code != http.StatusOK {
		t.Errorf("winner post-burst sync = %d body: %s", code, body)
	}
	if code, body := env.updateAll(t, loser, 0,
		systemFixture(501, testVersion, nil),
		sessionFixture("mysql-seed", 41)); code != http.StatusBadRequest {
		t.Errorf("loser post-burst sync = %d body: %s, want 400", code, body)
	}
}
