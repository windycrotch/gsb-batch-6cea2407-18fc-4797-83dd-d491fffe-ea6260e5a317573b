package agent

import (
	"errors"
	"log"
	"mosona-manager/internal/app/agent/connection"
	switchstate "mosona-manager/internal/connect/switch"
	"mosona-manager/pkg/httporigin"
	"mosona-manager/pkg/wsutil"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/labstack/echo/v5"
)

func terminal(c *echo.Context) error {
	sessionID := c.Request().Header.Get("X-Agent-Terminal-Session")
	if sessionID == "" {
		sessionID = c.Param("session_id")
	}
	serverID := c.Get("server_id").(int64)
	generation, _ := c.Get("credential_generation").(int64)

	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return httporigin.SameOrigin(r)
		},
	}

	ws, err := upgrader.Upgrade(c.Response(), c.Request(), nil)
	if err != nil {
		log.Println("upgrade:", err)
		return err
	}

	// Reject Agents holding credentials from before an in-progress reinstall
	// before they can claim a terminal session, and reject any Agent terminal
	// dial while the credential switch is still open.
	if err := switchstate.AdmitTerminal(serverID, generation); err != nil {
		reason := "agent terminal rejected: credentials superseded by reinstall"
		if errors.Is(err, switchstate.ErrSwitchInProgress) {
			reason = "agent terminal rejected: reinstall in progress"
		}
		_ = ws.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason),
			time.Now().Add(time.Second),
		)
		_ = ws.Close()
		return nil
	}

	userConn, finish, ok := connection.UserTake(sessionID, serverID)
	if !ok || userConn == nil {
		if ok {
			finish()
		}
		_ = ws.WriteMessage(websocket.TextMessage, []byte("Terminal session not found or has expired.\n"))
		_ = ws.Close()
		return nil
	}

	var once sync.Once
	var wsWriteMu sync.Mutex
	var userWriteMu sync.Mutex
	done := make(chan struct{})

	cleanup := func() {
		once.Do(func() {
			close(done)
			_ = ws.Close()
			finish()
		})
	}
	// Track the established relay so a reinstall can tear it down even after
	// the Agent claimed the session (the pending-session registry no longer
	// holds it at that point).
	_, untrack := connection.TrackActiveTerminal(serverID, cleanup)
	defer untrack()
	wsutil.StartPing(c.Request().Context(), ws, &wsWriteMu, "passive terminal agent websocket ping")
	wsutil.StartPing(c.Request().Context(), userConn, &userWriteMu, "passive terminal browser websocket ping")

	// User WS -> Agent WS
	go func() {
		defer cleanup()
		for {
			mt, message, err := ws.ReadMessage()
			if err != nil {
				return
			}
			userWriteMu.Lock()
			err = userConn.WriteMessage(mt, message)
			userWriteMu.Unlock()
			if err != nil {
				return
			}
		}
	}()

	// Agent WS -> User WS
	go func() {
		defer cleanup()
		for {
			mt, message, err := userConn.ReadMessage()
			if err != nil {
				return
			}
			wsWriteMu.Lock()
			err = ws.WriteMessage(mt, message)
			wsWriteMu.Unlock()
			if err != nil {
				return
			}
		}
	}()

	<-done
	return nil
}
