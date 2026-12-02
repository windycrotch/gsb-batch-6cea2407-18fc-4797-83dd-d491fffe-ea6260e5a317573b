// Package selectionview_test is an isolated acceptance suite for the
// SELECT/EXAMINE/CLOSE/UNSELECT session-state contract and FETCH view
// consistency. It lives in its own directory so its helpers never collide
// with the package-e2e tests in the parent directory.
package selectionview_test

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	he2e "raven/test/e2e/helpers"
	"raven/test/helpers"
)

// This file drives a real Raven IMAP server over TCP with a small literal-aware
// client and exercises the session-state / FETCH-view contracts from the task:
//
//   - EXAMINE opens a read-only session; CLOSE in that session keeps \Deleted
//     mail and answers OK; mutating commands are refused.
//   - SELECT (read-write) CLOSE expunges \Deleted mail and returns to the
//     authenticated state (subsequent FETCH says no folder selected).
//   - UNSELECT leaves the selected state without deleting anything.
//   - Switching mailboxes makes FETCH resolve against the new mailbox's
//     sequence/UID/content view.
//   - Malformed sequence sets get a tagged BAD with zero FETCH results;
//     non-existent UIDs are silently skipped.
//   - Concurrent append/delete from other connections never makes one FETCH
//     pair a sequence number with the wrong UID/content.

// e2eIMAP is a minimal IMAP client sufficient for the acceptance scenarios.
// It upgrades to STARTTLS (the test server requires TLS before LOGIN) and
// reads line-oriented responses; FETCH literals only add extra lines, which
// the block parser reassembles.
type e2eIMAP struct {
	conn   net.Conn
	r      *bufio.Reader
	tagSeq int
}

func dialE2EIMAPAddr(addr, user string) (*e2eIMAP, error) {
	raw, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	c := &e2eIMAP{conn: raw, r: bufio.NewReader(raw)}

	if _, err := c.readLine(); err != nil { // server greeting
		_ = raw.Close()
		return nil, fmt.Errorf("greeting: %w", err)
	}
	if _, err := c.command("STARTTLS"); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("STARTTLS: %w", err)
	}
	tlsConn := tls.Client(raw, &tls.Config{
		InsecureSkipVerify: true, // #nosec G402 -- test harness with self-signed cert
		MinVersion:         tls.VersionTLS12,
		ServerName:         "localhost",
	})
	if err := tlsConn.Handshake(); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("TLS handshake: %w", err)
	}
	c.conn = tlsConn
	c.r = bufio.NewReader(tlsConn)

	lines, err := c.command("LOGIN " + user + " password123")
	if err != nil {
		_ = c.close()
		return nil, fmt.Errorf("LOGIN: %w", err)
	}
	if !taggedIsOK(lines) {
		_ = c.close()
		return nil, fmt.Errorf("LOGIN rejected: %v", lines)
	}
	return c, nil
}

func mustDialE2EIMAP(t *testing.T, addr, user string) *e2eIMAP {
	t.Helper()
	c, err := dialE2EIMAPAddr(addr, user)
	if err != nil {
		t.Fatalf("connect IMAP as %s: %v", user, err)
	}
	return c
}

func (c *e2eIMAP) close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

func (c *e2eIMAP) readLine() (string, error) {
	// Per-line deadline so a stalled peer fails the test with a clear error
	// instead of hanging until the outer go-test timeout.
	_ = c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	line, err := c.r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// command sends a tagged command and returns all response lines through the
// tagged completion line.
func (c *e2eIMAP) command(cmd string) ([]string, error) {
	c.tagSeq++
	tag := fmt.Sprintf("Z%04d", c.tagSeq)
	if _, err := c.conn.Write([]byte(tag + " " + cmd + "\r\n")); err != nil {
		return nil, err
	}
	return c.readResponse(tag)
}

func (c *e2eIMAP) readResponse(tag string) ([]string, error) {
	var lines []string
	for {
		line, err := c.readLine()
		if err != nil {
			return lines, err
		}
		lines = append(lines, line)
		if strings.HasPrefix(line, tag+" ") {
			return lines, nil
		}
	}
}

// appendMessage performs a synchronizing-literal APPEND and returns the full
// response lines. The message is normalized to CRLF and its exact byte length
// is advertised in the literal marker.
func (c *e2eIMAP) appendMessage(mailbox, msg string) ([]string, error) {
	c.tagSeq++
	tag := fmt.Sprintf("Z%04d", c.tagSeq)
	msgCRLF := strings.ReplaceAll(msg, "\r\n", "\n")
	msgCRLF = strings.ReplaceAll(msgCRLF, "\n", "\r\n")

	if _, err := c.conn.Write([]byte(fmt.Sprintf("%s APPEND %s {%d}\r\n", tag, mailbox, len(msgCRLF)))); err != nil {
		return nil, err
	}
	cont, err := c.readLine()
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(cont, "+") {
		return nil, fmt.Errorf("expected literal continuation, got %q", cont)
	}
	if _, err := c.conn.Write([]byte(msgCRLF)); err != nil {
		return nil, err
	}
	if _, err := c.conn.Write([]byte("\r\n")); err != nil {
		return nil, err
	}
	return c.readResponse(tag)
}

func taggedLine(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func taggedIsOK(lines []string) bool {
	last := taggedLine(lines)
	fields := strings.Fields(last)
	return len(fields) >= 2 && strings.EqualFold(fields[1], "OK")
}

func taggedStatus(lines []string) string {
	fields := strings.Fields(taggedLine(lines))
	if len(fields) >= 2 {
		return strings.ToUpper(fields[1])
	}
	return ""
}

// fetchBlock is one reassembled untagged FETCH response.
type fetchBlock struct {
	seq     int
	uid     int
	flags   string
	subject string
	raw     string
}

var (
	fetchHeaderRe = regexp.MustCompile(`^\* (\d+) FETCH \((.*)$`)
	fetchUIDRe    = regexp.MustCompile(`\bUID (\d+)`)
	fetchFlagsRe  = regexp.MustCompile(`\bFLAGS \(([^)]*)\)`)
	fetchSubjRe   = regexp.MustCompile(`(?i)Subject:\s*([^\r\n]+)`)
)

func parseFetchBlocks(lines []string) []fetchBlock {
	var blocks []fetchBlock
	var cur *fetchBlock
	var curLines []string
	flush := func() {
		if cur == nil {
			return
		}
		raw := strings.Join(curLines, "\n")
		cur.raw = raw
		if m := fetchUIDRe.FindStringSubmatch(raw); len(m) == 2 {
			cur.uid, _ = strconv.Atoi(m[1])
		}
		if m := fetchFlagsRe.FindStringSubmatch(raw); len(m) == 2 {
			cur.flags = strings.TrimSpace(m[1])
		}
		if m := fetchSubjRe.FindStringSubmatch(raw); len(m) == 2 {
			cur.subject = strings.TrimSpace(m[1])
		}
		blocks = append(blocks, *cur)
	}
	for _, line := range lines {
		if m := fetchHeaderRe.FindStringSubmatch(line); len(m) == 3 {
			flush()
			seq, _ := strconv.Atoi(m[1])
			cur = &fetchBlock{seq: seq}
			curLines = []string{line}
			continue
		}
		if cur != nil {
			curLines = append(curLines, line)
		}
	}
	flush()
	return blocks
}

func (c *e2eIMAP) mustFetch(t *testing.T, seq, items string) []fetchBlock {
	t.Helper()
	lines, err := c.command(fmt.Sprintf("FETCH %s %s", seq, items))
	if err != nil {
		t.Fatalf("FETCH %s %s: %v", seq, items, err)
	}
	if !taggedIsOK(lines) {
		t.Fatalf("FETCH %s %s not OK: %v", seq, items, lines)
	}
	return parseFetchBlocks(lines)
}

func appendMarkerMail(t *testing.T, c *e2eIMAP, user, mailbox, subject, body string) {
	t.Helper()
	msg := helpers.BuildSimpleEmail("sender@ext.com", user, subject, body)
	lines, err := c.appendMessage(mailbox, msg)
	if err != nil {
		t.Fatalf("APPEND %s %s: %v", mailbox, subject, err)
	}
	if !taggedIsOK(lines) {
		t.Fatalf("APPEND %s %s rejected: %v", mailbox, subject, lines)
	}
}

// TestE2E_SelectionStateAndFetchViewConsistency is the acceptance suite for
// SELECT/EXAMINE/CLOSE/UNSELECT state coherence and FETCH view consistency.
func TestE2E_SelectionStateAndFetchViewConsistency(t *testing.T) {
	env := &he2e.Env{}
	env.Start(t)
	defer env.Stop()
	defer env.Teardown()

	fetchItems := "(UID FLAGS BODY[HEADER.FIELDS (SUBJECT)])"

	// 1) EXAMINE read-only session: CLOSE keeps \Deleted mail and is OK;
	//    mutating commands are refused; a later read-write CLOSE cleans up.
	t.Run("EXAMINE_CLOSE_PreservesDeleted", func(t *testing.T) {
		user := "roclose@example.com"
		helpers.CreateTestUser(t, env.DB.DBManager, user)

		setup := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = setup.close() }()
		for i, subj := range []string{"ROCLOSE-ONE", "ROCLOSE-TWO", "ROCLOSE-THREE"} {
			appendMarkerMail(t, setup, user, "INBOX", subj, fmt.Sprintf("roclose body %d", i))
		}

		marker := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = marker.close() }()
		if lines, err := marker.command("SELECT INBOX"); err != nil || !taggedIsOK(lines) {
			t.Fatalf("marker SELECT: err=%v lines=%v", err, lines)
		}
		for _, seq := range []string{"1", "3"} {
			lines, err := marker.command(fmt.Sprintf("STORE %s +FLAGS (\\Deleted)", seq))
			if err != nil || !taggedIsOK(lines) {
				t.Fatalf("marker STORE deleted %s: err=%v lines=%v", seq, err, lines)
			}
		}

		ro := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = ro.close() }()
		lines, err := ro.command("EXAMINE INBOX")
		if err != nil {
			t.Fatalf("EXAMINE: %v", err)
		}
		if !strings.Contains(taggedLine(lines), "[READ-ONLY]") {
			t.Fatalf("EXAMINE completion must advertise READ-ONLY: %v", lines)
		}

		// Read-only sessions must not accept writable semantics.
		lines, err = ro.command(`STORE 2 +FLAGS (\Seen)`)
		if err != nil {
			t.Fatalf("STORE in EXAMINE transport error: %v", err)
		}
		if status := taggedStatus(lines); status != "NO" || !strings.Contains(taggedLine(lines), "[READ-ONLY]") {
			t.Fatalf("STORE in EXAMINE must be NO [READ-ONLY], got: %v", lines)
		}

		// CLOSE in the read-only session must succeed and must not delete.
		lines, err = ro.command("CLOSE")
		if err != nil {
			t.Fatalf("EXAMINE CLOSE transport error: %v", err)
		}
		if !taggedIsOK(lines) {
			t.Fatalf("EXAMINE CLOSE must answer OK without error: %v", lines)
		}

		// A fresh connection sees all three messages; the \Deleted flags set by
		// the other (read-write) connection are still present.
		verify := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = verify.close() }()
		sel, err := verify.command("SELECT INBOX")
		if err != nil || !taggedIsOK(sel) {
			t.Fatalf("verify SELECT: %v %v", err, sel)
		}
		if !strings.Contains(strings.Join(sel, "\n"), "* 3 EXISTS") {
			t.Fatalf("expected 3 EXISTS after EXAMINE CLOSE, got: %v", sel)
		}
		blocks := verify.mustFetch(t, "1:3", fetchItems)
		if len(blocks) != 3 {
			t.Fatalf("expected 3 FETCH blocks, got %d: %+v", len(blocks), blocks)
		}
		wantSubjects := []string{"ROCLOSE-ONE", "ROCLOSE-TWO", "ROCLOSE-THREE"}
		for i, b := range blocks {
			if b.seq != i+1 {
				t.Errorf("block %d has seq %d", i, b.seq)
			}
			if b.subject != wantSubjects[i] {
				t.Errorf("seq %d subject = %q, want %q (raw: %s)", b.seq, b.subject, wantSubjects[i], b.raw)
			}
		}
		if !strings.Contains(blocks[0].flags, `\Deleted`) || !strings.Contains(blocks[2].flags, `\Deleted`) {
			t.Errorf("messages 1 and 3 must still carry \\Deleted: %q %q", blocks[0].flags, blocks[2].flags)
		}
		if strings.Contains(blocks[1].flags, `\Seen`) {
			t.Errorf("rejected STORE in EXAMINE must not persist \\Seen: %q", blocks[1].flags)
		}

		// The original read-write session still performs its CLOSE cleanup.
		lines, err = marker.command("CLOSE")
		if err != nil || !taggedIsOK(lines) {
			t.Fatalf("rw marker CLOSE: err=%v lines=%v", err, lines)
		}

		after := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = after.close() }()
		sel, _ = after.command("SELECT INBOX")
		if !strings.Contains(strings.Join(sel, "\n"), "* 1 EXISTS") {
			t.Fatalf("rw CLOSE should leave exactly 1 message, got: %v", sel)
		}
		remaining := after.mustFetch(t, "1:*", "(UID FLAGS BODY[HEADER.FIELDS (SUBJECT)])")
		if len(remaining) != 1 || remaining[0].subject != "ROCLOSE-TWO" || remaining[0].uid != 2 {
			t.Fatalf("expected only ROCLOSE-TWO (UID 2), got %+v", remaining)
		}
	})

	// 2) Read-write SELECT CLOSE expunges and returns to the authenticated
	//    state: FETCH on the same connection then reports no folder selected.
	t.Run("SELECT_CLOSE_CleansAndReturnsAuthenticated", func(t *testing.T) {
		user := "rwclose@example.com"
		helpers.CreateTestUser(t, env.DB.DBManager, user)
		c := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = c.close() }()
		appendMarkerMail(t, c, user, "INBOX", "RWCLOSE-A", "a")
		appendMarkerMail(t, c, user, "INBOX", "RWCLOSE-B", "b")

		if lines, err := c.command("SELECT INBOX"); err != nil || !strings.Contains(taggedLine(lines), "[READ-WRITE]") {
			t.Fatalf("SELECT INBOX: err=%v lines=%v", err, lines)
		}
		if lines, err := c.command(`STORE 1 +FLAGS (\Deleted)`); err != nil || !taggedIsOK(lines) {
			t.Fatalf("STORE deleted: %v %v", err, lines)
		}
		if lines, err := c.command("CLOSE"); err != nil || !taggedIsOK(lines) {
			t.Fatalf("CLOSE: err=%v lines=%v", err, lines)
		}

		// Same connection is now authenticated but has no selected mailbox.
		lines, err := c.command("FETCH 1 (FLAGS)")
		if err != nil {
			t.Fatalf("FETCH after CLOSE transport: %v", err)
		}
		if status := taggedStatus(lines); status != "NO" || !strings.Contains(taggedLine(lines), "No folder selected") {
			t.Fatalf("FETCH after CLOSE must be NO No folder selected, got: %v", lines)
		}

		v := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = v.close() }()
		if _, err := v.command("SELECT INBOX"); err != nil {
			t.Fatalf("reselect: %v", err)
		}
		blocks := v.mustFetch(t, "1:*", fetchItems)
		if len(blocks) != 1 || blocks[0].subject != "RWCLOSE-B" {
			t.Fatalf("rw CLOSE must remove RWCLOSE-A and keep RWCLOSE-B: %+v", blocks)
		}
	})

	// 3) UNSELECT only exits selection state; messages and \Deleted flags stay.
	t.Run("UNSELECT_KeepsMessages", func(t *testing.T) {
		user := "unsel@example.com"
		helpers.CreateTestUser(t, env.DB.DBManager, user)
		c := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = c.close() }()
		appendMarkerMail(t, c, user, "INBOX", "UNSEL-ONE", "a")
		appendMarkerMail(t, c, user, "INBOX", "UNSEL-TWO", "b")

		if _, err := c.command("SELECT INBOX"); err != nil {
			t.Fatalf("SELECT: %v", err)
		}
		if lines, err := c.command(`STORE 1 +FLAGS (\Deleted)`); err != nil || !taggedIsOK(lines) {
			t.Fatalf("STORE: %v %v", err, lines)
		}
		if lines, err := c.command("UNSELECT"); err != nil || !taggedIsOK(lines) {
			t.Fatalf("UNSELECT: err=%v lines=%v", err, lines)
		}
		lines, err := c.command("FETCH 1 (FLAGS)")
		if err != nil {
			t.Fatalf("FETCH after UNSELECT transport: %v", err)
		}
		if !strings.Contains(taggedLine(lines), "NO No folder selected") {
			t.Fatalf("FETCH after UNSELECT must report no folder, got: %v", lines)
		}

		v := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = v.close() }()
		sel, _ := v.command("SELECT INBOX")
		if !strings.Contains(strings.Join(sel, "\n"), "* 2 EXISTS") {
			t.Fatalf("UNSELECT must keep both messages: %v", sel)
		}
		blocks := v.mustFetch(t, "1:2", fetchItems)
		if len(blocks) != 2 {
			t.Fatalf("expected 2 blocks, got %+v", blocks)
		}
		if blocks[0].subject != "UNSEL-ONE" || blocks[1].subject != "UNSEL-TWO" {
			t.Fatalf("subject/seq mapping wrong: %+v", blocks)
		}
		if !strings.Contains(blocks[0].flags, `\Deleted`) {
			t.Errorf("UNSELECT must preserve \\Deleted on message 1: flags=%q", blocks[0].flags)
		}
	})

	// 4) Switching mailboxes replaces the whole sequence/UID/content view.
	t.Run("SwitchMailbox_FETCHViewUpdates", func(t *testing.T) {
		user := "switchview@example.com"
		helpers.CreateTestUser(t, env.DB.DBManager, user)
		c := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = c.close() }()

		appendMarkerMail(t, c, user, "INBOX", "VIEW-INBOX-1", "inbox body 1")
		appendMarkerMail(t, c, user, "INBOX", "VIEW-INBOX-2", "inbox body 2")
		if lines, err := c.command("CREATE Archive"); err != nil || !taggedIsOK(lines) {
			t.Fatalf("CREATE Archive: err=%v lines=%v", err, lines)
		}
		appendMarkerMail(t, c, user, "Archive", "VIEW-ARCHIVE-1", "archive body 1")
		appendMarkerMail(t, c, user, "Archive", "VIEW-ARCHIVE-2", "archive body 2")

		if lines, err := c.command("SELECT INBOX"); err != nil || !taggedIsOK(lines) {
			t.Fatalf("SELECT INBOX: %v %v", err, lines)
		}
		inboxBlocks := c.mustFetch(t, "1:2", fetchItems)
		if len(inboxBlocks) != 2 || inboxBlocks[0].subject != "VIEW-INBOX-1" || inboxBlocks[1].subject != "VIEW-INBOX-2" {
			t.Fatalf("INBOX view wrong: %+v", inboxBlocks)
		}
		if inboxBlocks[0].uid != 1 || inboxBlocks[1].uid != 2 {
			t.Fatalf("INBOX UIDs wrong: %+v", inboxBlocks)
		}

		// Switch to Archive: the old INBOX sequence/UID view must not survive.
		sel, err := c.command("SELECT Archive")
		if err != nil {
			t.Fatalf("SELECT Archive: %v", err)
		}
		if !strings.Contains(strings.Join(sel, "\n"), "* 2 EXISTS") || !strings.Contains(taggedLine(sel), "[READ-WRITE]") {
			t.Fatalf("SELECT Archive response wrong: %v", sel)
		}
		archiveBlocks := c.mustFetch(t, "1:2", fetchItems)
		if len(archiveBlocks) != 2 {
			t.Fatalf("Archive fetch returned %d blocks: %+v", len(archiveBlocks), archiveBlocks)
		}
		for i, b := range archiveBlocks {
			if b.seq != i+1 {
				t.Errorf("Archive block %d seq=%d", i, b.seq)
			}
			want := fmt.Sprintf("VIEW-ARCHIVE-%d", i+1)
			if b.subject != want {
				t.Errorf("Archive seq %d subject=%q want %q (raw: %s)", b.seq, b.subject, want, b.raw)
			}
			if b.uid != i+1 { // separate UID space per mailbox
				t.Errorf("Archive seq %d UID=%d want %d", b.seq, b.uid, i+1)
			}
			if strings.Contains(b.raw, "VIEW-INBOX") {
				t.Errorf("Archive FETCH block leaks INBOX content: %s", b.raw)
			}
		}

		// Switch back: INBOX view is served again.
		if _, err := c.command("SELECT INBOX"); err != nil {
			t.Fatalf("re-SELECT INBOX: %v", err)
		}
		back := c.mustFetch(t, "1", fetchItems)
		if len(back) != 1 || back[0].subject != "VIEW-INBOX-1" || back[0].uid != 1 {
			t.Fatalf("switching back to INBOX must restore its view: %+v", back)
		}
	})

	// 5) Malformed sequence sets -> tagged BAD with no FETCH output; the session
	//    stays usable. Non-existent UIDs are silently skipped.
	t.Run("BadSequenceSet_BAD_NoHalfResults_UIDSkip", func(t *testing.T) {
		user := "badseq@example.com"
		helpers.CreateTestUser(t, env.DB.DBManager, user)
		c := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = c.close() }()
		appendMarkerMail(t, c, user, "INBOX", "BADSEQ-ONE", "body")
		if _, err := c.command("SELECT INBOX"); err != nil {
			t.Fatalf("SELECT: %v", err)
		}

		badSets := []string{"abc", "0", "1:", "1,,2", ",", "1:2:3", "-1", "1,", "*:", "1:99999999999999999999"}
		for _, seq := range badSets {
			lines, err := c.command(fmt.Sprintf("FETCH %s (FLAGS)", seq))
			if err != nil {
				t.Fatalf("FETCH %s transport: %v", seq, err)
			}
			if status := taggedStatus(lines); status != "BAD" {
				t.Errorf("sequence %q: want tagged BAD, got %s (%v)", seq, status, lines)
				continue
			}
			for _, l := range lines {
				if strings.HasPrefix(l, "* ") && strings.Contains(l, "FETCH") {
					t.Errorf("sequence %q produced a half result: %v", seq, lines)
					break
				}
			}
		}

		// The connection remains healthy after the BAD storms.
		blocks := c.mustFetch(t, "1", "(UID FLAGS)")
		if len(blocks) != 1 || blocks[0].uid != 1 {
			t.Fatalf("valid FETCH after BAD sets failed: %+v", blocks)
		}

		// Non-existent UIDs are silently skipped with OK and no FETCH blocks.
		lines, err := c.command("UID FETCH 999999 (UID FLAGS)")
		if err != nil {
			t.Fatalf("UID FETCH missing transport: %v", err)
		}
		if !taggedIsOK(lines) {
			t.Errorf("UID FETCH of missing UID must be OK: %v", lines)
		}
		if got := parseFetchBlocks(lines); len(got) != 0 {
			t.Errorf("missing UID must be silently skipped, got blocks %+v", got)
		}

		// A mixed UID set returns only the existing UID.
		lines, err = c.command("UID FETCH 1,999999 (UID FLAGS)")
		if err != nil {
			t.Fatalf("UID FETCH mixed transport: %v", err)
		}
		if !taggedIsOK(lines) {
			t.Errorf("mixed UID FETCH must be OK: %v", lines)
		}
		got := parseFetchBlocks(lines)
		if len(got) != 1 || got[0].uid != 1 {
			t.Errorf("mixed UID set must return only UID 1, got %+v", got)
		}
	})

	// 6) Concurrency: other connections append and delete while this connection
	//    issues FETCH 1:*; every response must be internally self-consistent.
	t.Run("ConcurrentAppendDelete_FETCHSelfConsistent", func(t *testing.T) {
		user := "concview@example.com"
		helpers.CreateTestUser(t, env.DB.DBManager, user)

		setup := mustDialE2EIMAP(t, env.IMAP.Address, user)
		for i := 0; i < 5; i++ {
			appendMarkerMail(t, setup, user, "INBOX", fmt.Sprintf("CONC-BASE-%02d", i),
				fmt.Sprintf("base body marker CONCBASE%02d", i))
		}
		_ = setup.close()

		reader := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = reader.close() }()
		if lines, err := reader.command("SELECT INBOX"); err != nil || !taggedIsOK(lines) {
			t.Fatalf("reader SELECT: %v %v", err, lines)
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup
		var appendSeq int64

		// Writer A: a separate connection appends uniquely marked messages.
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dialE2EIMAPAddr(env.IMAP.Address, user)
			if err != nil {
				t.Errorf("appender dial: %v", err)
				return
			}
			defer func() { _ = c.close() }()
			for {
				select {
				case <-stop:
					return
				default:
				}
				n := atomic.AddInt64(&appendSeq, 1)
				subject := fmt.Sprintf("CONC-APP-%04d", n)
				msg := helpers.BuildSimpleEmail("sender@ext.com", user, subject, fmt.Sprintf("append body marker CONCAP%04d", n))
				lines, err := c.appendMessage("INBOX", msg)
				if err != nil || !taggedIsOK(lines) {
					t.Errorf("concurrent APPEND %s failed: err=%v lines=%v", subject, err, lines)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()

		// Writer B: a separate connection repeatedly marks the current first
		// message \Deleted and CLOSEs (real delete + view shift).
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dialE2EIMAPAddr(env.IMAP.Address, user)
			if err != nil {
				t.Errorf("deleter dial: %v", err)
				return
			}
			defer func() { _ = c.close() }()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if lines, err := c.command("SELECT INBOX"); err != nil || !taggedIsOK(lines) {
					t.Errorf("deleter SELECT: err=%v lines=%v", err, lines)
					return
				}
				storeLines, err := c.command(`STORE 1 +FLAGS (\Deleted)`)
				if err != nil {
					t.Errorf("deleter STORE transport: %v", err)
					return
				}
				if !taggedIsOK(storeLines) {
					// Under churn the mailbox can be empty at this instant
					// (prior cycles expunged everything; the appender has not
					// added more yet), so STORE 1 resolves to an empty view and
					// the server answers BAD. That is expected concurrency, not
					// a fault; leave the selection and retry next cycle (the
					// next SELECT also exercises implicit close).
					if status := taggedStatus(storeLines); status != "BAD" && status != "NO" {
						t.Errorf("deleter STORE unexpected response: %v", storeLines)
						return
					}
				} else if lines, err := c.command("CLOSE"); err != nil || !taggedIsOK(lines) {
					t.Errorf("deleter CLOSE: err=%v lines=%v", err, lines)
					return
				}
				time.Sleep(40 * time.Millisecond)
			}
		}()

		// Reader: hammer FETCH 1:* and validate every block's identity chain.
		for iter := 0; iter < 12; iter++ {
			lines, err := reader.command(`FETCH 1:* (UID FLAGS BODY[HEADER.FIELDS (SUBJECT)])`)
			if err != nil {
				t.Fatalf("concurrent reader FETCH transport: %v", err)
			}
			if !taggedIsOK(lines) {
				t.Fatalf("concurrent reader FETCH not OK: %v", lines)
			}
			blocks := parseFetchBlocks(lines)
			if len(blocks) == 0 {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			for i, b := range blocks {
				if b.seq != i+1 {
					t.Errorf("iter %d: sequence misalignment: block index %d reports seq %d (blocks: %+v)", iter, i, b.seq, blocks)
				}
				if b.uid <= 0 {
					t.Errorf("iter %d: seq %d missing UID: %+v", iter, b.seq, b)
				}
				if !strings.HasPrefix(b.subject, "CONC-") {
					t.Errorf("iter %d: seq %d UID %d has mismatched/unknown subject %q", iter, b.seq, b.uid, b.subject)
				}
			}
			for i := 1; i < len(blocks); i++ {
				if blocks[i].uid <= blocks[i-1].uid {
					t.Errorf("iter %d: UIDs not strictly increasing with sequence: %+v", iter, blocks)
				}
			}

			// Independent UID->subject view on the same connection: every
			// sequence-FETCH block whose UID still exists must agree on the
			// subject, proving content is never attached to the wrong slot.
			uidLines, err := reader.command(`UID FETCH 1:* (UID BODY[HEADER.FIELDS (SUBJECT)])`)
			if err != nil {
				t.Fatalf("cross-check UID FETCH transport: %v", err)
			}
			uidBlocks := parseFetchBlocks(uidLines)
			uidSubject := make(map[int]string, len(uidBlocks))
			for _, ub := range uidBlocks {
				uidSubject[ub.uid] = ub.subject
			}
			for _, b := range blocks {
				if want, ok := uidSubject[b.uid]; ok && want != b.subject {
					t.Errorf("CONTENT MISMATCH iter %d seq %d UID %d: sequence FETCH subject %q but UID FETCH subject %q",
						iter, b.seq, b.uid, b.subject, want)
				}
			}
			time.Sleep(20 * time.Millisecond)
		}

		close(stop)
		wg.Wait()

		// Quiescent final view must still be self-consistent.
		final := mustDialE2EIMAP(t, env.IMAP.Address, user)
		defer func() { _ = final.close() }()
		if _, err := final.command("SELECT INBOX"); err != nil {
			t.Fatalf("final SELECT: %v", err)
		}
		blocks := final.mustFetch(t, "1:*", fetchItems)
		for i, b := range blocks {
			if b.seq != i+1 {
				t.Errorf("final: seq misalignment at %d: %+v", i, blocks)
			}
			if !strings.HasPrefix(b.subject, "CONC-") {
				t.Errorf("final: unexpected subject %q", b.subject)
			}
		}
		for i := 1; i < len(blocks); i++ {
			if blocks[i].uid <= blocks[i-1].uid {
				t.Errorf("final: UID order broken: %+v", blocks)
			}
		}
		t.Logf("concurrency view check completed with %d messages in final INBOX", len(blocks))
	})
}
