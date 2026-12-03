package aterminal

import (
	"context"
	"mosona-manager/internal/app/agent/connection"
	switchstate "mosona-manager/internal/connect/switch"
	pbTypes "mosona-manager/pkg/types"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/vmihailenco/msgpack/v5"
)

// switchPollInterval bounds how long a terminal waits for an Agent to claim
// its session before noticing that a reinstall started in the meantime.
const switchPollInterval = 200 * time.Millisecond

func terminalPassive(ctx context.Context, serverId int64, wsConn *websocket.Conn) error {
	id, err := uuid.NewRandom()
	if err != nil {
		_ = wsConn.WriteMessage(websocket.TextMessage, []byte("Failed to create a secure terminal session.\n"))
		return wsConn.Close()
	}

	ma, ok := connection.MainGet(serverId)
	if !ok {
		_ = wsConn.WriteMessage(websocket.TextMessage, []byte("Agent connection not found. Please ensure the agent is online and terminal access is enabled.\n"))
		return wsConn.Close()
	}

	done, remove := connection.UserSet(id.String(), serverId, wsConn)
	defer remove()

	d, _ := msgpack.Marshal(pbTypes.Msg{
		Code: "terminal",
		Data: []byte(id.String()),
	})
	if err := ma.WriteMessage(websocket.BinaryMessage, d); err != nil {
		_ = wsConn.WriteMessage(websocket.TextMessage, []byte("Failed to request terminal session: "+err.Error()+"\n"))
		return wsConn.Close()
	}

	switchTicker := time.NewTicker(switchPollInterval)
	defer switchTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			remove()
			return wsConn.Close()
		case <-done:
			return nil
		case <-switchTicker.C:
			// A reinstall while the session is pending evicts it; surface the
			// switch immediately instead of waiting out the session timeout.
			if switchstate.IsSwitching(serverId) {
				_ = wsConn.WriteMessage(websocket.TextMessage, []byte(reinstallInProgressMessage))
				return wsConn.Close()
			}
		}
	}
}
