package selection_test

import (
	"database/sql"
	"strings"
	"testing"

	"raven/internal/models"
	"raven/internal/server"
)

// TestSelection_EXAMINE_TracksReadOnly verifies that EXAMINE installs
// read-only mode in the session state while SELECT installs read-write.
func TestSelection_EXAMINE_TracksReadOnly(t *testing.T) {
	srv, cleanup := server.SetupTestServer(t)
	defer cleanup()
	database := server.GetDatabaseFromServer(srv)

	user := "ro-mode"
	userID := server.CreateTestUser(t, database, user)
	server.InsertTestMail(t, database, user, "Subject", "sender@test.com", user+"@localhost", "INBOX")
	inboxID, err := server.GetMailboxID(t, database, userID, "INBOX")
	if err != nil {
		t.Fatalf("get INBOX: %v", err)
	}

	state := &models.ClientState{Authenticated: true, UserID: userID, Username: user}

	conn := server.NewMockConn()
	srv.HandleExamine(conn, "E001", []string{"E001", "EXAMINE", "INBOX"}, state)
	resp := conn.GetWrittenData()

	if !strings.Contains(resp, "E001 OK [READ-ONLY] EXAMINE completed") {
		t.Fatalf("expected READ-ONLY completion, got: %s", resp)
	}
	if !state.ReadOnly {
		t.Error("state.ReadOnly must be true after EXAMINE")
	}
	if state.SelectedMailboxID != inboxID {
		t.Errorf("SelectedMailboxID = %d, want %d", state.SelectedMailboxID, inboxID)
	}
	if state.SelectedFolder != "INBOX" {
		t.Errorf("SelectedFolder = %q, want INBOX", state.SelectedFolder)
	}
	if state.UIDValidity == 0 || state.UIDNext == 0 {
		t.Errorf("UID view must be populated: validity=%d next=%d", state.UIDValidity, state.UIDNext)
	}
	if state.SelectionMode() != "READ-ONLY" {
		t.Errorf("SelectionMode() = %q, want READ-ONLY", state.SelectionMode())
	}

	// A fresh SELECT flips the mode back to read-write.
	conn2 := server.NewMockConn()
	srv.HandleSelect(conn2, "S001", []string{"S001", "SELECT", "INBOX"}, state)
	resp2 := conn2.GetWrittenData()
	if !strings.Contains(resp2, "S001 OK [READ-WRITE] SELECT completed") {
		t.Fatalf("expected READ-WRITE completion, got: %s", resp2)
	}
	if state.ReadOnly {
		t.Error("state.ReadOnly must be false after SELECT")
	}
	if state.SelectionMode() != "READ-WRITE" {
		t.Errorf("SelectionMode() = %q, want READ-WRITE", state.SelectionMode())
	}
}

// TestSelection_CloseInExamine_PreservesDeleted is the core read-only CLOSE
// requirement: \Deleted mail stays in the mailbox and CLOSE answers OK.
func TestSelection_CloseInExamine_PreservesDeleted(t *testing.T) {
	srv, cleanup := server.SetupTestServer(t)
	defer cleanup()
	database := server.GetDatabaseFromServer(srv)

	user := "ro-close"
	userID := server.CreateTestUser(t, database, user)
	msg1 := server.InsertTestMail(t, database, user, "M1", "s@x.com", user+"@localhost", "INBOX")
	server.InsertTestMail(t, database, user, "M2", "s@x.com", user+"@localhost", "INBOX")
	msg3 := server.InsertTestMail(t, database, user, "M3", "s@x.com", user+"@localhost", "INBOX")
	inboxID, _ := server.GetMailboxID(t, database, userID, "INBOX")
	userDB := server.GetUserDBByID(t, database, userID)

	if _, err := userDB.Exec(`UPDATE message_mailbox SET flags = '\Deleted' WHERE message_id = ? AND mailbox_id = ?`, msg1, inboxID); err != nil {
		t.Fatalf("mark msg1 deleted: %v", err)
	}
	if _, err := userDB.Exec(`UPDATE message_mailbox SET flags = '\Deleted' WHERE message_id = ? AND mailbox_id = ?`, msg3, inboxID); err != nil {
		t.Fatalf("mark msg3 deleted: %v", err)
	}

	state := &models.ClientState{Authenticated: true, UserID: userID, Username: user}
	selConn := server.NewMockConn()
	srv.HandleExamine(selConn, "E010", []string{"E010", "EXAMINE", "INBOX"}, state)
	if !state.ReadOnly {
		t.Fatal("EXAMINE should set ReadOnly")
	}

	closeConn := server.NewMockConn()
	srv.HandleClose(closeConn, "C010", state)
	resp := closeConn.GetWrittenData()

	if !strings.Contains(resp, "C010 OK CLOSE completed") {
		t.Errorf("EXAMINE CLOSE must complete OK, got: %s", resp)
	}
	if strings.Contains(resp, "C010 BAD") || strings.Contains(resp, "C010 NO") {
		t.Errorf("EXAMINE CLOSE must not error, got: %s", resp)
	}
	if state.SelectedMailboxID != 0 || state.SelectedFolder != "" || state.ReadOnly {
		t.Errorf("CLOSE must reset selection state: id=%d folder=%q readOnly=%v",
			state.SelectedMailboxID, state.SelectedFolder, state.ReadOnly)
	}
	if !state.Authenticated {
		t.Error("session must remain authenticated after CLOSE")
	}

	var total, deleted int
	if err := userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ?`, inboxID).Scan(&total); err != nil {
		t.Fatalf("count total: %v", err)
	}
	if err := userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ? AND flags LIKE '%\Deleted%'`, inboxID).Scan(&deleted); err != nil {
		t.Fatalf("count deleted: %v", err)
	}
	if total != 3 {
		t.Errorf("EXAMINE CLOSE must not remove any mail: total=%d, want 3", total)
	}
	if deleted != 2 {
		t.Errorf("EXAMINE CLOSE must preserve \\Deleted flags: deleted=%d, want 2", deleted)
	}
}

// TestSelection_CloseInSelect_ExpungesDeleted verifies the legacy read-write
// CLOSE cleanup semantics still work and the session returns to authenticated.
func TestSelection_CloseInSelect_ExpungesDeleted(t *testing.T) {
	srv, cleanup := server.SetupTestServer(t)
	defer cleanup()
	database := server.GetDatabaseFromServer(srv)

	user := "rw-close"
	userID := server.CreateTestUser(t, database, user)
	msg1 := server.InsertTestMail(t, database, user, "M1", "s@x.com", user+"@localhost", "INBOX")
	server.InsertTestMail(t, database, user, "M2", "s@x.com", user+"@localhost", "INBOX")
	msg3 := server.InsertTestMail(t, database, user, "M3", "s@x.com", user+"@localhost", "INBOX")
	inboxID, _ := server.GetMailboxID(t, database, userID, "INBOX")
	userDB := server.GetUserDBByID(t, database, userID)

	_, _ = userDB.Exec(`UPDATE message_mailbox SET flags = '\Deleted' WHERE message_id = ? AND mailbox_id = ?`, msg1, inboxID)
	_, _ = userDB.Exec(`UPDATE message_mailbox SET flags = '\Deleted' WHERE message_id = ? AND mailbox_id = ?`, msg3, inboxID)

	state := &models.ClientState{Authenticated: true, UserID: userID, Username: user}
	srv.HandleSelect(server.NewMockConn(), "S020", []string{"S020", "SELECT", "INBOX"}, state)
	if state.ReadOnly {
		t.Fatal("SELECT must be read-write")
	}

	conn := server.NewMockConn()
	srv.HandleClose(conn, "C020", state)
	resp := conn.GetWrittenData()
	if !strings.Contains(resp, "C020 OK CLOSE completed") {
		t.Fatalf("SELECT CLOSE must complete OK, got: %s", resp)
	}
	if strings.Contains(resp, "EXPUNGE") {
		t.Errorf("CLOSE must not emit EXPUNGE untagged responses, got: %s", resp)
	}
	if state.SelectedMailboxID != 0 || state.ReadOnly {
		t.Errorf("CLOSE must clear selection/mode: id=%d readOnly=%v", state.SelectedMailboxID, state.ReadOnly)
	}

	var total, deleted int
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ?`, inboxID).Scan(&total)
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ? AND flags LIKE '%\Deleted%'`, inboxID).Scan(&deleted)
	if total != 1 {
		t.Errorf("rw CLOSE should expunge 2 deleted messages: total=%d, want 1", total)
	}
	if deleted != 0 {
		t.Errorf("no \\Deleted messages should remain after rw CLOSE: got %d", deleted)
	}
}

// TestSelection_Unselect_DoesNotExpunge verifies UNSELECT only leaves the
// selected state and keeps every message (including \Deleted ones).
func TestSelection_Unselect_DoesNotExpunge(t *testing.T) {
	srv, cleanup := server.SetupTestServer(t)
	defer cleanup()
	database := server.GetDatabaseFromServer(srv)

	user := "unselect-user"
	userID := server.CreateTestUser(t, database, user)
	msg1 := server.InsertTestMail(t, database, user, "M1", "s@x.com", user+"@localhost", "INBOX")
	server.InsertTestMail(t, database, user, "M2", "s@x.com", user+"@localhost", "INBOX")
	inboxID, _ := server.GetMailboxID(t, database, userID, "INBOX")
	userDB := server.GetUserDBByID(t, database, userID)
	_, _ = userDB.Exec(`UPDATE message_mailbox SET flags = '\Deleted' WHERE message_id = ? AND mailbox_id = ?`, msg1, inboxID)

	state := &models.ClientState{Authenticated: true, UserID: userID, Username: user}
	srv.HandleSelect(server.NewMockConn(), "S030", []string{"S030", "SELECT", "INBOX"}, state)

	conn := server.NewMockConn()
	srv.HandleUnselect(conn, "U030", state)
	resp := conn.GetWrittenData()
	if !strings.Contains(resp, "U030 OK UNSELECT completed") {
		t.Fatalf("UNSELECT must complete OK, got: %s", resp)
	}
	if strings.Contains(resp, "EXPUNGE") {
		t.Errorf("UNSELECT must not emit EXPUNGE responses, got: %s", resp)
	}
	if state.SelectedMailboxID != 0 || state.ReadOnly {
		t.Errorf("UNSELECT must clear selection/mode: id=%d readOnly=%v", state.SelectedMailboxID, state.ReadOnly)
	}

	var total, deleted int
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ?`, inboxID).Scan(&total)
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ? AND flags LIKE '%\Deleted%'`, inboxID).Scan(&deleted)
	if total != 2 {
		t.Errorf("UNSELECT must keep all messages: total=%d, want 2", total)
	}
	if deleted != 1 {
		t.Errorf("UNSELECT must keep \\Deleted flags: deleted=%d, want 1", deleted)
	}

	// After UNSELECT, FETCH must refuse because no mailbox is selected rather
	// than touching the old view.
	fetchConn := server.NewMockConn()
	srv.HandleFetch(fetchConn, "F030", []string{"F030", "FETCH", "1", "FLAGS"}, state)
	fetchResp := fetchConn.GetWrittenData()
	if !strings.Contains(fetchResp, "F030 NO No folder selected") {
		t.Errorf("FETCH after UNSELECT must report no folder selected, got: %s", fetchResp)
	}
}

// TestSelection_FailedSelectKeepsPreviousView ensures a failed SELECT/EXAMINE
// does not mutate the active mailbox or its read-only mode.
func TestSelection_FailedSelectKeepsPreviousView(t *testing.T) {
	srv, cleanup := server.SetupTestServer(t)
	defer cleanup()
	database := server.GetDatabaseFromServer(srv)

	user := "failed-select"
	userID := server.CreateTestUser(t, database, user)
	server.InsertTestMail(t, database, user, "M1", "s@x.com", user+"@localhost", "INBOX")
	inboxID, _ := server.GetMailboxID(t, database, userID, "INBOX")

	state := &models.ClientState{Authenticated: true, UserID: userID, Username: user}
	srv.HandleSelect(server.NewMockConn(), "S040", []string{"S040", "SELECT", "INBOX"}, state)
	if state.SelectedMailboxID != inboxID {
		t.Fatalf("setup select failed: id=%d", state.SelectedMailboxID)
	}

	// Failed switch to a missing mailbox in read-write mode.
	bad := server.NewMockConn()
	srv.HandleSelect(bad, "S041", []string{"S041", "SELECT", "NoSuchMailbox"}, state)
	if resp := bad.GetWrittenData(); !strings.Contains(resp, "S041 NO [TRYCREATE]") {
		t.Errorf("expected TRYCREATE NO, got: %s", resp)
	}
	if state.SelectedMailboxID != inboxID || state.SelectedFolder != "INBOX" || state.ReadOnly {
		t.Errorf("failed SELECT must preserve rw INBOX view: id=%d folder=%q ro=%v",
			state.SelectedMailboxID, state.SelectedFolder, state.ReadOnly)
	}

	// Move to a read-only EXAMINE of INBOX, then fail another EXAMINE: the
	// read-only INBOX view must survive.
	srv.HandleExamine(server.NewMockConn(), "E042", []string{"E042", "EXAMINE", "INBOX"}, state)
	if !state.ReadOnly {
		t.Fatal("EXAMINE should set read-only")
	}
	bad2 := server.NewMockConn()
	srv.HandleExamine(bad2, "E043", []string{"E043", "EXAMINE", "Missing"}, state)
	if resp := bad2.GetWrittenData(); !strings.Contains(resp, "E043 NO [TRYCREATE]") {
		t.Errorf("expected TRYCREATE NO for bad EXAMINE, got: %s", resp)
	}
	if state.SelectedMailboxID != inboxID || !state.ReadOnly || state.SelectedFolder != "INBOX" {
		t.Errorf("failed EXAMINE must preserve read-only INBOX view: id=%d folder=%q ro=%v",
			state.SelectedMailboxID, state.SelectedFolder, state.ReadOnly)
	}
}

// TestSelection_SwitchMailbox_ImplicitCloseExpungesOldReadWrite verifies the
// RFC 3501 implicit-CLOSE on switching: the old read-write mailbox's
// \Deleted mail is cleaned, the new view is installed wholesale.
func TestSelection_SwitchMailbox_ImplicitCloseExpungesOldReadWrite(t *testing.T) {
	srv, cleanup := server.SetupTestServer(t)
	defer cleanup()
	database := server.GetDatabaseFromServer(srv)

	user := "switch-user"
	userID := server.CreateTestUser(t, database, user)
	inboxDeleted := server.InsertTestMail(t, database, user, "Inbox Deleted", "s@x.com", user+"@localhost", "INBOX")
	server.InsertTestMail(t, database, user, "Inbox Keep", "s@x.com", user+"@localhost", "INBOX")
	server.InsertTestMail(t, database, user, "Sent One", "s@x.com", user+"@localhost", "Sent")
	server.InsertTestMail(t, database, user, "Sent Two", "s@x.com", user+"@localhost", "Sent")

	inboxID, _ := server.GetMailboxID(t, database, userID, "INBOX")
	sentID, _ := server.GetMailboxID(t, database, userID, "Sent")
	userDB := server.GetUserDBByID(t, database, userID)
	_, _ = userDB.Exec(`UPDATE message_mailbox SET flags = '\Deleted' WHERE message_id = ? AND mailbox_id = ?`, inboxDeleted, inboxID)

	state := &models.ClientState{Authenticated: true, UserID: userID, Username: user}
	srv.HandleSelect(server.NewMockConn(), "S050", []string{"S050", "SELECT", "INBOX"}, state)

	switchConn := server.NewMockConn()
	srv.HandleSelect(switchConn, "S051", []string{"S051", "SELECT", "Sent"}, state)
	resp := switchConn.GetWrittenData()
	if !strings.Contains(resp, "* 2 EXISTS") {
		t.Errorf("new selection should report Sent's 2 messages, got: %s", resp)
	}
	if !strings.Contains(resp, "S051 OK [READ-WRITE] SELECT completed") {
		t.Errorf("switch SELECT should complete read-write, got: %s", resp)
	}
	if state.SelectedMailboxID != sentID || state.SelectedFolder != "Sent" || state.ReadOnly {
		t.Errorf("state must describe Sent rw view: id=%d (want %d) folder=%q ro=%v",
			state.SelectedMailboxID, sentID, state.SelectedFolder, state.ReadOnly)
	}

	var inboxCount, inboxDeletedCount, sentCount int
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ?`, inboxID).Scan(&inboxCount)
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ? AND flags LIKE '%\Deleted%'`, inboxID).Scan(&inboxDeletedCount)
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ?`, sentID).Scan(&sentCount)
	if inboxCount != 1 || inboxDeletedCount != 0 {
		t.Errorf("implicit close should expunge old INBOX deleted mail: count=%d deleted=%d", inboxCount, inboxDeletedCount)
	}
	if sentCount != 2 {
		t.Errorf("Sent must be untouched by the switch: count=%d, want 2", sentCount)
	}
}

// TestSelection_ReadOnlyRejectsMutatingCommands ensures STORE/EXPUNGE (and
// their UID variants) are refused in an EXAMINE session and change nothing.
func TestSelection_ReadOnlyRejectsMutatingCommands(t *testing.T) {
	srv, cleanup := server.SetupTestServer(t)
	defer cleanup()
	database := server.GetDatabaseFromServer(srv)

	user := "ro-mutate"
	userID := server.CreateTestUser(t, database, user)
	msgID := server.InsertTestMail(t, database, user, "M1", "s@x.com", user+"@localhost", "INBOX")
	inboxID, _ := server.GetMailboxID(t, database, userID, "INBOX")
	userDB := server.GetUserDBByID(t, database, userID)

	state := &models.ClientState{Authenticated: true, UserID: userID, Username: user}
	srv.HandleExamine(server.NewMockConn(), "E060", []string{"E060", "EXAMINE", "INBOX"}, state)

	storeConn := server.NewMockConn()
	srv.HandleStore(storeConn, "ST061", []string{"ST061", "STORE", "1", "+FLAGS", `(\Seen)`}, state)
	if resp := storeConn.GetWrittenData(); !strings.Contains(resp, "ST061 NO [READ-ONLY]") {
		t.Errorf("STORE in EXAMINE must be rejected with NO [READ-ONLY], got: %s", resp)
	}

	expConn := server.NewMockConn()
	srv.HandleExpunge(expConn, "EX062", state)
	if resp := expConn.GetWrittenData(); !strings.Contains(resp, "EX062 NO [READ-ONLY]") {
		t.Errorf("EXPUNGE in EXAMINE must be rejected with NO [READ-ONLY], got: %s", resp)
	}

	uidStoreConn := server.NewMockConn()
	srv.HandleUID(uidStoreConn, "US063", []string{"US063", "UID", "STORE", "1", "+FLAGS", `(\Seen)`}, state)
	if resp := uidStoreConn.GetWrittenData(); !strings.Contains(resp, "US063 NO [READ-ONLY]") {
		t.Errorf("UID STORE in EXAMINE must be rejected with NO [READ-ONLY], got: %s", resp)
	}

	uidExpConn := server.NewMockConn()
	srv.HandleUID(uidExpConn, "UE064", []string{"UE064", "UID", "EXPUNGE", "1"}, state)
	if resp := uidExpConn.GetWrittenData(); !strings.Contains(resp, "UE064 NO [READ-ONLY]") {
		t.Errorf("UID EXPUNGE in EXAMINE must be rejected with NO [READ-ONLY], got: %s", resp)
	}

	// Nothing must have been persisted.
	var flags sql.NullString
	err := userDB.QueryRow(`SELECT flags FROM message_mailbox WHERE message_id = ? AND mailbox_id = ?`, msgID, inboxID).Scan(&flags)
	if err != nil {
		t.Fatalf("query flags: %v", err)
	}
	if strings.Contains(flags.String, `\Seen`) {
		t.Errorf("read-only session must not persist flag changes, flags=%q", flags.String)
	}
	var count int
	_ = userDB.QueryRow(`SELECT COUNT(*) FROM message_mailbox WHERE mailbox_id = ?`, inboxID).Scan(&count)
	if count != 1 {
		t.Errorf("read-only EXPUNGE must not remove messages: count=%d", count)
	}
}
