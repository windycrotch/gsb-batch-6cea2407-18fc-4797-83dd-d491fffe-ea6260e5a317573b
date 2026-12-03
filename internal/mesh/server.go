package mesh

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/rs/zerolog"
)

// AppExposer publishes the applications exposed by peers: the NGINX
// configuration that proxies to the peer through the tunnel, plus the
// Kubernetes Service manifest that makes them reachable. Snapshot and Restore
// make a batch of changes reversible, which is what peer removal needs when a
// later step fails.
type AppExposer interface {
	Expose(app App) error
	Withdraw(app App) error
	Snapshot() Snapshot
	Restore(snapshot Snapshot) error
}

// Snapshot is an opaque copy of the exposer state.
type Snapshot interface{}

// AppSource lists the applications exposed by this side of the mesh, which are
// returned to peers in every sync response.
type AppSource interface {
	List() ([]App, error)
}

// MetadataStorage keeps the metadata last synced by each peer.
type MetadataStorage interface {
	Get(peer string) (Metadata, error)
	// Peek returns the peer's metadata without reporting ErrPeerNotFound; an
	// absent peer yields nil. Used to capture a rollback value.
	Peek(peer string) Metadata
	Set(peer string, metadata Metadata) error
	Delete(peer string) error
}

// MemoryMetadataStorage is an in-memory MetadataStorage.
type MemoryMetadataStorage struct {
	mtx  sync.RWMutex
	data map[string]Metadata
}

// NewMemoryMetadataStorage creates an empty metadata storage.
func NewMemoryMetadataStorage() *MemoryMetadataStorage {
	return &MemoryMetadataStorage{data: map[string]Metadata{}}
}

// Get implements MetadataStorage.
func (s *MemoryMetadataStorage) Get(peer string) (Metadata, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	metadata, ok := s.data[peer]
	if !ok {
		return Metadata{}, nil
	}
	return cloneMetadata(metadata), nil
}

// Peek implements MetadataStorage.
func (s *MemoryMetadataStorage) Peek(peer string) Metadata {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return cloneMetadata(s.data[peer])
}

// Set implements MetadataStorage.
func (s *MemoryMetadataStorage) Set(peer string, metadata Metadata) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.data[peer] = cloneMetadata(metadata)
	return nil
}

// Delete implements MetadataStorage.
func (s *MemoryMetadataStorage) Delete(peer string) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	delete(s.data, peer)
	return nil
}

// MemoryAppSource is a mutable in-memory AppSource.
type MemoryAppSource struct {
	mtx  sync.RWMutex
	apps []App
}

// NewMemoryAppSource creates an empty app source.
func NewMemoryAppSource() *MemoryAppSource {
	return &MemoryAppSource{}
}

// Set replaces the applications exposed by this side.
func (s *MemoryAppSource) Set(apps []App) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.apps = cloneApps(apps)
}

// List implements AppSource.
func (s *MemoryAppSource) List() ([]App, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return cloneApps(s.apps), nil
}

// Server is the peer-mesh server. All pairing, sync and deletion operations run
// under one mutex: a sync request can never interleave with the removal of the
// peer it belongs to, so a removal cannot be undone by a request that was
// already in flight.
type Server struct {
	name     string
	internal string // internal (VPN) IP of the server
	storage  PeerStorage
	tunnel   TunnelConfigStore
	exposer  AppExposer
	registry *appRegistry
	apps     AppSource
	metadata MetadataStorage
	logger   zerolog.Logger

	mtx sync.Mutex
}

// publishedState is a peer's published footprint, captured so a failed pairing
// can be rolled back to the previous session.
type publishedState struct {
	apps     []App
	metadata Metadata
}

// Options groups the dependencies of the mesh server.
type Options struct {
	// Name is this server's name, returned to pairing peers.
	Name     string
	Internal string // internal (VPN) IP, e.g. 192.168.11.1
	Storage  PeerStorage
	Tunnel   TunnelConfigStore
	Exposer  AppExposer
	Apps     AppSource
	Metadata MetadataStorage
	Logger   zerolog.Logger
}

// NewServer creates a peer-mesh server.
func NewServer(opts Options) (*Server, error) {
	switch {
	case opts.Name == "":
		return nil, errors.New("mesh server name is required")
	case opts.Storage == nil:
		return nil, errors.New("peer storage is required")
	case opts.Tunnel == nil:
		return nil, errors.New("tunnel configuration store is required")
	case opts.Exposer == nil:
		return nil, errors.New("app exposer is required")
	case opts.Apps == nil:
		return nil, errors.New("app source is required")
	case opts.Metadata == nil:
		return nil, errors.New("metadata storage is required")
	}
	return &Server{
		name:     opts.Name,
		internal: opts.Internal,
		storage:  opts.Storage,
		tunnel:   opts.Tunnel,
		exposer:  opts.Exposer,
		registry: newAppRegistry(opts.Exposer),
		apps:     opts.Apps,
		metadata: opts.Metadata,
		logger:   opts.Logger,
	}, nil
}

// Pair registers a peer and assigns it a tunnel IP. Every successful pairing
// starts a new session for the peer: everything published for the previous
// session is withdrawn, a fresh session is minted, and sync requests that still
// carry the old session are rejected from then on.
func (s *Server) Pair(req PairRequest) (PairResponse, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if req.Name == "" || req.PublicKey == "" {
		return PairResponse{}, fmt.Errorf("%w: name and public key are required", ErrInvalidRequest)
	}

	existing, err := s.storage.Get(req.Name)
	isNew := errors.Is(err, ErrPeerNotFound)
	if err != nil && !isNew {
		return PairResponse{}, err
	}
	if !isNew && existing.PublicKey != req.PublicKey {
		return PairResponse{}, fmt.Errorf("%w: %s", ErrPeerKeyMismatch, req.Name)
	}

	peer := existing
	if isNew {
		ip, allocErr := s.allocateIP()
		if allocErr != nil {
			return PairResponse{}, allocErr
		}
		peer = Peer{Name: req.Name, PublicKey: req.PublicKey, IP: ip}
	}
	peer.Session = newSessionID()

	oldPublished := &publishedState{apps: s.registry.appsOf(peer.Name), metadata: s.metadata.Peek(peer.Name)}

	// 1. Withdraw everything published for the previous session.
	if !isNew {
		if withdrawErr := s.registry.withdrawAll(peer.Name); withdrawErr != nil {
			return PairResponse{}, withdrawErr
		}
		if metadataErr := s.metadata.Delete(peer.Name); metadataErr != nil {
			_ = s.registry.forceSet(peer.Name, oldPublished.apps)
			return PairResponse{}, metadataErr
		}
	}

	// 2. Write the tunnel configuration with the peer's new session entry.
	if tunnelErr := s.tunnel.Replace(s.tunnelPeersWith(peer)); tunnelErr != nil {
		if !isNew {
			_ = s.restorePublished(peer.Name, oldPublished)
		}
		return PairResponse{}, tunnelErr
	}

	// 3. Persist the new peer record. Its session becomes current only when
	// the record is stored, so either everything switches to the new session
	// or nothing does.
	if putErr := s.storage.Put(peer); putErr != nil {
		_ = s.tunnel.Replace(s.tunnelPeers())
		if !isNew {
			_ = s.restorePublished(peer.Name, oldPublished)
		}
		return PairResponse{}, putErr
	}

	s.logger.Info().Str("peer", peer.Name).Str("ip", peer.IP).Bool("new", isNew).Msg("paired peer")
	return PairResponse{
		Name:             s.name,
		AssignedIP:       peer.IP,
		Session:          peer.Session,
		InternalServerIP: s.internal,
	}, nil
}

// restorePublished re-publishes the applications and metadata captured before
// a failed re-pairing.
func (s *Server) restorePublished(name string, state *publishedState) error {
	if state == nil {
		return nil
	}
	_ = s.registry.update(name, state.apps)
	return s.metadata.Set(name, state.metadata)
}

// Sync applies the application list a peer sent. The peer must still exist and
// the request must carry the session of its current pairing; otherwise the
// request is rejected without touching the published applications.
func (s *Server) Sync(req SyncRequest) (SyncResponse, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if req.Peer == "" {
		return SyncResponse{}, fmt.Errorf("%w: peer is required", ErrInvalidRequest)
	}
	peer, err := s.storage.Get(req.Peer)
	if err != nil {
		return SyncResponse{}, err
	}
	if req.Session != peer.Session {
		s.logger.Warn().Str("peer", req.Peer).Msg("rejected sync from a stale peer session")
		return SyncResponse{}, fmt.Errorf("%w: %s", ErrStaleSession, req.Peer)
	}

	apps := make([]App, 0, len(req.Apps))
	for _, app := range req.Apps {
		if app.Name == "" || app.Address == "" {
			return SyncResponse{}, fmt.Errorf("%w: app name and address are required", ErrInvalidRequest)
		}
		app.Peer = req.Peer
		apps = append(apps, app)
	}

	oldApps := s.registry.appsOf(req.Peer)
	oldMetadata, _ := s.metadata.Get(req.Peer)
	snapshot := s.exposer.Snapshot()

	if syncErr := s.registry.update(req.Peer, apps); syncErr != nil {
		return SyncResponse{}, syncErr
	}
	if metadataErr := s.metadata.Set(req.Peer, req.Metadata); metadataErr != nil {
		_ = s.exposer.Restore(snapshot)
		_ = s.registry.forceSet(req.Peer, oldApps)
		_ = s.metadata.Set(req.Peer, oldMetadata)
		return SyncResponse{}, metadataErr
	}

	ownApps, listErr := s.apps.List()
	if listErr != nil {
		_ = s.exposer.Restore(snapshot)
		_ = s.registry.forceSet(req.Peer, oldApps)
		_ = s.metadata.Set(req.Peer, oldMetadata)
		return SyncResponse{}, listErr
	}
	if ownApps == nil {
		ownApps = []App{}
	}
	return SyncResponse{Peer: s.name, Apps: ownApps}, nil
}

// DeletePeer removes a peer in one converging operation: its applications are
// withdrawn, its WireGuard entry is dropped, its metadata is deleted and its
// stored record is erased. If any step fails, the steps already applied are
// rolled back and the peer keeps working, including sync. A peer that does not
// exist yields ErrPeerNotFound.
func (s *Server) DeletePeer(name string) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if _, err := s.storage.Get(name); err != nil {
		return err
	}
	oldApps := s.registry.appsOf(name)
	oldMetadata, _ := s.metadata.Get(name)

	// Withdraw the peer's applications and metadata first. The session stays
	// in storage until the tunnel configuration has been written, so a sync
	// that was queued behind this deletion is rejected by the session check
	// instead of republishing anything.
	if withdrawErr := s.registry.withdrawAll(name); withdrawErr != nil {
		return withdrawErr
	}
	if metadataErr := s.metadata.Delete(name); metadataErr != nil {
		_ = s.registry.update(name, oldApps)
		return metadataErr
	}

	// Drop the peer from the tunnel configuration before deleting the record:
	// while the record still exists, a failed write can be rolled back to a
	// state in which the peer is fully usable.
	if tunnelErr := s.tunnel.Replace(s.tunnelPeersExcept(name)); tunnelErr != nil {
		_ = s.metadata.Set(name, oldMetadata)
		_ = s.registry.update(name, oldApps)
		return tunnelErr
	}
	if deleteErr := s.storage.Delete(name); deleteErr != nil {
		_ = s.metadata.Set(name, oldMetadata)
		_ = s.registry.update(name, oldApps)
		_ = s.tunnel.Replace(s.tunnelPeers())
		return deleteErr
	}
	s.logger.Info().Str("peer", name).Msg("removed peer")
	return nil
}

// ListPeers returns the stored peers.
func (s *Server) ListPeers() ([]Peer, error) {
	return s.storage.List()
}

// MetadataOf returns the metadata last synced by a peer.
func (s *Server) MetadataOf(name string) (Metadata, error) {
	return s.metadata.Get(name)
}

// LocalApps returns the applications exposed by this side.
func (s *Server) LocalApps() ([]App, error) {
	return s.apps.List()
}

func (s *Server) allocateIP() (string, error) {
	used := map[string]bool{}
	peers, err := s.storage.List()
	if err != nil {
		return "", err
	}
	for _, peer := range peers {
		used[peer.IP] = true
	}
	// Tunnel addresses live in the server's own subnet: the server owns .1 and
	// peers get the next free address.
	prefix := subnetPrefix(s.internal)
	if prefix == "" {
		return "", fmt.Errorf("invalid internal IP %q", s.internal)
	}
	const first, last = 2, 254
	for i := first; i <= last; i++ {
		candidate := fmt.Sprintf("%s.%d", prefix, i)
		if !used[candidate] {
			return candidate, nil
		}
	}
	return "", errors.New("no free tunnel IP addresses left")
}

// subnetPrefix turns the server's internal IP into the /24 prefix used for
// peer addresses, e.g. "192.168.11.1" becomes "192.168.11".
func subnetPrefix(internal string) string {
	if index := strings.LastIndex(internal, "."); index > 0 {
		return internal[:index]
	}
	return ""
}

func (s *Server) tunnelPeers() []TunnelPeer {
	peers, err := s.storage.List()
	if err != nil {
		return nil
	}
	out := make([]TunnelPeer, 0, len(peers))
	for _, peer := range peers {
		out = append(out, tunnelPeerOf(peer))
	}
	return out
}

func (s *Server) tunnelPeersExcept(name string) []TunnelPeer {
	peers, err := s.storage.List()
	if err != nil {
		return nil
	}
	out := make([]TunnelPeer, 0, len(peers))
	for _, peer := range peers {
		if peer.Name != name {
			out = append(out, tunnelPeerOf(peer))
		}
	}
	return out
}

// tunnelPeersWith returns the stored peers with the given peer replacing its
// entry. Used while pairing, when the peer's new record is not stored yet.
func (s *Server) tunnelPeersWith(peer Peer) []TunnelPeer {
	peers, err := s.storage.List()
	if err != nil {
		return []TunnelPeer{tunnelPeerOf(peer)}
	}
	out := make([]TunnelPeer, 0, len(peers)+1)
	for _, existing := range peers {
		if existing.Name != peer.Name {
			out = append(out, tunnelPeerOf(existing))
		}
	}
	return append(out, tunnelPeerOf(peer))
}
