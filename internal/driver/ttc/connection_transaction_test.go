/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, permission is hereby granted to any
** person obtaining a copy of this software, associated documentation and/or data
** (collectively the "Software"), free of charge and under any and all copyright
** rights in the Software, and any and all patent rights owned or freely
** licensable by each licensor hereunder covering either (i) the unmodified
** Software as contributed to or provided by such licensor, or (ii) the Larger
** Works (as defined below), to deal in both
**
** (a) the Software, and
** (b) any piece of software and/or hardware listed in the lrgrwrks.txt file if
** one is included with the Software (each a "Larger Work" to which the Software
** is contributed by such licensors),
**
** without restriction, including without limitation the rights to copy, create
** derivative works of, display, perform, and distribute the Software and make,
** use, sell, offer for sale, import, export, have made, and have sold the
** Software and the Larger Work(s), and to sublicense the foregoing rights on
** either these or other terms.
**
** This license is subject to the following condition:
** The above copyright notice and either this complete permission notice or at
** a minimum a reference to the UPL must be included in all copies or
** substantial portions of the Software.
**
** THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
** IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
** FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
** AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
** LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
** OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
** SOFTWARE.
 */

package ttc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// assertDeferredTransactionStart verifies BeginTx queues one OTXSE start as a
// TTIPFN piggyback, encodes opts in its flags, and does not read a response yet.
func assertDeferredTransactionStart(t *testing.T, streamer *mockStreamer, opts driver.TxOptions) {
	t.Helper()
	if streamer.pushedMsg.Len() != 1 {
		t.Fatalf("BeginTx pushed %d messages, want 1", streamer.pushedMsg.Len())
	}
	if streamer.pullCalled {
		t.Fatal("BeginTx should not pull a response for a deferred start")
	}

	msg := streamer.pushedMsg.Front().Value.(*common.Message[common.MessageType])
	otxse, ok := (*msg).(*tTIOtxse)
	if !ok {
		t.Fatalf("BeginTx message = %T, want *tTIOtxse", *msg)
	}
	if otxse.GetMsgCode() != TTIPFN {
		t.Fatalf("BeginTx message code = %v, want TTIPFN", otxse.GetMsgCode())
	}
	if otxse.operation != otxseStart {
		t.Fatalf("OTXSE operation = %d, want %d", otxse.operation, otxseStart)
	}
	if otxse.flags != convertTxOptionsToFlags(opts) {
		t.Fatalf("OTXSE flags = %#x, want %#x", otxse.flags, convertTxOptionsToFlags(opts))
	}
}

// TestTransactionCommitSuccess verifies that BeginTx queues a deferred OTXSE
// start and that commit succeeds without unregistering before end-of-call status.
func TestTransactionCommitSuccess(t *testing.T) {
	t.Parallel()
	tests := []driver.TxOptions{
		{Isolation: driver.IsolationLevel(sql.LevelReadCommitted), ReadOnly: true},
		{Isolation: driver.IsolationLevel(sql.LevelReadCommitted)},
		{Isolation: driver.IsolationLevel(sql.LevelSerializable), ReadOnly: true},
		{Isolation: driver.IsolationLevel(sql.LevelSerializable)},
	}

	for _, opts := range tests {
		name := "read-write"
		if opts.ReadOnly {
			name = "read-only"
		}
		t.Run(name, func(t *testing.T) {
			streamer := &mockStreamer{pullMsg: &mockOer{}}
			conn := newTransactionTestConnection(streamer)

			tx, err := conn.BeginTx(context.Background(), opts)
			if err != nil {
				t.Fatalf("BeginTx returned error: %v", err)
			}
			assertDeferredTransactionStart(t, streamer, opts)

			streamer.pushedMsg.Init()
			if err := tx.Commit(); err != nil {
				t.Fatalf("Commit returned error: %v", err)
			}
			assertTransactionFunction(t, streamer, common.SB4(otxenCommit), k2cmdCommit)
			if !conn.shelf.isInTransaction() {
				t.Fatal("Commit without end-of-call status unregistered the transaction")
			}
		})
	}
}

// TestTransactionRollbackSuccess verifies that BeginTx queues a deferred OTXSE
// start and that rollback succeeds without unregistering before end-of-call status.
func TestTransactionRollbackSuccess(t *testing.T) {
	t.Parallel()
	tests := []driver.TxOptions{
		{Isolation: driver.IsolationLevel(sql.LevelReadCommitted), ReadOnly: true},
		{Isolation: driver.IsolationLevel(sql.LevelReadCommitted)},
		{Isolation: driver.IsolationLevel(sql.LevelSerializable), ReadOnly: true},
		{Isolation: driver.IsolationLevel(sql.LevelSerializable)},
	}

	for _, opts := range tests {
		name := "read-write"
		if opts.ReadOnly {
			name = "read-only"
		}
		t.Run(name, func(t *testing.T) {
			streamer := &mockStreamer{pullMsg: &mockOer{}}
			conn := newTransactionTestConnection(streamer)

			tx, err := conn.BeginTx(context.Background(), opts)
			if err != nil {
				t.Fatalf("BeginTx returned error: %v", err)
			}
			assertDeferredTransactionStart(t, streamer, opts)

			streamer.pushedMsg.Init()
			if err := tx.Rollback(); err != nil {
				t.Fatalf("Rollback returned error: %v", err)
			}
			assertTransactionFunction(t, streamer, common.SB4(otxenAbort), k2cmdAbort)
			if !conn.shelf.isInTransaction() {
				t.Fatal("Rollback without end-of-call status unregistered the transaction")
			}
		})
	}
}

// TestTransactionEndConsumesOTxEnRPA verifies that transaction end consumes
// OTXEN return parameters before reading the terminal status message.
func TestTransactionEndConsumesOTxEnRPA(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{
		pullMsgs: []common.Message[common.MessageType]{
			&ttiOTxEnRPA{outState: 1},
			&mockOer{},
		},
	}
	conn := newTransactionTestConnection(streamer)

	tx, err := conn.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx returned error: %v", err)
	}
	streamer.pushedMsg.Init()
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit returned error: %v", err)
	}
	if len(streamer.pullTypes) != 3 || streamer.pullTypes[0] != TTIRPA || streamer.pullTypes[1] != TTIOER || streamer.pullTypes[2] != TTISTA {
		t.Fatalf("OTXEN pull types = %v, want [TTIRPA TTIOER TTISTA]", streamer.pullTypes)
	}
}

// assertTransactionFunction verifies that one OTXEN transaction-end message
// was queued with the expected operation, input state, and zero flags.
func assertTransactionFunction(t *testing.T, streamer *mockStreamer, operation common.SB4, inState common.UB4) {
	t.Helper()
	if streamer.pushedMsg.Len() != 1 {
		t.Fatalf("transaction operation pushed %d messages, want 1", streamer.pushedMsg.Len())
	}
	msg := streamer.pushedMsg.Front().Value.(*common.Message[common.MessageType])
	otxen, ok := (*msg).(*tTIOtxen)
	if !ok {
		t.Fatalf("transaction operation message = %T, want *tTIOtxen", *msg)
	}
	if otxen.operation != operation {
		t.Fatalf("OTXEN operation = %d, want %d", otxen.operation, operation)
	}
	if otxen.inState != inState {
		t.Fatalf("OTXEN in-state = %d, want %d", otxen.inState, inState)
	}
	if otxen.flags != 0 {
		t.Fatalf("OTXEN transaction state change flags = %d, want 0", otxen.flags)
	}
}

// TestCallBeginTxTwice verifies that beginning a second transaction on the same
// connection returns an already-in-transaction error.
func TestCallBeginTxTwice(t *testing.T) {
	t.Parallel()
	mockNs := &mockNetworkSession{disconnectErr: nil, sleepDuration: 0}
	mockNs.disconnectCalls.Store(0)
	messageRegistry := NewRegistry[common.MessageType]()
	messageRegistry.Register(TTIOER, 1, newTTIoer)
	functionRegistry := NewRegistry[functionRegistryKey]()
	functionRegistry.Register(functionRegistryKey{messageType: TTIFUN, functionType: logOff}, 1, newLogOff)
	functionRegistry.Register(functionRegistryKey{messageType: TTIFUN, functionType: rollback}, 1, newRollback)
	functionRegistry.Register(functionRegistryKey{messageType: TTIFUN, functionType: oAll8}, 1, NewOall18)
	functionRegistry.Register(functionRegistryKey{messageType: TTIPFN, functionType: oTxSe}, 18, newOTxSePfn18)
	messageFactory := &SimpleFactory{ttcVersion: 18, msgregistry: messageRegistry, funcregistry: functionRegistry}
	mockStr := &mockStreamer{pullMsg: &mockOer{err: nil}}
	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageFactory(messageFactory).RegisterMessageStreamer(mockStr)

	conn := newTestConnection(shelf, nil, mockNs)

	// Clean error message so that connection close succeeds
	mockStr.pullMsg = &mockOer{}
	_, err := conn.BeginTx(context.Background(), driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadCommitted), ReadOnly: false})
	if err != nil {
		t.Fatalf("Unexpected error starting transaction %v", err)
	}

	_, err = conn.BeginTx(context.Background(), driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadCommitted), ReadOnly: false})
	if err == nil {
		t.Fatalf("Expected already in transaction error")
	}
	sqlErr, ok := err.(oracleErrors.SQLError)
	if !ok {
		t.Fatalf("Expected error to be OracleError")
	}
	if sqlErr.ErrorCode() != string(oracleErrors.AlreadyInTransaction) {
		t.Fatalf("Wrong error expected %s, but was %s", oracleErrors.AlreadyInTransaction, sqlErr.ErrorCode())
	}

}

// newTransactionTestConnection creates a connection with the message handlers
// needed by the transaction tests and the supplied streamer.
func newTransactionTestConnection(streamer *mockStreamer) *connection {
	messageRegistry := NewRegistry[common.MessageType]()
	messageRegistry.Register(TTIOER, 1, newTTIoer)
	functionRegistry := NewRegistry[functionRegistryKey]()
	functionRegistry.Register(functionRegistryKey{messageType: TTIFUN, functionType: oAll8}, 1, NewOall18)
	functionRegistry.Register(functionRegistryKey{messageType: TTIFUN, functionType: oTxEn}, 18, newOTxEn18)
	functionRegistry.Register(functionRegistryKey{messageType: TTIRPA, functionType: oTxEn}, 1, newOTxEnRPA)
	functionRegistry.Register(functionRegistryKey{messageType: TTIPFN, functionType: oTxSe}, 18, newOTxSePfn18)
	messageFactory := &SimpleFactory{ttcVersion: 18, msgregistry: messageRegistry, funcregistry: functionRegistry}
	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageFactory(messageFactory).RegisterMessageStreamer(streamer)
	return newTestConnection(shelf, nil, nil)
}

// transactionErrorCode verifies err is a transaction SQL error and returns its
// Oracle error code.
func transactionErrorCode(t *testing.T, err error) oracleErrors.ErrorCode {
	t.Helper()
	if err == nil {
		t.Fatal("expected transaction error, got nil")
	}
	sqlErr, ok := err.(oracleErrors.SQLError)
	if !ok {
		t.Fatalf("expected SQLError, got %T: %v", err, err)
	}
	return oracleErrors.ErrorCode(sqlErr.ErrorCode())
}

// TestConnectionBeginUsesDefaultIsolationLevel verifies that Begin queues a
// read-committed, read-write OTXSE start when no options are supplied.
func TestConnectionBeginUsesDefaultIsolationLevel(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{pullMsg: &mockOer{}}
	conn := newTransactionTestConnection(streamer)

	tx, err := conn.Begin()
	if err != nil {
		t.Fatalf("Begin returned error: %v", err)
	}
	assertDeferredTransactionStart(t, streamer, driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadCommitted)})
	if tx == nil {
		t.Fatal("Begin returned a nil transaction")
	}
}

// TestConnectionBeginTxRejectsUnsupportedIsolationLevel verifies that an
// unsupported isolation level is rejected without sending a setup message.
func TestConnectionBeginTxRejectsUnsupportedIsolationLevel(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{}
	conn := newTransactionTestConnection(streamer)

	_, err := conn.BeginTx(context.Background(), driver.TxOptions{Isolation: driver.IsolationLevel(12345)})
	if got := transactionErrorCode(t, err); got != oracleErrors.IsolationLevelNotSupported {
		t.Fatalf("error code = %s, want %s", got, oracleErrors.IsolationLevelNotSupported)
	}
	if streamer.pushCalled {
		t.Fatal("unsupported isolation level should not push a message")
	}
	if conn.shelf.isInTransaction() {
		t.Fatal("unsupported isolation level should not register a transaction")
	}
}

// TestConnectionBeginTxReturnsPushError verifies that an error queuing the
// deferred start operation is returned to the caller.
func TestConnectionBeginTxReturnsPushError(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{pushErr: errors.New("start transaction failed")}
	conn := newTransactionTestConnection(streamer)

	_, err := conn.BeginTx(context.Background(), driver.TxOptions{})
	if got := transactionErrorCode(t, err); got != oracleErrors.StreamerWriteError {
		t.Fatalf("error code = %s, want %s", got, oracleErrors.StreamerWriteError)
	}
	if streamer.pushedMsg.Len() != 1 {
		t.Fatalf("pushed messages = %d, want 1", streamer.pushedMsg.Len())
	}
	if conn.shelf.isInTransaction() {
		t.Fatal("BeginTx push failure should unregister the transaction")
	}
}

// TestTransactionOperationErrors verifies that commit and rollback errors are
// wrapped as transaction errors and do not unregister a transaction without an
// end-of-call status from the server.
func TestTransactionOperationErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		operation func(*transaction) error
		message   string
	}{
		{
			name:      "commit",
			operation: (*transaction).Commit,
			message:   "commit failed",
		},
		{
			name:      "rollback",
			operation: (*transaction).Rollback,
			message:   "rollback failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			streamer := &mockStreamer{pullMsg: &mockOer{err: errors.New(tt.message)}}
			conn := newTransactionTestConnection(streamer)
			tx := newTransaction(conn, context.Background())
			tx.transactionState(transactionStartedServer)
			conn.shelf.registerTransaction(tx)

			if got := transactionErrorCode(t, tt.operation(tx)); got != oracleErrors.ErrorInTransaction {
				t.Fatalf("error code = %s, want %s", got, oracleErrors.ErrorInTransaction)
			}
			if !conn.shelf.isInTransaction() {
				t.Fatal("transaction operation error without end-of-call status unregistered the transaction")
			}
		})
	}
}

// TestTransactionEndTransportFailureInvalidatesConnection verifies that a
// transport failure while sending the end operation or reading its response
// returns an identifiable error and marks the connection invalid, so it
// cannot return to the pool as reusable. The transaction stays registered
// because the server never confirmed its end.
func TestTransactionEndTransportFailureInvalidatesConnection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		operation func(*transaction) error
		setup     func(*mockStreamer)
	}{
		{name: "commit send", operation: (*transaction).Commit, setup: func(s *mockStreamer) { s.pushErr = errors.New("push failed") }},
		{name: "commit flush", operation: (*transaction).Commit, setup: func(s *mockStreamer) { s.flushErr = errors.New("flush failed") }},
		{name: "commit read", operation: (*transaction).Commit, setup: func(s *mockStreamer) { s.pullErr = errors.New("pull failed") }},
		{name: "rollback send", operation: (*transaction).Rollback, setup: func(s *mockStreamer) { s.pushErr = errors.New("push failed") }},
		{name: "rollback flush", operation: (*transaction).Rollback, setup: func(s *mockStreamer) { s.flushErr = errors.New("flush failed") }},
		{name: "rollback read", operation: (*transaction).Rollback, setup: func(s *mockStreamer) { s.pullErr = errors.New("pull failed") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			streamer := &mockStreamer{pullMsg: &mockOer{}}
			conn := newTransactionTestConnection(streamer)
			tt.setup(streamer)
			tx := newTransaction(conn, context.Background())
			tx.transactionState(transactionStartedServer)
			conn.shelf.registerTransaction(tx)

			if got := transactionErrorCode(t, tt.operation(tx)); got != oracleErrors.ErrorInTransaction {
				t.Fatalf("error code = %s, want %s", got, oracleErrors.ErrorInTransaction)
			}
			if conn._isValid {
				t.Fatal("transport failure during transaction end left the connection reusable")
			}
			if !conn.shelf.isInTransaction() {
				t.Fatal("transaction unregistered without server confirmation of its end")
			}
		})
	}
}

// TestTransactionEndFailureAfterServerEndKeepsConnectionUsable verifies that
// when the server has already acknowledged the end of the transaction, a
// failing end operation still returns an identifiable error but the
// connection remains usable.
func TestTransactionEndFailureAfterServerEndKeepsConnectionUsable(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{pullMsg: &mockOer{}}
	conn := newTransactionTestConnection(streamer)

	tx, err := conn.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx returned error: %v", err)
	}
	// The server acknowledges the end of the transaction through the
	// end-of-call status path before the client end operation runs.
	inactiveMessage := &tTIoer{_supportsEndOfCallStatus: true, eocStatus: &endOfCallStatus{}}
	if _, err := conn._handleEndOfCallStatus(inactiveMessage, nil); err != nil {
		t.Fatalf("inactive end-of-call status failed: %v", err)
	}
	if conn.shelf.isInTransaction() {
		t.Fatal("server end-of-call status left the transaction registered")
	}

	streamer.pullErr = errors.New("pull failed")
	if got := transactionErrorCode(t, tx.Commit()); got != oracleErrors.ErrorInTransaction {
		t.Fatalf("error code = %s, want %s", got, oracleErrors.ErrorInTransaction)
	}
	if !conn._isValid {
		t.Fatal("connection invalidated although the server already ended the transaction")
	}
}

// TestConnectionBeginTxRejectedInEveryActiveState verifies that a second
// BeginTx returns AlreadyInTransaction without queueing another start message
// while the transaction is in any non-terminal state: start queued but not
// sent, start acknowledged by the server, and end sent but not confirmed.
func TestConnectionBeginTxRejectedInEveryActiveState(t *testing.T) {
	t.Parallel()
	states := []struct {
		name  string
		state transactionState
	}{
		{name: "start queued but not sent", state: transactionStartedClient},
		{name: "start acknowledged by server", state: transactionStartedServer},
		{name: "end sent but not confirmed", state: transactionEndedClient},
	}
	for _, tt := range states {
		t.Run(tt.name, func(t *testing.T) {
			streamer := &mockStreamer{pullMsg: &mockOer{}}
			conn := newTransactionTestConnection(streamer)

			if _, err := conn.BeginTx(context.Background(), driver.TxOptions{}); err != nil {
				t.Fatalf("BeginTx returned error: %v", err)
			}
			conn.shelf.getTransaction().transactionState(tt.state)
			pushed := streamer.pushedMsg.Len()

			_, err := conn.BeginTx(context.Background(), driver.TxOptions{})
			if got := transactionErrorCode(t, err); got != oracleErrors.AlreadyInTransaction {
				t.Fatalf("error code = %s, want %s", got, oracleErrors.AlreadyInTransaction)
			}
			if streamer.pushedMsg.Len() != pushed {
				t.Fatal("second BeginTx queued another start message")
			}
		})
	}
}

// TestConnectionReuseAfterTransactionEnd verifies that once the server
// confirms the end of the transaction, the connection starts a new
// transaction with a fresh deferred start message.
func TestConnectionReuseAfterTransactionEnd(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{pullMsg: &mockOer{}}
	conn := newTransactionTestConnection(streamer)

	tx, err := conn.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx returned error: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit returned error: %v", err)
	}
	// The server confirms the end of the transaction through the end-of-call
	// status path.
	inactiveMessage := &tTIoer{_supportsEndOfCallStatus: true, eocStatus: &endOfCallStatus{}}
	if _, err := conn._handleEndOfCallStatus(inactiveMessage, nil); err != nil {
		t.Fatalf("inactive end-of-call status failed: %v", err)
	}
	if conn.shelf.isInTransaction() {
		t.Fatal("server end-of-call status left the transaction registered")
	}

	streamer.pushedMsg.Init()
	streamer.pullCalled = false
	if _, err := conn.BeginTx(context.Background(), driver.TxOptions{}); err != nil {
		t.Fatalf("BeginTx after transaction end returned error: %v", err)
	}
	assertDeferredTransactionStart(t, streamer, driver.TxOptions{})
}

// newReturnPathTestConnection creates a connection with request-boundary
// callbacks installed, ready to exercise the connection return path through
// IsValid.
func newReturnPathTestConnection(streamer *mockStreamer) *connection {
	conn := newTransactionTestConnection(streamer)
	conn.sessCtx = common.NewSessionContext()
	conn.ns = &mockNetworkSession{inband: false}
	callbacks := buildRequestBoundaryCallbacks(conn)
	conn.initializeRequestBoundaryCallbacks(callbacks.requestStartCallbacks, callbacks.requestEndCallbacks)
	return conn
}

// TestConnectionReturnRollbackTransportFailureInvalidatesConnection verifies
// that a transport failure of the rollback run by the request-end callback
// goes through the same invalidation judgment as a client-initiated end
// operation: the connection must not return to the pool as reusable.
func TestConnectionReturnRollbackTransportFailureInvalidatesConnection(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{pullErr: errors.New("pull failed")}
	conn := newReturnPathTestConnection(streamer)
	tx := newTransaction(conn, context.Background())
	tx.transactionState(transactionStartedServer)
	conn.shelf.registerTransaction(tx)

	if conn.IsValid() {
		t.Fatal("connection returned to the pool although the rollback of its active transaction failed")
	}
	if !conn.shelf.isInTransaction() {
		t.Fatal("transaction unregistered without server confirmation of its end")
	}
}

// TestConnectionReturnSkipsRollbackWhenServerEndedTransaction verifies that
// the request-end callback does not send an abort when the server has already
// acknowledged the end of the transaction, even if the transaction is still
// registered locally.
func TestConnectionReturnSkipsRollbackWhenServerEndedTransaction(t *testing.T) {
	t.Parallel()
	streamer := &mockStreamer{pullMsg: &mockOer{}}
	conn := newReturnPathTestConnection(streamer)
	tx := newTransaction(conn, context.Background())
	conn.shelf.registerTransaction(tx)
	// The server acknowledged the end of the transaction but the local
	// registration has not been cleaned up yet.
	tx.transactionState(transactionEndedServer)

	if !conn.IsValid() {
		t.Fatal("connection invalidated although the server already ended the transaction")
	}
	if streamer.pushCalled {
		t.Fatal("request-end callback sent an abort for a transaction the server already ended")
	}
}
