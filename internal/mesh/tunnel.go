package mesh

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// TunnelPeer is one entry of the WireGuard configuration: a peer exposed by
// this server's tunnel, with its public key and the addresses routed through
// the tunnel.
type TunnelPeer struct {
	Name       string
	PublicKey  string
	AllowedIPs string
}

// TunnelConfig is the WireGuard configuration derived from the peer records.
type TunnelConfig struct {
	Address  string
	Peers    []TunnelPeer
	Revision int // incremented on each successful write
}

// TunnelConfigStore writes the WireGuard configuration and asks the tunnel
// process to reload it.
type TunnelConfigStore interface {
	// Load returns the current configuration.
	Load() TunnelConfig
	// Replace writes the given peer set as the new configuration and reloads
	// the tunnel. When writing or reloading fails, the previous configuration
	// stays in effect and no peer is retained: the caller must treat the error
	// as a failed change and roll back.
	Replace(peers []TunnelPeer) error
}

// MemoryTunnelConfigStore is an in-memory TunnelConfigStore for tests.
type MemoryTunnelConfigStore struct {
	mtx       sync.Mutex
	config    TunnelConfig
	failNextN int
}

// NewMemoryTunnelConfigStore creates an in-memory tunnel store.
func NewMemoryTunnelConfigStore(address string) *MemoryTunnelConfigStore {
	return &MemoryTunnelConfigStore{config: TunnelConfig{Address: address}}
}

// FailNext makes the next n Replace calls fail, simulating a WireGuard write
// failure.
func (s *MemoryTunnelConfigStore) FailNext(n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.failNextN = n
}

// Load implements TunnelConfigStore.
func (s *MemoryTunnelConfigStore) Load() TunnelConfig {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	out := s.config
	out.Peers = append([]TunnelPeer(nil), s.config.Peers...)
	return out
}

// Replace implements TunnelConfigStore.
func (s *MemoryTunnelConfigStore) Replace(peers []TunnelPeer) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.failNextN > 0 {
		s.failNextN--
		return fmt.Errorf("wireguard configuration update failed")
	}
	s.config.Peers = append([]TunnelPeer(nil), peers...)
	s.config.Revision++
	return nil
}

// FileTunnelConfigStore renders the WireGuard configuration into a file and
// reloads the tunnel through the injected reloader. The file is replaced
// atomically, so a failed write never leaves a truncated configuration behind.
type FileTunnelConfigStore struct {
	mtx      sync.Mutex
	path     string
	address  string
	reloader WireguardReloader
}

// WireguardReloader applies the WireGuard configuration to the running tunnel.
type WireguardReloader interface {
	Reload(configPath string) error
}

// NewFileTunnelConfigStore creates a store that writes to path.
func NewFileTunnelConfigStore(path, address string, reloader WireguardReloader) *FileTunnelConfigStore {
	return &FileTunnelConfigStore{path: path, address: address, reloader: reloader}
}

// Load implements TunnelConfigStore. It parses the configuration file written
// by Replace so that the persisted state and the store agree.
func (s *FileTunnelConfigStore) Load() TunnelConfig {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.load()
}

func (s *FileTunnelConfigStore) load() TunnelConfig {
	config := TunnelConfig{Address: s.address}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return config
	}
	config.Peers = parseTunnelPeers(string(data))
	return config
}

// Replace implements TunnelConfigStore.
func (s *FileTunnelConfigStore) Replace(peers []TunnelPeer) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	previous, previousErr := os.ReadFile(s.path)
	data := renderTunnelConfig(s.address, peers)
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".wireguard-*.tmp")
	if err != nil {
		return fmt.Errorf("writing wireguard configuration: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing wireguard configuration: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing wireguard configuration: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("writing wireguard configuration: %w", err)
	}
	if s.reloader != nil {
		if err := s.reloader.Reload(s.path); err != nil {
			// Put the previous file back so the tunnel configuration and the
			// persisted record stay consistent after a failed reload.
			if previousErr == nil {
				_ = os.WriteFile(s.path, previous, 0o600)
			} else {
				_ = os.Remove(s.path)
			}
			return fmt.Errorf("reloading wireguard configuration: %w", err)
		}
	}
	return nil
}

func renderTunnelConfig(address string, peers []TunnelPeer) []byte {
	var b strings.Builder
	b.WriteString("[Interface]\n")
	fmt.Fprintf(&b, "Address = %s\n\n", address)
	sorted := append([]TunnelPeer(nil), peers...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, peer := range sorted {
		b.WriteString("[Peer]\n")
		fmt.Fprintf(&b, "# %s\n", peer.Name)
		fmt.Fprintf(&b, "PublicKey = %s\n", peer.PublicKey)
		fmt.Fprintf(&b, "AllowedIPs = %s\n\n", peer.AllowedIPs)
	}
	return []byte(b.String())
}

func parseTunnelPeers(contents string) []TunnelPeer {
	var peers []TunnelPeer
	var name, publicKey, allowedIPs string
	flush := func() {
		if publicKey != "" {
			peers = append(peers, TunnelPeer{Name: name, PublicKey: publicKey, AllowedIPs: allowedIPs})
		}
		name, publicKey, allowedIPs = "", "", ""
	}
	for _, line := range strings.Split(contents, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "# "):
			name = strings.TrimPrefix(line, "# ")
		case strings.HasPrefix(line, "PublicKey"):
			publicKey = strings.TrimSpace(strings.TrimPrefix(line, "PublicKey"))
			publicKey = strings.TrimPrefix(publicKey, "=")
			publicKey = strings.TrimSpace(publicKey)
		case strings.HasPrefix(line, "AllowedIPs"):
			allowedIPs = strings.TrimSpace(strings.TrimPrefix(line, "AllowedIPs"))
			allowedIPs = strings.TrimPrefix(allowedIPs, "=")
			allowedIPs = strings.TrimSpace(allowedIPs)
		case line == "":
			flush()
		}
	}
	flush()
	return peers
}
