package aterminal

import (
	"context"
	"errors"
	"mosona-manager/internal/access"
	"mosona-manager/internal/connect/active"
	switchstate "mosona-manager/internal/connect/switch"
	"mosona-manager/internal/db"
	"mosona-manager/internal/influx"
	"mosona-manager/pkg/httporigin"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
	"github.com/labstack/echo/v5"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return httporigin.SameOrigin(r)
	},
}

// reinstallInProgressMessage is sent as a plain text frame before the
// websocket is closed, so the browser shows an explicit failure instead of
// silently hanging or reconnecting into a half-switched server.
const reinstallInProgressMessage = "The Agent on this server is being reinstalled. Existing sessions were closed and a new terminal can be opened after the new Agent registers. Please retry shortly.\n"

func ws(c *echo.Context) error {
	tid, _ := c.Get("tid").(int64)
	uid, _ := c.Get("uid").(int64)
	sid, _ := c.Get("sid").(string)

	serverId, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	serverAuth, err := db.GetTerminalInfo(tid, serverId)
	if err != nil {
		return err
	}

	// Fail fast while a credential switch is in progress: the old Agent's
	// sessions have been evicted and the new Agent has not registered yet.
	if switchstate.IsSwitching(serverId) {
		return c.JSON(http.StatusConflict, map[string]string{
			"code": "reinstall_in_progress",
			"msg":  "An Agent reinstall is in progress; terminals are unavailable until the new Agent registers.",
		})
	}

	// Log action
	influx.LogAdd(
		tid, uid, "terminal", "Access Terminal for Server (ID"+strconv.FormatInt(serverId, 10)+")",
		c.RealIP(), c.Request().UserAgent(), "high",
	)

	wsConn, err := upgrader.Upgrade(c.Response(), c.Request(), nil)
	// Move ws.Close() to each terminal function to avoid premature close

	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(c.Request().Context())
	defer cancel()
	go func() {
		err, ok := <-access.WatchTeamSession(ctx, 2*time.Second, uid, tid, sid, 0, 1)
		if !ok || err == nil {
			return
		}
		reason := "authorization check failed"
		if errors.Is(err, access.ErrTeamAccessRevoked) {
			reason = "team access revoked"
		}
		_ = wsConn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason),
			time.Now().Add(time.Second),
		)
		cancel()
	}()
	// A reinstall committed between the pre-upgrade check and the upgrade
	// closes the gate here as well: tell the browser instead of proxying into
	// a dying session.
	if switchstate.IsSwitching(serverId) {
		_ = wsConn.WriteMessage(websocket.TextMessage, []byte(reinstallInProgressMessage))
		return wsConn.Close()
	}

	if tid == 0 {
		_ = wsConn.WriteMessage(websocket.TextMessage, []byte("Invalid team ID.\n"))
		return wsConn.Close()
	}
	if serverId == 0 {
		_ = wsConn.WriteMessage(websocket.TextMessage, []byte("Invalid server ID.\n"))
		return wsConn.Close()
	}

	switch serverAuth.Type {
	case 0: // SSH
		if serverAuth.Address == nil || *serverAuth.Address == "" {
			_ = wsConn.WriteMessage(websocket.TextMessage, []byte("Target server not found or terminal access not enabled.\n"))
			return wsConn.Close()
		}
		return terminalSSH(ctx, serverAuth, wsConn, tid, uid, serverId, c.RealIP(), c.Request().UserAgent())
	case 1: // Active Agent
		if err := active.ConnectShell(ctx, serverId, wsConn); err != nil {
			if message := activeTerminalErrorMessage(err); message != "" {
				_ = wsConn.WriteMessage(websocket.TextMessage, []byte(message))
			}
			return wsConn.Close()
		}
		return nil
	case 2: // Passive Agent
		return terminalPassive(ctx, serverId, wsConn)
	}

	return nil
}

func activeTerminalErrorMessage(err error) string {
	if errors.Is(err, context.Canceled) {
		return ""
	}
	if errors.Is(err, active.ErrAgentIdentityUnpaired) || errors.Is(err, active.ErrAgentIdentityMismatch) {
		return "Active Agent identity verification failed. Reinstall or verify the Agent before opening a terminal.\n"
	}
	return "Unable to establish an authenticated Active Agent terminal.\n"
}
