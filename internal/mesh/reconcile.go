package mesh

import (
	"fmt"
	"sort"
)

// PublishedAppLister is implemented by exposers that can report what they have
// published, which lets the server reconcile its files with the stored peers at
// startup.
type PublishedAppLister interface {
	PublishedApps() []App
}

// Reconcile makes the tunnel configuration and the published applications
// agree with the stored peer records. It is meant to run once at startup:
// applications and tunnel entries left behind by peers that are no longer
// stored are withdrawn, and the tunnel configuration is rewritten from the
// stored peers.
func (s *Server) Reconcile() error {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	stored, err := s.storage.List()
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(stored))
	for _, peer := range stored {
		known[peer.Name] = true
	}

	// Withdraw everything published for a peer that is no longer stored.
	if lister, ok := s.exposer.(PublishedAppLister); ok {
		apps := lister.PublishedApps()
		sort.Slice(apps, func(i, j int) bool {
			if apps[i].Peer != apps[j].Peer {
				return apps[i].Peer < apps[j].Peer
			}
			return apps[i].Name < apps[j].Name
		})
		for _, app := range apps {
			if known[app.Peer] {
				continue
			}
			if withdrawErr := s.exposer.Withdraw(app); withdrawErr != nil {
				return fmt.Errorf("withdrawing stale app %s/%s: %w", app.Peer, app.Name, withdrawErr)
			}
		}
	}

	// Rewrite the tunnel configuration from the stored peers so it can never
	// carry an entry without a matching record.
	return s.tunnel.Replace(s.tunnelPeers())
}
