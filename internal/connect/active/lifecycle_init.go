package active

func init() {
	RegisterShellStopper(func(serverID int64) { StopServerShells(serverID) })
}
