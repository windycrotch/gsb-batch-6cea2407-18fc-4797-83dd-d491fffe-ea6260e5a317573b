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

package db

import (
	"context"
	"database/sql"
	"errors"

	"github.com/go-sql-driver/mysql"
	"github.com/pagefaultgames/rogueserver/defs"
)

// isDuplicateKeyErr reports whether err is a MySQL duplicate-primary-key
// violation (error 1062).
func isDuplicateKeyErr(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

// ErrActiveSessionConflict is returned when a first-contact claim of the
// active client session loses a race against a concurrent switch. Callers
// should treat it as a stale-session rejection and roll the sync back.
var ErrActiveSessionConflict = errors.New("active client session changed concurrently")

// SaveSyncTx is the transaction-scoped persistence surface used by the
// atomic POST /savedata/updateall flow. Every operation runs on the same
// database transaction, so the active-session fence check, the validation
// reads and the system + slot writes either all commit or all roll back.
//
// Implementations (the MySQL-backed saveSyncTx and the in-memory test
// double) must serialize the active-session row lock with concurrent
// UpdateActiveSession calls.
type SaveSyncTx interface {
	// LockActiveClientSession locks the account's single
	// activeClientSessions row (SELECT ... FOR UPDATE) and returns the
	// currently active clientSessionId. exists is false when the account
	// has no row yet.
	LockActiveClientSession(uuid []byte) (clientSessionID string, exists bool, err error)

	// ClaimActiveClientSession inserts the active-session row for an
	// account that had none.
	ClaimActiveClientSession(uuid []byte, clientSessionID string) error

	UpdateAccountLastActivityTx(uuid []byte) error

	FetchTrainerIdsTx(uuid []byte) (trainerID int, secretID int, err error)
	UpdateTrainerIdsTx(trainerID int, secretID int, uuid []byte) error

	ReadSystemSaveDataTx(uuid []byte) (defs.SystemSaveData, error)
	StoreSystemSaveDataTx(uuid []byte, data defs.SystemSaveData) error
	UpdateAccountStatsTx(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error

	ReadSessionSaveDataTx(uuid []byte, slot int) (defs.SessionSaveData, error)
	StoreSessionSaveDataTx(uuid []byte, data defs.SessionSaveData, slot int) error

	Commit() error
	Rollback() error
}

// BeginSaveSync starts the transaction backing an atomic updateall sync.
func (s *store) BeginSaveSync(ctx context.Context) (SaveSyncTx, error) {
	tx, err := handle.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}

	return &saveSyncTx{tx: tx}, nil
}

type saveSyncTx struct {
	tx *sql.Tx
}

func (t *saveSyncTx) LockActiveClientSession(uuid []byte) (string, bool, error) {
	var clientSessionID string
	err := t.tx.QueryRow(
		"SELECT clientSessionId FROM activeClientSessions WHERE uuid = ? FOR UPDATE",
		uuid,
	).Scan(&clientSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}

	return clientSessionID, true, nil
}

func (t *saveSyncTx) ClaimActiveClientSession(uuid []byte, clientSessionID string) error {
	_, err := t.tx.Exec(
		"INSERT INTO activeClientSessions (uuid, clientSessionId) VALUES (?, ?)",
		uuid, clientSessionID,
	)
	if isDuplicateKeyErr(err) {
		return ErrActiveSessionConflict
	}

	return err
}

func (t *saveSyncTx) UpdateAccountLastActivityTx(uuid []byte) error {
	_, err := t.tx.Exec("UPDATE accounts SET lastActivity = UTC_TIMESTAMP() WHERE uuid = ?", uuid)
	return err
}

func (t *saveSyncTx) FetchTrainerIdsTx(uuid []byte) (int, int, error) {
	var trainerID, secretID int
	err := t.tx.QueryRow("SELECT trainerId, secretId FROM accounts WHERE uuid = ?", uuid).Scan(&trainerID, &secretID)
	if err != nil {
		return 0, 0, err
	}

	return trainerID, secretID, nil
}

func (t *saveSyncTx) UpdateTrainerIdsTx(trainerID int, secretID int, uuid []byte) error {
	_, err := t.tx.Exec("UPDATE accounts SET trainerId = ?, secretId = ? WHERE uuid = ?", trainerID, secretID, uuid)
	return err
}

func (t *saveSyncTx) ReadSystemSaveDataTx(uuid []byte) (defs.SystemSaveData, error) {
	var system defs.SystemSaveData

	var data []byte
	err := t.tx.QueryRow("SELECT data FROM systemSaveData WHERE uuid = ?", uuid).Scan(&data)
	if err != nil {
		return system, err
	}

	if err = decodeSaveData(data, &system); err != nil {
		return system, err
	}

	return system, nil
}

func (t *saveSyncTx) StoreSystemSaveDataTx(uuid []byte, data defs.SystemSaveData) error {
	buf, err := encodeSaveData(data)
	if err != nil {
		return err
	}

	_, err = t.tx.Exec("REPLACE INTO systemSaveData (uuid, data, timestamp) VALUES (?, ?, UTC_TIMESTAMP())", uuid, buf)
	return err
}

func (t *saveSyncTx) UpdateAccountStatsTx(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error {
	query, args, err := buildAccountStatsQuery(uuid, stats, voucherCounts)
	if err != nil {
		return err
	}

	_, err = t.tx.Exec(query, args...)
	return err
}

func (t *saveSyncTx) ReadSessionSaveDataTx(uuid []byte, slot int) (defs.SessionSaveData, error) {
	var session defs.SessionSaveData

	var data []byte
	err := t.tx.QueryRow("SELECT data FROM sessionSaveData WHERE uuid = ? AND slot = ?", uuid, slot).Scan(&data)
	if err != nil {
		return session, err
	}

	if err = decodeSaveData(data, &session); err != nil {
		return session, err
	}

	return session, nil
}

func (t *saveSyncTx) StoreSessionSaveDataTx(uuid []byte, data defs.SessionSaveData, slot int) error {
	buf, err := encodeSaveData(data)
	if err != nil {
		return err
	}

	_, err = t.tx.Exec("REPLACE INTO sessionSaveData (uuid, slot, data, timestamp) VALUES (?, ?, ?, UTC_TIMESTAMP())", uuid, slot, buf)
	return err
}

func (t *saveSyncTx) Commit() error {
	return t.tx.Commit()
}

func (t *saveSyncTx) Rollback() error {
	return t.tx.Rollback()
}
