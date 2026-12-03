package conn

import "sync"

var (
	stopMu       sync.Mutex
	inboundStops []func(int64)
)

// RegisterInboundStopper adds a function invoked when a server's inbound
// connections must be torn down. Multiple subsystems (the Agent main
// connection registry and Active terminal relays) register independent
// stoppers; all run on every stop.
func RegisterInboundStopper(stop func(int64)) {
	stopMu.Lock()
	inboundStops = append(inboundStops, stop)
	stopMu.Unlock()
}

func StopServer(serverId int64) {
	lock := lifecycleLock(serverId)
	lock.Lock()
	defer lock.Unlock()
	cancelReconcileRetry(serverId)
	stopServer(serverId)
}

func stopServer(serverId int64) {
	stopOutboundServer(serverId)
	stopInboundServer(serverId)
}

func stopOutboundServer(serverId int64) {
	mu.Lock()
	entry, exists := connectPool[serverId]
	if exists {
		delete(connectPool, serverId)
	}
	mu.Unlock()
	if exists {
		entry.cancel()
		if entry.done != nil {
			<-entry.done
		}
	}
}

func finishOutboundServer(serverID int64, entry *ServerEntry) {
	mu.Lock()
	if connectPool[serverID] == entry {
		delete(connectPool, serverID)
	}
	close(entry.done)
	mu.Unlock()
}

func stopInboundServer(serverId int64) {
	stopMu.Lock()
	stoppers := append([]func(int64){}, inboundStops...)
	stopMu.Unlock()
	for _, stop := range stoppers {
		stop(serverId)
	}
}
