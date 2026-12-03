package connection

import (
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type sessionInfo struct {
	serverID int64
	conn     *websocket.Conn
	timer    sessionTimer
	done     chan struct{}
	once     sync.Once
}

type sessionTimer interface {
	Stop() bool
}

type sessionTimerFactory func(time.Duration, func()) sessionTimer

var (
	sessionConnections = make(map[string]*sessionInfo)
	sessionMu          sync.Mutex
)

const sessionTimeout = 30 * time.Second

// activeTerminal is an established terminal relay: the Agent has claimed the
// session and is now bridging bytes between its own websocket and the user's
// browser websocket. It is tracked separately from pending sessions because
// UserTake removes the pending entry the moment the Agent claims it.
type activeTerminal struct {
	serverID int64
	closeFn  func()
}

var (
	activeTerminals   = make(map[uint64]*activeTerminal)
	activeTerminalSeq uint64
	activeTerminalMu  sync.Mutex
)

// TrackActiveTerminal registers a live terminal relay for a server and returns
// an ID and a removal function. Reinstall eviction closes every relay tracked
// here so an already-open terminal cannot keep operating a reinstalled host.
func TrackActiveTerminal(serverID int64, closeFn func()) (uint64, func()) {
	activeTerminalMu.Lock()
	activeTerminalSeq++
	id := activeTerminalSeq
	activeTerminals[id] = &activeTerminal{serverID: serverID, closeFn: closeFn}
	activeTerminalMu.Unlock()
	return id, func() { removeActiveTerminal(id) }
}

func removeActiveTerminal(id uint64) {
	activeTerminalMu.Lock()
	delete(activeTerminals, id)
	activeTerminalMu.Unlock()
}

// CloseServerActiveTerminals closes every established terminal relay bound to
// the server and returns how many were closed.
func CloseServerActiveTerminals(serverID int64) int {
	activeTerminalMu.Lock()
	evicted := make([]*activeTerminal, 0)
	for id, terminal := range activeTerminals {
		if terminal.serverID == serverID {
			delete(activeTerminals, id)
			evicted = append(evicted, terminal)
		}
	}
	activeTerminalMu.Unlock()
	for _, terminal := range evicted {
		terminal.closeFn()
	}
	return len(evicted)
}

func UserSet(sessionID string, serverID int64, conn *websocket.Conn) (<-chan struct{}, func()) {
	return userSet(sessionID, serverID, conn, func(timeout time.Duration, callback func()) sessionTimer {
		return time.AfterFunc(timeout, callback)
	})
}

func userSet(sessionID string, serverID int64, conn *websocket.Conn, newTimer sessionTimerFactory) (<-chan struct{}, func()) {
	info := &sessionInfo{
		serverID: serverID,
		conn:     conn,
		done:     make(chan struct{}),
	}

	sessionMu.Lock()
	oldInfo := sessionConnections[sessionID]
	sessionConnections[sessionID] = info
	info.timer = newTimer(sessionTimeout, func() {
		removeUserSession(sessionID, info)
	})
	sessionMu.Unlock()

	if oldInfo != nil {
		closeUserSession(oldInfo)
	}
	return info.done, func() { removeUserSession(sessionID, info) }
}

func UserTake(sessionID string, serverID int64) (*websocket.Conn, func(), bool) {
	sessionMu.Lock()
	info, ok := sessionConnections[sessionID]
	if !ok || info.serverID != serverID {
		sessionMu.Unlock()
		return nil, nil, false
	}

	delete(sessionConnections, sessionID)
	if info.timer != nil {
		info.timer.Stop()
	}
	sessionMu.Unlock()

	return info.conn, func() { closeUserSession(info) }, true
}

func removeUserSession(sessionID string, expected *sessionInfo) {
	sessionMu.Lock()
	info, exists := sessionConnections[sessionID]
	if !exists || info != expected {
		sessionMu.Unlock()
		return
	}
	delete(sessionConnections, sessionID)
	sessionMu.Unlock()

	closeUserSession(info)
}

// CloseServerSessions evicts every pending terminal session bound to the
// server. A reinstall calls it so browsers waiting for an Agent terminal
// receive an immediate disconnect instead of hanging until their 30s timeout
// or connecting through a stale Agent-side websocket.
func CloseServerSessions(serverID int64) int {
	sessionMu.Lock()
	evicted := make([]*sessionInfo, 0)
	for sessionID, info := range sessionConnections {
		if info.serverID == serverID {
			delete(sessionConnections, sessionID)
			evicted = append(evicted, info)
		}
	}
	sessionMu.Unlock()
	for _, info := range evicted {
		closeUserSession(info)
	}
	return len(evicted)
}

// closeAllUserSessions is the connection-package internal alias used by the
// main connection lifecycle.
func closeAllUserSessions(serverID int64) {
	CloseServerSessions(serverID)
}

func closeUserSession(info *sessionInfo) {
	info.once.Do(func() {
		if info.timer != nil {
			info.timer.Stop()
		}
		if info.conn != nil {
			_ = info.conn.Close()
		}
		close(info.done)
	})
}
