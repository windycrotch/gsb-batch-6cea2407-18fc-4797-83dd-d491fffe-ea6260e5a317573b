package connection

import (
	"context"
	"mosona-manager/internal/connect/conn"
	switchstate "mosona-manager/internal/connect/switch"
	"sync"
	"sync/atomic"

	"github.com/gorilla/websocket"
)

func init() {
	conn.RegisterInboundStopper(MainClose)
}

type ManagedConn struct {
	conn         *websocket.Conn
	writeMu      sync.Mutex
	stateMu      sync.RWMutex
	closed       atomic.Bool
	closeFn      func() error
	statusCtx    context.Context
	cancelStatus context.CancelFunc
	serverID     int64
	generation   int64
	registerID   uint64
}

var (
	mainConnections = make(map[int64]*ManagedConn)
	mu              sync.RWMutex
	registerSeq     uint64
)

func MainSet(serverId int64, conn *websocket.Conn) *ManagedConn {
	statusCtx, cancelStatus := context.WithCancel(context.Background())
	managed := &ManagedConn{
		conn:         conn,
		closeFn:      conn.Close,
		statusCtx:    statusCtx,
		cancelStatus: cancelStatus,
		serverID:     serverId,
		generation:   0,
	}
	mainSetManaged(serverId, managed)
	return managed
}

// MainSetGeneration admits an inbound Agent main connection that
// authenticated against the given credential generation. While a reinstall
// switch is active, connections of an older generation are rejected with
// switchstate.ErrGenerationSuperseded so a stale Agent cannot reconnect after
// eviction. The returned ManagedConn is only registered on success.
func MainSetGeneration(serverId int64, generation int64, conn *websocket.Conn) (*ManagedConn, error) {
	mu.Lock()
	registerSeq++
	registerID := registerSeq
	mu.Unlock()

	if err := switchstate.RegisterConnection(serverId, generation, registerID); err != nil {
		return nil, err
	}

	statusCtx, cancelStatus := context.WithCancel(context.Background())
	managed := &ManagedConn{
		conn:         conn,
		closeFn:      conn.Close,
		statusCtx:    statusCtx,
		cancelStatus: cancelStatus,
		serverID:     serverId,
		generation:   generation,
		registerID:   registerID,
	}
	mainSetManaged(serverId, managed)
	return managed, nil
}

func mainSetManaged(serverId int64, managed *ManagedConn) {
	mu.Lock()
	old := mainConnections[serverId]
	mainConnections[serverId] = managed
	mu.Unlock()
	if old != nil {
		old.Close()
	}
}

func MainGet(serverId int64) (*ManagedConn, bool) {
	mu.RLock()
	defer mu.RUnlock()
	conn, ok := mainConnections[serverId]
	return conn, ok
}

func MainRemove(serverId int64, managed *ManagedConn) {
	mu.Lock()
	defer mu.Unlock()
	if mainConnections[serverId] == managed {
		delete(mainConnections, serverId)
	}
	if managed.registerID != 0 {
		switchstate.UnregisterConnection(serverId, managed.registerID)
	}
}

func MainClose(serverId int64) {
	mu.Lock()
	managed, ok := mainConnections[serverId]
	if ok {
		delete(mainConnections, serverId)
	}
	mu.Unlock()
	if ok {
		managed.Close()
	}
	// Evict every terminal session still pinned to this server: pending
	// sessions waiting for an Agent, and established relays already bridging
	// bytes. The browser side fails fast instead of hanging or continuing to
	// operate a machine whose credentials were just replaced.
	closeAllUserSessions(serverId)
	CloseServerActiveTerminals(serverId)
}

func (c *ManagedConn) Close() {
	if c.closed.CompareAndSwap(false, true) {
		c.cancelStatus()
		_ = c.closeFn()
	}
	c.stateMu.Lock()
	c.stateMu.Unlock()
}

func (c *ManagedConn) Closed() bool {
	return c.closed.Load()
}

// Generation returns the credential generation this connection authenticated
// against.
func (c *ManagedConn) Generation() int64 {
	return c.generation
}

func (c *ManagedConn) WhileOpen(fn func(context.Context)) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	if c.closed.Load() {
		return false
	}
	fn(c.statusCtx)
	return true
}

func (c *ManagedConn) WriteMessage(messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.WriteMessage(messageType, data)
}

func (c *ManagedConn) WriteMutex() *sync.Mutex {
	return &c.writeMu
}
