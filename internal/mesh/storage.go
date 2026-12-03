package mesh

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// PeerStorage persists the peer records. It is the source of truth for which
// peers exist and which session is current for each of them.
type PeerStorage interface {
	// Get returns the stored peer, or ErrPeerNotFound.
	Get(name string) (Peer, error)
	// Put inserts or replaces a peer record.
	Put(peer Peer) error
	// Delete removes a peer record. Removing an unknown peer returns
	// ErrPeerNotFound, so a repeated deletion is reported rather than ignored.
	Delete(name string) error
	// List returns all stored peers, sorted by name.
	List() ([]Peer, error)
}

// MemoryPeerStorage is an in-memory PeerStorage, useful for tests.
type MemoryPeerStorage struct {
	mtx   sync.RWMutex
	peers map[string]Peer
}

// NewMemoryPeerStorage creates an empty in-memory peer storage.
func NewMemoryPeerStorage() *MemoryPeerStorage {
	return &MemoryPeerStorage{peers: map[string]Peer{}}
}

// Get implements PeerStorage.
func (s *MemoryPeerStorage) Get(name string) (Peer, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	peer, ok := s.peers[name]
	if !ok {
		return Peer{}, peerNotFound(name)
	}
	return peer, nil
}

// Put implements PeerStorage.
func (s *MemoryPeerStorage) Put(peer Peer) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.peers[peer.Name] = peer
	return nil
}

// Delete implements PeerStorage.
func (s *MemoryPeerStorage) Delete(name string) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if _, ok := s.peers[name]; !ok {
		return peerNotFound(name)
	}
	delete(s.peers, name)
	return nil
}

// List implements PeerStorage.
func (s *MemoryPeerStorage) List() ([]Peer, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	peers := make([]Peer, 0, len(s.peers))
	for _, peer := range s.peers {
		peers = append(peers, peer)
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].Name < peers[j].Name })
	return peers, nil
}

// FilePeerStorage keeps the peer records in a JSON file. Every change is
// written with an atomic rename, so the file always holds a complete snapshot
// that can be reloaded after a restart.
type FilePeerStorage struct {
	mtx  sync.RWMutex
	path string
}

// NewFilePeerStorage loads the peer records from path, creating the parent
// directory and the file when they do not exist yet.
func NewFilePeerStorage(path string) (*FilePeerStorage, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("creating peer storage directory: %w", err)
	}
	storage := &FilePeerStorage{path: path}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err := storage.write(map[string]Peer{}); err != nil {
			return nil, err
		}
	}
	return storage, nil
}

func (s *FilePeerStorage) read() (map[string]Peer, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, fmt.Errorf("reading peer storage: %w", err)
	}
	peers := map[string]Peer{}
	if len(data) == 0 {
		return peers, nil
	}
	if err := json.Unmarshal(data, &peers); err != nil {
		return nil, fmt.Errorf("decoding peer storage: %w", err)
	}
	return peers, nil
}

func (s *FilePeerStorage) write(peers map[string]Peer) error {
	data, err := json.MarshalIndent(peers, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding peer storage: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".peers-*.tmp")
	if err != nil {
		return fmt.Errorf("writing peer storage: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing peer storage: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing peer storage: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("writing peer storage: %w", err)
	}
	return nil
}

// Get implements PeerStorage.
func (s *FilePeerStorage) Get(name string) (Peer, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	peers, err := s.read()
	if err != nil {
		return Peer{}, err
	}
	peer, ok := peers[name]
	if !ok {
		return Peer{}, peerNotFound(name)
	}
	return peer, nil
}

// Put implements PeerStorage.
func (s *FilePeerStorage) Put(peer Peer) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	peers, err := s.read()
	if err != nil {
		return err
	}
	peers[peer.Name] = peer
	return s.write(peers)
}

// Delete implements PeerStorage.
func (s *FilePeerStorage) Delete(name string) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	peers, err := s.read()
	if err != nil {
		return err
	}
	if _, ok := peers[name]; !ok {
		return peerNotFound(name)
	}
	delete(peers, name)
	return s.write(peers)
}

// List implements PeerStorage.
func (s *FilePeerStorage) List() ([]Peer, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	peers, err := s.read()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(peers))
	for name := range peers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Peer, 0, len(names))
	for _, name := range names {
		out = append(out, peers[name])
	}
	return out, nil
}
