package models

import (
	"fmt"
	"net"
)

type ClientState struct {
	Authenticated     bool
	SelectedFolder    string
	SelectedMailboxID int64 // Database ID of selected mailbox
	// ReadOnly is true when the active selection was opened with EXAMINE
	// (RFC 3501 read-only mode). The selected mailbox then rejects all
	// state-changing commands (STORE/EXPUNGE/...) and CLOSE must not expunge
	// \Deleted messages. A SELECT selection leaves this false (read-write).
	ReadOnly bool
	Conn     net.Conn
	Username string // Local part of the email address (before @)
	Email    string // Full email address from IDP (username@domain)
	UserID   int64  // Deprecated: kept for backward-compatible tests
	DomainID int64  // Deprecated: kept for backward-compatible tests
	// Mailbox state tracking for NOOP and other commands
	LastMessageCount int   // Last known message count in selected folder
	LastRecentCount  int   // Last known recent (unseen) message count
	UIDValidity      int64 // UID validity for selected mailbox
	UIDNext          int64 // Next UID for selected mailbox
}

// HasSelection reports whether the session is in the Selected state.
func (s *ClientState) HasSelection() bool {
	return s != nil && s.SelectedMailboxID != 0
}

// SelectionMode returns the IMAP selection mode token for the current selection.
// It is used in the tagged SELECT/EXAMINE completion response.
func (s *ClientState) SelectionMode() string {
	if s != nil && s.ReadOnly {
		return "READ-ONLY"
	}
	return "READ-WRITE"
}

// ReadOnlyRejection returns the tagged NO response that a state-changing
// command must send when the active mailbox was opened with EXAMINE. It returns
// an empty string for a read-write (SELECT) selection or when no selection is
// active; callers perform their own Selected-state check first.
func ReadOnlyRejection(tag string, state *ClientState) string {
	if state != nil && state.ReadOnly {
		return fmt.Sprintf("%s NO [READ-ONLY] Mailbox is selected read-only via EXAMINE", tag)
	}
	return ""
}
