package aserver

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"mosona-manager/internal/_type"
	"mosona-manager/internal/config"
	"mosona-manager/internal/connect/conn"
	switchstate "mosona-manager/internal/connect/switch"
	"mosona-manager/internal/db"
	"mosona-manager/internal/influx"
	"mosona-manager/internal/utils"
	"mosona-manager/internal/utils/encrypt"
	"mosona-manager/pkg/identity"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
)

var (
	reinstallLogAdd          = influx.LogAdd
	reinstallStopServer      = conn.StopServer
	reinstallReconcileServer = conn.ReconcileServer
	reinstallBeginSwitch     = switchstate.BeginSwitch
)

func reinstall(c *echo.Context) error {
	uid, _ := c.Get("uid").(int64)
	tid, _ := c.Get("tid").(int64)
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if id <= 0 {
		return c.JSON(400, _type.H{
			Code: "error",
			Msg:  "Invalid server ID",
		})
	}
	mode, err := strconv.Atoi(c.FormValue("mode"))
	if err != nil || (mode != 1 && mode != 2) {
		return c.JSON(400, _type.H{
			Code: "invalid_mode",
			Msg:  "Reinstall mode must be active or passive Agent",
		})
	}
	address := strings.TrimSpace(c.FormValue("address"))
	port, portErr := strconv.Atoi(c.FormValue("port"))
	if mode == 1 && (address == "" || portErr != nil || port < 1 || port > 65535) {
		return c.JSON(400, _type.H{
			Code: "invalid_agent_address",
			Msg:  "Active Agent address and port are required",
		})
	}

	// Serialize reinstalls of one server for the whole validate-transact-switch
	// sequence. Combined with the switch gate below this rejects a concurrent
	// reinstall before it modifies any row, so a 409 never leaves the database
	// ahead of an in-memory conflict and the returned credentials always match
	// the ones that actually took effect.
	unlockOperation := switchstate.LockOperation(id)
	defer unlockOperation()
	if switchstate.IsSwitching(id) {
		return c.JSON(409, _type.H{
			Code: "reinstall_conflict",
			Msg:  "Another reinstall for this server is still switching connections; retry after it completes",
		})
	}

	ctx := c.Request().Context()
	tx, err := db.Db.BeginTx(ctx, nil)
	if err != nil {
		return utils.ErrorHandler(c, err, "Database error")
	}
	defer func() { _ = tx.Rollback() }()
	var currentType int16
	if err = tx.QueryRowContext(ctx,
		"SELECT type FROM servers WHERE id = $1 AND team_id = $2 FOR UPDATE",
		id, tid,
	).Scan(&currentType); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return c.JSON(400, _type.H{Code: "error", Msg: "Server not found"})
		}
		return utils.ErrorHandler(c, err, "Database error")
	}
	if currentType == 0 {
		return c.JSON(400, _type.H{
			Code: "invalid_server_type",
			Msg:  "SSH servers do not support Agent reinstall",
		})
	}
	if currentType != int16(mode) {
		return c.JSON(400, _type.H{
			Code: "mode_mismatch",
			Msg:  "Reinstall mode must match the server Agent type",
		})
	}
	// The credential generation is part of the same atomic write as the
	// Agent record and enrollment token: either the whole switch commits or
	// the running connections keep their existing generation untouched.
	if _, err = tx.ExecContext(ctx,
		"UPDATE servers SET type = $1, credential_generation = credential_generation + 1, updated_at = now() WHERE id = $2 AND team_id = $3",
		mode, id, tid,
	); err != nil {
		return utils.ErrorHandler(c, err, "Database error")
	}
	var newGeneration int64
	if err = tx.QueryRowContext(ctx,
		"SELECT credential_generation FROM servers WHERE id = $1",
		id,
	).Scan(&newGeneration); err != nil {
		return utils.ErrorHandler(c, err, "Database error")
	}

	var response _type.Map

	switch mode {
	case 1:
		if _, err = tx.ExecContext(ctx, "DELETE FROM enroll_tokens WHERE server_id = $1", id); err != nil {
			return utils.ErrorHandler(c, err, "Database error")
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM agents WHERE server_id = $1", id); err != nil {
			return utils.ErrorHandler(c, err, "Database error")
		}

		agentUUID, uuidErr := uuid.NewRandom()
		if uuidErr != nil {
			return utils.ErrorHandler(c, uuidErr, "Agent ID generation error")
		}
		privateKey, publicKey, err := identity.GenerateEd25519KeyPair()
		if err != nil {
			return utils.ErrorHandler(c, err, "Key generation error")
		}
		privateKeyEncrypted, err := encrypt.Encrypt([]byte(privateKey), encrypt.Key, encrypt.AgentPrivateKeyContext(id))
		if err != nil {
			return utils.ErrorHandler(c, err, "Encryption error")
		}

		if _, err = tx.ExecContext(ctx,
			"INSERT INTO agents (server_id, agent_uid, status, host, port, private_key) VALUES ($1, $2, $3, $4, $5, $6)",
			id, agentUUID.String(), 0, address, port, privateKeyEncrypted,
		); err != nil {
			return utils.ErrorHandler(c, err, "Database error")
		}

		response = _type.Map{
			"host":                  address,
			"port":                  port,
			"agent_uid":             agentUUID.String(),
			"public_key":            base64.StdEncoding.EncodeToString([]byte(publicKey)),
			"credential_generation": newGeneration,
		}
	case 2:
		if _, err = tx.ExecContext(ctx, "DELETE FROM agents WHERE server_id = $1", id); err != nil {
			return utils.ErrorHandler(c, err, "Database error")
		}
		dynamicConf := config.ReadDynamicConf()
		enrollToken := utils.RandomString(32)
		if enrollToken == "" {
			return utils.ErrorHandler(c, errors.New("generate enrollment token"), "Token generation error")
		}
		tokenHash := utils.SHA256(enrollToken + dynamicConf.Token)
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO enroll_tokens (server_id, token_hash, is_revoked, created_at)
			 VALUES ($1, $2, FALSE, NOW())
			 ON CONFLICT (server_id) DO UPDATE
			 SET token_hash = EXCLUDED.token_hash,
			     is_revoked = FALSE,
			     created_at = NOW()`,
			id, tokenHash,
		); err != nil {
			return utils.ErrorHandler(c, err, "Database error")
		}
		response = _type.Map{
			"hub":                   dynamicConf.Domain,
			"enroll_token":          enrollToken,
			"credential_generation": newGeneration,
		}
	}

	if err = tx.Commit(); err != nil {
		return utils.ErrorHandler(c, err, "Database error")
	}

	// The database now only knows the new credentials. Open the in-memory
	// switch before touching any connection so an old Agent reconnecting in
	// the eviction window is rejected by generation instead of slipping back
	// in. A concurrent reinstall that already owns the switch gets a conflict;
	// its committed credentials remain authoritative and this response must
	// not pretend otherwise.
	switchErr := reinstallBeginSwitch(id, newGeneration)
	if switchErr != nil {
		if errors.Is(switchErr, switchstate.ErrSwitchInProgress) {
			return c.JSON(409, _type.H{
				Code: "reinstall_conflict",
				Msg:  "Another reinstall for this server is still switching connections; retry after it completes",
			})
		}
		return utils.ErrorHandler(c, switchErr, "Credential switch error")
	}

	// Connection shutdown can wait for transport goroutines, so keep it outside
	// the database transaction. This stops the old Agent main connection, the
	// outbound monitor worker, and every pending terminal session together.
	reinstallStopServer(id)
	if reconcileErr := reinstallReconcileServer(id); reconcileErr != nil {
		// A failed rebuild is recorded but not fatal: the reconcile retry loop
		// keeps attempting, and the switch timeout reopens terminals so the
		// server never stays permanently locked in the intermediate state.
		fmt.Println("Failed to reconcile server connection:", reconcileErr)
	}

	// Log action
	reinstallLogAdd(
		tid, uid, "server", "Reinstall Agent (ID"+strconv.FormatInt(id, 10)+")",
		c.RealIP(), c.Request().UserAgent(), "medium",
	)

	return c.JSON(200, _type.H{
		Code: "ok",
		Msg:  "Status changed to reinstall",
		Data: response,
	})
}
