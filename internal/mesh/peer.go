// Package mesh implements the server side of the Wormhole peer mesh.
//
// A server accepts pairing requests from clients, assigns each of them a tunnel
// IP, keeps the WireGuard configuration in sync with the stored peers and
// exchanges the list of exposed applications with every peer. Applications
// exposed by a peer are published locally with NGINX configuration and a
// Kubernetes Service manifest.
//
// Removing a peer (DELETE /api/peers/v1/{name}) is a converging revocation: the
// peer's applications, its WireGuard entry and its persisted record all
// disappear together, and the peer's session is revoked so that a sync request
// already in flight — or one that arrives late from the same session — can no
// longer write its applications back. A failed removal rolls back to the state
// before the request, leaving the peer able to sync again.
package mesh

import (
	"errors"
	"fmt"
)

// Errors returned by the mesh server.
var (
	// ErrPeerNotFound is returned when a peer name is unknown, for example on
	// DELETE of an already removed peer or on a sync from a removed peer.
	ErrPeerNotFound = errors.New("peer not found")

	// ErrPeerKeyMismatch is returned when pairing reuses the name of a known
	// peer with a different WireGuard public key.
	ErrPeerKeyMismatch = errors.New("peer is already registered with a different public key")

	// ErrStaleSession is returned when a sync request carries the session of a
	// previous pairing of the peer. Its applications must never replace the
	// applications of the current session.
	ErrStaleSession = errors.New("sync request is from a stale peer session")

	// ErrInvalidRequest is returned for malformed pairing or sync payloads.
	ErrInvalidRequest = errors.New("invalid request")
)

// Peer is a stored peer record. Session identifies the current pairing of the
// peer: every successful pairing mints a new session, and sync requests are
// only accepted when they carry the stored session.
type Peer struct {
	Name      string `json:"name"`
	PublicKey string `json:"publicKey"`
	IP        string `json:"ip"`
	Session   string `json:"session"`
}

// App is an application exposed by one side of the mesh. For a remote app,
// Address is the peer-side address reachable through the tunnel.
type App struct {
	Name         string `json:"name"`
	Address      string `json:"address"`
	Peer         string `json:"peer,omitempty"`
	OriginalPort int32  `json:"originalPort,omitempty"`
}

// Metadata is opaque key/value data the peer sends with its sync request.
type Metadata map[string]string

// PairRequest is the body of a pairing request.
type PairRequest struct {
	Name      string `json:"name"`
	PublicKey string `json:"publicKey"`
}

// PairResponse is returned to a successfully paired peer.
type PairResponse struct {
	Name             string `json:"name"`
	PublicKey        string `json:"publicKey"`
	AssignedIP       string `json:"assigned_ip"`
	Session          string `json:"session"`
	InternalServerIP string `json:"internal_server_ip"`
}

// SyncRequest is the application list a peer sends over the tunnel. Session is
// the session assigned during the peer's current pairing.
type SyncRequest struct {
	Peer     string   `json:"peer"`
	Session  string   `json:"session"`
	Apps     []App    `json:"apps"`
	Metadata Metadata `json:"metadata,omitempty"`
}

// SyncResponse carries the server's own exposed applications back to the peer.
type SyncResponse struct {
	Peer string `json:"peer"`
	Apps []App  `json:"apps"`
}

func cloneApps(in []App) []App {
	if in == nil {
		return nil
	}
	out := make([]App, len(in))
	copy(out, in)
	return out
}

func cloneMetadata(in Metadata) Metadata {
	if in == nil {
		return nil
	}
	out := make(Metadata, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func peerNotFound(name string) error {
	return fmt.Errorf("%w: %s", ErrPeerNotFound, name)
}
