package selection

import (
	"database/sql"
	"fmt"
	"log"
	"net"
	"strings"

	"raven/internal/blobstorage"
	"raven/internal/db"
	"raven/internal/models"
)

// ServerDeps defines the dependencies that selection handlers need from the server
type ServerDeps interface {
	SendResponse(conn net.Conn, response string)
	GetUserDB(email string) (*sql.DB, error)
	GetS3Storage() *blobstorage.S3BlobStorage
}

func resolveStateEmail(state *models.ClientState) string {
	if state.Email != "" {
		return state.Email
	}
	if state.Username == "" {
		return ""
	}
	if strings.Contains(state.Username, "@") {
		return state.Username
	}
	return state.Username + "@localhost"
}

// clearSelectionState drops every piece of per-mailbox session state so the
// session is back in the authenticated (no mailbox selected) state.
// Authentication identity fields are intentionally left untouched.
func clearSelectionState(state *models.ClientState) {
	state.SelectedFolder = ""
	state.SelectedMailboxID = 0
	state.ReadOnly = false
	state.LastMessageCount = 0
	state.LastRecentCount = 0
	state.UIDValidity = 0
	state.UIDNext = 0
}

// applySelectionState installs a fully resolved mailbox view. All fields are
// set together so the selected folder, access mode, UIDVALIDITY/UIDNEXT and
// counts can never describe different mailboxes.
func applySelectionState(state *models.ClientState, folder string, mailboxID, uidValidity, uidNext int64, messageCount, recentCount int, readOnly bool) {
	state.SelectedFolder = folder
	state.SelectedMailboxID = mailboxID
	state.ReadOnly = readOnly
	state.UIDValidity = uidValidity
	state.UIDNext = uidNext
	state.LastMessageCount = messageCount
	state.LastRecentCount = recentCount
}

// expungeDeletedMessages permanently removes every message carrying the
// \Deleted flag from the mailbox. It is the cleanup performed by CLOSE in a
// read-write session and by the implicit close when switching away from a
// read-write selection. Message content outside the mailbox link is retained
// (only the message_mailbox association row is removed).
func expungeDeletedMessages(userDB *sql.DB, mailboxID int64) (int64, error) {
	result, err := userDB.Exec(`
		DELETE FROM message_mailbox
		WHERE mailbox_id = ? AND flags LIKE '%\Deleted%'
	`, mailboxID)
	if err != nil {
		return 0, err
	}
	removed, _ := result.RowsAffected()
	return removed, nil
}

// closeActiveSelection implements the CLOSE/implicit-CLOSE state transition.
//
// In a read-write selection all \Deleted messages are removed (RFC 3501
// 6.4.2). In a read-only selection opened with EXAMINE the mailbox is never
// modified, matching the requirement that CLOSE in an EXAMINE session neither
// deletes mail nor reports an error. The selection state is always cleared
// afterwards; cleanup errors are returned to the caller for logging but do
// not prevent returning to the authenticated state.
func closeActiveSelection(deps ServerDeps, state *models.ClientState) (int64, error) {
	var removed int64
	var cleanupErr error

	if !state.ReadOnly && state.SelectedMailboxID != 0 {
		userDB, err := deps.GetUserDB(resolveStateEmail(state))
		if err != nil {
			cleanupErr = err
		} else {
			removed, cleanupErr = expungeDeletedMessages(userDB, state.SelectedMailboxID)
		}
	}

	clearSelectionState(state)
	return removed, cleanupErr
}

// normalizeMailboxName applies the protocol-level case rules for mailbox names
// used in lookups. INBOX is case-insensitive (RFC 3501); all other names keep
// their exact spelling.
func normalizeMailboxName(name string) string {
	if strings.EqualFold(name, "INBOX") {
		return "INBOX"
	}
	return name
}

// ===== SELECT / EXAMINE =====

func HandleSelect(deps ServerDeps, conn net.Conn, tag string, parts []string, state *models.ClientState) {
	if !state.Authenticated {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Please authenticate first", tag))
		return
	}

	if len(parts) < 3 {
		cmd := strings.ToUpper(parts[1])
		deps.SendResponse(conn, fmt.Sprintf("%s BAD %s requires folder name", tag, cmd))
		return
	}

	cmd := strings.ToUpper(parts[1])
	isExamine := (cmd == "EXAMINE")
	requestedFolder := strings.Trim(parts[2], "\"")
	mailboxName := normalizeMailboxName(requestedFolder)
	stateEmail := resolveStateEmail(state)

	targetDB, err := deps.GetUserDB(stateEmail)
	if err != nil {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Database error", tag))
		return
	}

	// Resolve the target mailbox and every piece of its view BEFORE touching
	// the session state. A failed SELECT/EXAMINE must leave the previously
	// selected mailbox (if any) and its mode intact.
	mailboxID, err := db.GetMailboxByNamePerUser(targetDB, mailboxName)
	if err != nil {
		deps.SendResponse(conn, fmt.Sprintf("%s NO [TRYCREATE] Mailbox does not exist", tag))
		return
	}

	// Get mailbox info (UID validity and next UID)
	uidValidity, uidNext, err := db.GetMailboxInfoPerUser(targetDB, mailboxID)
	if err != nil {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Server error: cannot get mailbox info", tag))
		return
	}

	// Get message count using new schema
	count, err := db.GetMessageCountPerUser(targetDB, mailboxID)
	if err != nil {
		count = 0
	}

	// Get recent count using the actual \Recent flag, not unseen messages.
	recent, err := db.GetRecentCountPerUser(targetDB, mailboxID)
	if err != nil {
		recent = 0
	}

	// Get the first unseen message sequence number (RFC 3501 requirement).
	// The sequence view is defined by UID order within this mailbox.
	var unseenSeqNum int
	query := `
		SELECT seq_num FROM (
			SELECT ROW_NUMBER() OVER (ORDER BY uid ASC) as seq_num, flags
			FROM message_mailbox
			WHERE mailbox_id = ?
		) WHERE flags IS NULL OR flags NOT LIKE '%\Seen%'
		ORDER BY seq_num ASC
		LIMIT 1
	`
	err = targetDB.QueryRow(query, mailboxID).Scan(&unseenSeqNum)
	hasUnseen := (err == nil && unseenSeqNum > 0)

	// Selecting a mailbox while another is already selected performs the
	// equivalent of CLOSE first (RFC 3501 §6.3.1): a read-write previous
	// selection is expunged of \Deleted messages, while a previous EXAMINE
	// (read-only) selection is left untouched. This must happen before the new
	// view is installed so the session never mixes two mailboxes' state.
	if state.SelectedMailboxID != 0 {
		if _, closeErr := closeActiveSelection(deps, state); closeErr != nil {
			log.Printf("SELECT %s: implicit close of previous mailbox failed: %v", tag, closeErr)
		}
	}

	// Atomically install the new mailbox view, including the access mode that
	// distinguishes SELECT (read-write) from EXAMINE (read-only).
	applySelectionState(state, mailboxName, mailboxID, uidValidity, uidNext, count, recent, isExamine)

	// Send REQUIRED untagged responses in the correct order per RFC 3501
	// For SELECT: FLAGS, EXISTS, RECENT
	// For EXAMINE: EXISTS, RECENT, then FLAGS (per RFC 3501 example)
	if !isExamine {
		deps.SendResponse(conn, "* FLAGS (\\Answered \\Flagged \\Deleted \\Seen \\Draft)")
	}
	deps.SendResponse(conn, fmt.Sprintf("* %d EXISTS", count))
	deps.SendResponse(conn, fmt.Sprintf("* %d RECENT", recent))

	// Send REQUIRED OK untagged responses
	if hasUnseen {
		deps.SendResponse(conn, fmt.Sprintf("* OK [UNSEEN %d] Message %d is first unseen", unseenSeqNum, unseenSeqNum))
	}
	deps.SendResponse(conn, fmt.Sprintf("* OK [UIDVALIDITY %d] UIDs valid", uidValidity))
	deps.SendResponse(conn, fmt.Sprintf("* OK [UIDNEXT %d] Predicted next UID", uidNext))

	// FLAGS for EXAMINE comes after OK untagged responses
	if isExamine {
		deps.SendResponse(conn, "* FLAGS (\\Answered \\Flagged \\Deleted \\Seen \\Draft)")
	}

	// PERMANENTFLAGS: Empty for EXAMINE (read-only), full for SELECT
	if isExamine {
		deps.SendResponse(conn, "* OK [PERMANENTFLAGS ()] No permanent flags permitted")
	} else {
		deps.SendResponse(conn, "* OK [PERMANENTFLAGS (\\Answered \\Flagged \\Deleted \\Seen \\Draft \\*)] Limited")
	}

	// Send tagged completion response with the matching access mode
	if isExamine {
		deps.SendResponse(conn, fmt.Sprintf("%s OK [READ-ONLY] EXAMINE completed", tag))
	} else {
		deps.SendResponse(conn, fmt.Sprintf("%s OK [READ-WRITE] SELECT completed", tag))
	}
}

// ===== CLOSE =====

func HandleClose(deps ServerDeps, conn net.Conn, tag string, state *models.ClientState) {
	// CLOSE command requires authentication
	if !state.Authenticated {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Please authenticate first", tag))
		return
	}

	// CLOSE command requires a selected mailbox (Selected state)
	// Per RFC 3501: CLOSE is only valid in Selected state
	if state.SelectedMailboxID == 0 {
		deps.SendResponse(conn, fmt.Sprintf("%s NO No mailbox selected", tag))
		return
	}

	// CLOSE permanently removes all messages with \Deleted flag from the
	// currently selected mailbox in a read-write (SELECT) session, then
	// returns to authenticated state. No untagged EXPUNGE responses are sent
	// (unlike the EXPUNGE command).
	//
	// In a read-only session entered via EXAMINE, closeActiveSelection skips
	// all deletion: \Deleted messages are preserved and CLOSE still succeeds.
	if removed, err := closeActiveSelection(deps, state); err != nil {
		// Per RFC 3501 CLOSE completes and returns to the authenticated state;
		// a cleanup failure is logged but must not surface as a protocol error.
		log.Printf("CLOSE %s: expunge cleanup failed: %v", tag, err)
	} else if removed > 0 {
		log.Printf("CLOSE %s: expunged %d \\Deleted message(s)", tag, removed)
	}

	// Always complete successfully per RFC 3501
	deps.SendResponse(conn, fmt.Sprintf("%s OK CLOSE completed", tag))
}

// ===== UNSELECT =====

func HandleUnselect(deps ServerDeps, conn net.Conn, tag string, state *models.ClientState) {
	if !state.Authenticated {
		deps.SendResponse(conn, fmt.Sprintf("%s NO Please authenticate first", tag))
		return
	}

	if state.SelectedMailboxID == 0 {
		deps.SendResponse(conn, fmt.Sprintf("%s NO No folder selected", tag))
		return
	}

	// UNSELECT only leaves the Selected state (RFC 3691). It never expunges
	// or otherwise modifies messages, regardless of the selection mode.
	clearSelectionState(state)
	deps.SendResponse(conn, fmt.Sprintf("%s OK UNSELECT completed", tag))
}
