package mesh

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
)

// appRegistry tracks which applications are currently published for each peer
// and applies the diff to the exposer. It is the single place that decides
// which app belongs to a peer, so a peer's published set can be withdrawn
// completely even if the peer never syncs again.
//
// The Server holds its own mutex around every call into the registry; the
// registry's own lock only protects the recorded map when it is read directly.
type appRegistry struct {
	exposer AppExposer
	mtx     sync.RWMutex
	apps    map[string][]App
}

func newAppRegistry(exposer AppExposer) *appRegistry {
	return &appRegistry{exposer: exposer, apps: map[string][]App{}}
}

// appsOf returns the applications currently published for a peer, in stable
// name order.
func (r *appRegistry) appsOf(peer string) []App {
	r.mtx.RLock()
	defer r.mtx.RUnlock()
	return cloneApps(r.apps[peer])
}

// forceSet records a published set without touching the exposer. Used when the
// exposer has already been restored from a snapshot.
func (r *appRegistry) forceSet(peer string, apps []App) error {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	if len(apps) == 0 {
		delete(r.apps, peer)
		return nil
	}
	r.apps[peer] = cloneApps(apps)
	return nil
}

// update diffs the peer's published applications against the new list and
// applies the changes to the exposer. On failure the exposer is restored and
// the recorded set is left untouched.
func (r *appRegistry) update(peer string, apps []App) error {
	r.mtx.Lock()
	old := cloneApps(r.apps[peer])
	r.mtx.Unlock()

	snapshot := r.exposer.Snapshot()
	removed, added, changed := diffApps(old, apps)

	for _, app := range removed {
		if err := r.exposer.Withdraw(app); err != nil {
			_ = r.exposer.Restore(snapshot)
			return fmt.Errorf("withdrawing app %s/%s: %w", peer, app.Name, err)
		}
	}
	for _, change := range changed {
		if err := r.exposer.Withdraw(change.old); err != nil {
			_ = r.exposer.Restore(snapshot)
			return fmt.Errorf("withdrawing app %s/%s: %w", peer, change.old.Name, err)
		}
	}
	for _, app := range added {
		if err := r.exposer.Expose(app); err != nil {
			_ = r.exposer.Restore(snapshot)
			return fmt.Errorf("exposing app %s/%s: %w", peer, app.Name, err)
		}
	}
	for _, change := range changed {
		if err := r.exposer.Expose(change.new); err != nil {
			_ = r.exposer.Restore(snapshot)
			return fmt.Errorf("exposing app %s/%s: %w", peer, change.new.Name, err)
		}
	}

	r.forceSet(peer, apps)
	return nil
}

// withdrawAll removes every application published for a peer and forgets the
// recorded set. On failure the exposer is restored and nothing changes.
func (r *appRegistry) withdrawAll(peer string) error {
	r.mtx.RLock()
	published := cloneApps(r.apps[peer])
	r.mtx.RUnlock()

	snapshot := r.exposer.Snapshot()
	for _, app := range published {
		if err := r.exposer.Withdraw(app); err != nil {
			_ = r.exposer.Restore(snapshot)
			return fmt.Errorf("withdrawing app %s/%s: %w", peer, app.Name, err)
		}
	}
	_ = r.forceSet(peer, nil)
	return nil
}

type appChange struct {
	old, new App
}

func diffApps(old, next []App) (removed []App, added []App, changed []appChange) {
	oldByName := make(map[string]App, len(old))
	for _, app := range old {
		oldByName[app.Name] = app
	}
	nextByName := make(map[string]App, len(next))
	for _, app := range next {
		nextByName[app.Name] = app
	}

	for name, oldApp := range oldByName {
		newApp, ok := nextByName[name]
		if !ok {
			removed = append(removed, oldApp)
			continue
		}
		if newApp.Address != oldApp.Address {
			changed = append(changed, appChange{old: oldApp, new: newApp})
		}
	}
	for name, newApp := range nextByName {
		if _, ok := oldByName[name]; !ok {
			added = append(added, newApp)
		}
	}
	sort.Slice(removed, func(i, j int) bool { return removed[i].Name < removed[j].Name })
	sort.Slice(added, func(i, j int) bool { return added[i].Name < added[j].Name })
	sort.Slice(changed, func(i, j int) bool { return changed[i].new.Name < changed[j].new.Name })
	return removed, added, changed
}

func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func tunnelPeerOf(peer Peer) TunnelPeer {
	return TunnelPeer{
		Name:       peer.Name,
		PublicKey:  peer.PublicKey,
		AllowedIPs: fmt.Sprintf("%s/32", peer.IP),
	}
}
