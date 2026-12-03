package active

import "sync"

// activeShell is a live Active Agent terminal relay (hub-side outbound
// websocket to the Agent plus the browser websocket). Reinstall must close
// these because they are independent of the monitoring state connection and
// would otherwise keep operating a machine whose Agent credentials changed.
type activeShell struct {
	serverID int64
	closeFn  func()
}

var (
	shellMu      sync.Mutex
	shells       = make(map[uint64]*activeShell)
	shellSeq     uint64
	shellStopper func(int64)
)

// TrackShell registers a live Active terminal and returns an ID plus a
// removal function.
func TrackShell(serverID int64, closeFn func()) (uint64, func()) {
	shellMu.Lock()
	shellSeq++
	id := shellSeq
	shells[id] = &activeShell{serverID: serverID, closeFn: closeFn}
	shellMu.Unlock()
	return id, func() {
		shellMu.Lock()
		delete(shells, id)
		shellMu.Unlock()
	}
}

// StopServerShells closes every Active terminal relay bound to the server.
func StopServerShells(serverID int64) int {
	shellMu.Lock()
	evicted := make([]*activeShell, 0)
	for id, shell := range shells {
		if shell.serverID == serverID {
			delete(shells, id)
			evicted = append(evicted, shell)
		}
	}
	shellMu.Unlock()
	for _, shell := range evicted {
		shell.closeFn()
	}
	return len(evicted)
}

// RegisterShellStopper lets the connection lifecycle package invoke active
// terminal eviction through conn.StopServer without importing this package
// there (avoids an import cycle).
func RegisterShellStopper(stop func(int64)) {
	shellMu.Lock()
	shellStopper = stop
	shellMu.Unlock()
}

// stopShellsViaHook invokes the registered stopper. It is a no-op when no
// stopper is registered.
func stopShellsViaHook(serverID int64) {
	shellMu.Lock()
	stop := shellStopper
	shellMu.Unlock()
	if stop != nil {
		stop(serverID)
	}
}
