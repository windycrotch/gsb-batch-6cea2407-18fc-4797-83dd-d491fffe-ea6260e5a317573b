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

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/pagefaultgames/rogueserver/api/savedata"
	"github.com/pagefaultgames/rogueserver/db"
	"github.com/pagefaultgames/rogueserver/defs"
)

// ErrClientSessionInactive is returned when a request carries a
// clientSessionId that is not the account's single active session. Such
// requests are rejected before any save write happens.
var ErrClientSessionInactive = errors.New("session out of date: not active")

// CombinedSaveData is the request body of POST /savedata/updateall.
type CombinedSaveData struct {
	System          defs.SystemSaveData  `json:"system"`
	Session         defs.SessionSaveData `json:"session"`
	SessionSlotId   int                  `json:"sessionSlotId"`
	ClientSessionId string               `json:"clientSessionId"`
}

// SavedataStore is the persistence surface required by the savedata HTTP
// handlers. db.Store (MySQL backed) implements it in production; tests may
// supply an in-memory controllable implementation.
type SavedataStore interface {
	FetchUUIDFromToken(token []byte) ([]byte, error)

	IsActiveSession(uuid []byte, clientSessionID string) (bool, error)
	UpdateActiveSession(uuid []byte, clientSessionID string) error

	// BeginSaveSync starts the atomic system+slot sync transaction.
	BeginSaveSync(ctx context.Context) (db.SaveSyncTx, error)

	// System saves (used by /savedata/system actions).
	ReadSystemSaveData(uuid []byte) (defs.SystemSaveData, error)
	GetSystemSaveFromS3(uuid []byte) (defs.SystemSaveData, error)
	StoreSystemSaveData(uuid []byte, data defs.SystemSaveData) error
	StoreSystemSaveDataS3(uuid []byte, data defs.SystemSaveData) error
	DeleteSystemSaveData(uuid []byte) error
	UpdateAccountStats(uuid []byte, stats defs.GameStats, voucherCounts map[string]int) error

	// Slot saves (used by /savedata/session actions).
	ReadSessionSaveData(uuid []byte, slot int) (defs.SessionSaveData, error)
	StoreSessionSaveData(uuid []byte, data defs.SessionSaveData, slot int) error
	DeleteSessionSaveData(uuid []byte, slot int) error

	// Account / auxiliary operations used by the savedata actions.
	UpdateAccountLastActivity(uuid []byte) error
	FetchTrainerIds(uuid []byte) (trainerID int, secretID int, err error)
	UpdateTrainerIds(trainerID int, secretID int, uuid []byte) error
	GetDailyRunSeed() (string, error)
	TryAddSeedCompletion(uuid []byte, seed string, mode int) (bool, error)
	ReadSeedCompleted(uuid []byte, seed string) (bool, error)
	AddOrUpdateAccountDailyRun(uuid []byte, score int, waveCompleted int) error
	SetAccountBanned(uuid []byte, banned bool) error
}

// SavedataHandlers bundles the savedata HTTP handlers with the store they
// operate on. The same handler methods are registered by api.Init against
// the global production store and by tests against a controllable store, so
// tests exercise the real HTTP handler entry rather than a reimplementation.
type SavedataHandlers struct {
	Store SavedataStore
}

// NewSavedataHandlers creates a SavedataHandlers backed by store.
func NewSavedataHandlers(store SavedataStore) *SavedataHandlers {
	return &SavedataHandlers{Store: store}
}

// RegisterRoutes registers the savedata routes on mux using these handlers.
// The patterns are identical to the production wiring in Init.
func (h *SavedataHandlers) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /savedata/updateall", h.HandleUpdateAll)
	mux.HandleFunc("/savedata/session/{action}", h.HandleSession)
	mux.HandleFunc("/savedata/system/{action}", h.HandleSystem)
}

// defaultSavedataHandlers is the production wiring used by api.Init and by
// the retained package-level handler entry points.
var defaultSavedataHandlers = NewSavedataHandlers(db.Store)

// Package-level handler entry points retained for compatibility with code
// that references the handlers directly (e.g. white-box tests or alternate
// server bootstrap). They use the global production store.
func handleUpdateAll(w http.ResponseWriter, r *http.Request) {
	defaultSavedataHandlers.HandleUpdateAll(w, r)
}

func handleSession(w http.ResponseWriter, r *http.Request) {
	defaultSavedataHandlers.HandleSession(w, r)
}

func handleSystem(w http.ResponseWriter, r *http.Request) {
	defaultSavedataHandlers.HandleSystem(w, r)
}

func (h *SavedataHandlers) uuidFromRequest(r *http.Request) ([]byte, error) {
	token, err := tokenFromRequest(r)
	if err != nil {
		return nil, err
	}

	uuid, err := h.Store.FetchUUIDFromToken(token)
	if err != nil {
		return nil, fmt.Errorf("failed to validate token: %s", err)
	}

	return uuid, nil
}

// validateOrCreateIdsWithStore validates the trainer and secret IDs in the
// system save against the store's stored values. If the stored values are not
// present, it creates them using the provided system save data.
//
// Returns an HTTP status code (with a non-nil error) that the caller should
// use when writing the error response.
func validateOrCreateIdsWithStore(store SavedataStore, uuid []byte, systemData defs.SystemSaveData) (int, error) {
	storedTrainerId, storedSecretId, err := store.FetchTrainerIds(uuid)
	if err != nil {
		return http.StatusInternalServerError, err
	}

	if storedTrainerId > 0 || storedSecretId > 0 {
		if systemData.TrainerId != storedTrainerId || systemData.SecretId != storedSecretId {
			return http.StatusBadRequest, ErrIdMismatch
		}
	} else {
		err = store.UpdateTrainerIds(systemData.TrainerId, systemData.SecretId, uuid)
		if err != nil {
			return http.StatusInternalServerError, err
		}
	}
	return http.StatusOK, nil
}

// validateOrCreateIds retains the original package-level signature and
// operates on the global production store.
func validateOrCreateIds(uuid []byte, systemData defs.SystemSaveData) (int, error) {
	return validateOrCreateIdsWithStore(db.Store, uuid, systemData)
}

// HandleUpdateAll handles POST /savedata/updateall.
//
// The active-session fence check, every validation and both save writes
// (system + slot) run inside a single transaction. The active client session
// row is locked with FOR UPDATE for the duration of the transaction, so a
// concurrent session switch cannot change the active id between the fence
// check and the writes. Any validation or write failure rolls the whole
// transaction back: neither save is partially updated, and an inactive
// clientSessionId produces no writes at all.
func (h *SavedataHandlers) HandleUpdateAll(w http.ResponseWriter, r *http.Request) {
	uuid, err := h.uuidFromRequest(r)
	if err != nil {
		httpError(w, r, err, http.StatusUnauthorized)
		return
	}

	var data CombinedSaveData
	err = json.NewDecoder(r.Body).Decode(&data)
	if err != nil {
		httpError(w, r, fmt.Errorf("failed to decode request body: %s", err), http.StatusBadRequest)
		return
	}

	if data.ClientSessionId == "" {
		httpError(w, r, fmt.Errorf("missing clientSessionId"), http.StatusBadRequest)
		return
	}

	if data.SessionSlotId < 0 || data.SessionSlotId >= defs.SessionSlotCount {
		httpError(w, r, fmt.Errorf("slot id %d out of range", data.SessionSlotId), http.StatusBadRequest)
		return
	}

	if data.System.TrainerId == 0 && data.System.SecretId == 0 {
		httpError(w, r, fmt.Errorf("invalid system data"), http.StatusBadRequest)
		return
	}

	tx, err := h.Store.BeginSaveSync(r.Context())
	if err != nil {
		httpError(w, r, fmt.Errorf("failed to begin save sync transaction: %s", err), http.StatusInternalServerError)
		return
	}

	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Fence: only the account's single active clientSessionId may sync.
	// The row lock makes this check atomic with the writes below and with
	// concurrent UpdateActiveSession switches.
	activeSessionID, exists, err := tx.LockActiveClientSession(uuid)
	if err != nil {
		httpError(w, r, fmt.Errorf("failed to check active session: %s", err), http.StatusInternalServerError)
		return
	}

	if !exists {
		// First contact for this account: the presented session claims the
		// active slot, matching the previous auto-claim behavior.
		if err = tx.ClaimActiveClientSession(uuid, data.ClientSessionId); err != nil {
			if errors.Is(err, db.ErrActiveSessionConflict) {
				httpError(w, r, ErrClientSessionInactive, http.StatusBadRequest)
				return
			}

			httpError(w, r, fmt.Errorf("failed to claim active session: %s", err), http.StatusInternalServerError)
			return
		}

		activeSessionID = data.ClientSessionId
	}

	if activeSessionID != data.ClientSessionId {
		httpError(w, r, ErrClientSessionInactive, http.StatusBadRequest)
		return
	}

	if err = tx.UpdateAccountLastActivityTx(uuid); err != nil {
		httpError(w, r, fmt.Errorf("failed to update account last activity: %s", err), http.StatusInternalServerError)
		return
	}

	// Trainer/secret ID consistency (create on first sync).
	storedTrainerId, storedSecretId, err := tx.FetchTrainerIdsTx(uuid)
	if err != nil {
		httpError(w, r, fmt.Errorf("failed to fetch trainer ids: %s", err), http.StatusInternalServerError)
		return
	}

	if storedTrainerId > 0 || storedSecretId > 0 {
		if data.System.TrainerId != storedTrainerId || data.System.SecretId != storedSecretId {
			httpError(w, r, ErrIdMismatch, http.StatusBadRequest)
			return
		}
	} else {
		if err = tx.UpdateTrainerIdsTx(data.System.TrainerId, data.System.SecretId, uuid); err != nil {
			httpError(w, r, fmt.Errorf("failed to update trainer ids: %s", err), http.StatusInternalServerError)
			return
		}
	}

	// System save validations against the stored system save.
	oldSystem, err := tx.ReadSystemSaveDataTx(uuid)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			httpError(w, r, fmt.Errorf("failed to retrieve system save data: %s", err), http.StatusInternalServerError)
			return
		}
		// No existing system save: nothing to compare against.
	} else {
		if err = validatePlaytime(data.System, oldSystem); err != nil {
			httpError(w, r, err, http.StatusBadRequest)
			return
		}

		if !defs.IsBeta {
			if err = validateSystemVersion(data.System, oldSystem); err != nil {
				httpError(w, r, err, http.StatusBadRequest)
				return
			}
		}
	}

	// Slot staleness: same seed, a stored WaveIndex greater than the
	// submitted one means the client is playing an outdated save.
	existingSession, err := tx.ReadSessionSaveDataTx(uuid, data.SessionSlotId)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			httpError(w, r, fmt.Errorf("failed to retrieve session save data: %s", err), http.StatusInternalServerError)
			return
		}
		// No existing slot save: accept.
	} else if existingSession.Seed == data.Session.Seed && existingSession.WaveIndex > data.Session.WaveIndex {
		httpError(w, r, ErrSessionWaveOutOfDate, http.StatusBadRequest)
		return
	}

	// Both writes happen inside the transaction. The slot write first, then
	// the system stats + blob; any failure aborts and rolls both back.
	if err = tx.StoreSessionSaveDataTx(uuid, data.Session, data.SessionSlotId); err != nil {
		httpError(w, r, fmt.Errorf("failed to put session data: %s", err), http.StatusInternalServerError)
		return
	}

	if err = tx.UpdateAccountStatsTx(uuid, data.System.GameStats, data.System.VoucherCounts); err != nil {
		httpError(w, r, fmt.Errorf("failed to update account stats: %s", err), http.StatusInternalServerError)
		return
	}

	if err = tx.StoreSystemSaveDataTx(uuid, data.System); err != nil {
		httpError(w, r, fmt.Errorf("failed to put system data: %s", err), http.StatusInternalServerError)
		return
	}

	if err = tx.Commit(); err != nil {
		httpError(w, r, fmt.Errorf("failed to commit save sync: %s", err), http.StatusInternalServerError)
		return
	}
	committed = true

	w.WriteHeader(http.StatusOK)
}

// HandleSession handles /savedata/session/{action}.
//
// Every request carrying a clientSessionId switches the account's active
// session to it (the client calls get on tab load). The switch is a single
// atomic upsert, so concurrent switches leave exactly one active value.
func (h *SavedataHandlers) HandleSession(w http.ResponseWriter, r *http.Request) {
	uuid, err := h.uuidFromRequest(r)
	if err != nil {
		httpError(w, r, err, http.StatusUnauthorized)
		return
	}

	slot, err := strconv.Atoi(r.URL.Query().Get("slot"))
	if err != nil {
		httpError(w, r, err, http.StatusBadRequest)
		return
	}

	if slot < 0 || slot >= defs.SessionSlotCount {
		httpError(w, r, fmt.Errorf("slot id %d out of range", slot), http.StatusBadRequest)
		return
	}

	if !r.URL.Query().Has("clientSessionId") {
		httpError(w, r, fmt.Errorf("missing clientSessionId"), http.StatusBadRequest)
		return
	}

	err = h.Store.UpdateActiveSession(uuid, r.URL.Query().Get("clientSessionId"))
	if err != nil {
		httpError(w, r, fmt.Errorf("failed to update active session: %s", err), http.StatusBadRequest)
		return
	}

	switch r.PathValue("action") {
	case "get":
		save, err := savedata.GetSession(h.Store, uuid, slot)
		if err != nil {
			if errors.Is(err, savedata.ErrSaveNotExist) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}

			httpError(w, r, err, http.StatusInternalServerError)
			return
		}

		writeJSON(w, r, save)
	case "update":
		var session defs.SessionSaveData
		err = json.NewDecoder(r.Body).Decode(&session)
		if err != nil {
			httpError(w, r, fmt.Errorf("failed to decode request body: %s", err), http.StatusBadRequest)
			return
		}

		existingSave, err := savedata.GetSession(h.Store, uuid, slot)
		if err != nil {
			if !errors.Is(err, savedata.ErrSaveNotExist) {
				httpError(w, r, fmt.Errorf("failed to retrieve session save data: %s", err), http.StatusInternalServerError)
				return
			}
		} else {
			if existingSave.Seed == session.Seed && existingSave.WaveIndex > session.WaveIndex {
				httpError(w, r, ErrSessionWaveOutOfDate, http.StatusBadRequest)
				return
			}
		}

		err = savedata.UpdateSession(h.Store, uuid, slot, session)
		if err != nil {
			httpError(w, r, fmt.Errorf("failed to put session data: %s", err), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
	case "clear":
		var session defs.SessionSaveData
		err = json.NewDecoder(r.Body).Decode(&session)
		if err != nil {
			httpError(w, r, fmt.Errorf("failed to decode request body: %s", err), http.StatusBadRequest)
			return
		}

		seed, err := h.Store.GetDailyRunSeed()
		if err != nil {
			httpError(w, r, err, http.StatusInternalServerError)
			return
		}

		resp, err := savedata.Clear(h.Store, uuid, slot, seed, session)
		if err != nil {
			httpError(w, r, err, http.StatusInternalServerError)
			return
		}

		writeJSON(w, r, resp)
	case "newclear":
		resp, err := savedata.NewClear(h.Store, uuid, slot)
		if err != nil {
			httpError(w, r, fmt.Errorf("failed to read new clear: %s", err), http.StatusInternalServerError)
			return
		}

		writeJSON(w, r, resp)
	case "delete":
		err := savedata.DeleteSession(h.Store, uuid, slot)
		if err != nil {
			httpError(w, r, err, http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
	default:
		httpError(w, r, fmt.Errorf("unknown action"), http.StatusBadRequest)
		return
	}
}

// SystemVerifyResponse is the response body of /savedata/system/verify.
type SystemVerifyResponse struct {
	Valid      bool                `json:"valid"`
	SystemData defs.SystemSaveData `json:"systemData"`
}

// HandleSystem handles /savedata/system/{action}.
//
// The get and verify actions act as session-switch entry points: when the
// presented clientSessionId is not the active one, the active session is
// switched to it and the server save is returned so the client can reconcile.
func (h *SavedataHandlers) HandleSystem(w http.ResponseWriter, r *http.Request) {
	uuid, err := h.uuidFromRequest(r)
	if err != nil {
		httpError(w, r, err, http.StatusUnauthorized)
		return
	}

	if !r.URL.Query().Has("clientSessionId") {
		httpError(w, r, fmt.Errorf("missing clientSessionId"), http.StatusBadRequest)
		return
	}

	clientSessionID := r.URL.Query().Get("clientSessionId")

	active, err := h.Store.IsActiveSession(uuid, clientSessionID)
	if err != nil {
		httpError(w, r, fmt.Errorf("failed to check active session: %s", err), http.StatusBadRequest)
		return
	}

	switch r.PathValue("action") {
	case "get":
		if !active {
			err = h.Store.UpdateActiveSession(uuid, clientSessionID)
			if err != nil {
				httpError(w, r, fmt.Errorf("failed to update active session: %s", err), http.StatusBadRequest)
				return
			}
		}

		save, err := savedata.GetSystem(h.Store, uuid)
		if err != nil {
			if errors.Is(err, savedata.ErrSaveNotExist) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}

			httpError(w, r, fmt.Errorf("failed to get system save data: %s", err), http.StatusInternalServerError)
			return
		}

		versionCmp, cmpErr := savedata.CompareGameVersion("1.12.0.10", save.GameVersion)
		if cmpErr != nil {
			httpError(w, r, fmt.Errorf("failed to compare versions: %s", cmpErr), http.StatusBadRequest)
			return
		}
		if versionCmp == 1 && save.AppliedMigrators["1.12.0.10-removeInvalidStarterAndDexData"] > 0 {
			save.GameVersion = "1.12.0.10"
		}

		writeJSON(w, r, save)
	case "update":
		if !active {
			httpError(w, r, ErrClientSessionInactive, http.StatusBadRequest)
			return
		}

		var system defs.SystemSaveData
		err = json.NewDecoder(r.Body).Decode(&system)
		if err != nil {
			httpError(w, r, fmt.Errorf("failed to decode request body: %s", err), http.StatusBadRequest)
			return
		}

		code, err := validateOrCreateIdsWithStore(h.Store, uuid, system)
		if err != nil {
			httpError(w, r, err, code)
			return
		}

		oldSystem, err := savedata.GetSystem(h.Store, uuid)
		if err != nil {
			if !errors.Is(err, savedata.ErrSaveNotExist) {
				httpError(w, r, fmt.Errorf("failed to retrieve playtime: %s", err), http.StatusInternalServerError)
				return
			}
		} else {
			err = validatePlaytime(system, oldSystem)
			if err != nil {
				httpError(w, r, err, http.StatusBadRequest)
				return
			}
			if !defs.IsBeta {
				err = validateSystemVersion(system, oldSystem)
				if err != nil {
					httpError(w, r, err, http.StatusBadRequest)
					return
				}
			}
		}

		err = savedata.UpdateSystem(h.Store, uuid, system)
		if err != nil {
			httpError(w, r, fmt.Errorf("failed to put system data: %s", err), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusNoContent)
	case "verify":
		response := SystemVerifyResponse{
			Valid: active,
		}

		// Not valid: switch the active session to the presented id and send
		// the server state so the client can reconcile.
		if !active {
			err := h.Store.UpdateActiveSession(uuid, clientSessionID)
			if err != nil {
				httpError(w, r, fmt.Errorf("failed to update active session: %s", err), http.StatusBadRequest)
				return
			}

			storedSaveData, err := h.Store.ReadSystemSaveData(uuid)
			if err != nil {
				httpError(w, r, fmt.Errorf("failed to read system save data: %s", err), http.StatusInternalServerError)
				return
			}

			response.SystemData = storedSaveData
		}

		writeJSON(w, r, response)
	case "delete":
		err := savedata.DeleteSystem(h.Store, uuid)
		if err != nil {
			httpError(w, r, err, http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
	default:
		httpError(w, r, fmt.Errorf("unknown action"), http.StatusBadRequest)
		return
	}
}
