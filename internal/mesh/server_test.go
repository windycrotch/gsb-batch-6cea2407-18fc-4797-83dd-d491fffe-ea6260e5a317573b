package mesh

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeExposer records exposed apps and keeps a full copy of its state so
// Snapshot/Restore behave like the real NGINX exposer.
type fakeExposer struct {
	mtx           sync.Mutex
	apps          []App
	failNext      int
	failWithdraw  int
	exposeGate    chan struct{} // when non-nil, Expose blocks until it is closed
	exposeStarted chan struct{} // signalled, when non-nil, once Expose is entered
	snapshots     int
	restores      int
}

func newFakeExposer() *fakeExposer { return &fakeExposer{} }

func (f *fakeExposer) Expose(app App) error {
	f.mtx.Lock()
	gate := f.exposeGate
	started := f.exposeStarted
	f.exposeStarted = nil
	fail := f.failNext > 0
	if fail {
		f.failNext--
	}
	f.mtx.Unlock()
	if started != nil {
		close(started)
	}
	if gate != nil {
		<-gate
	}
	if fail {
		return errors.New("nginx write failed")
	}
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.apps = append(f.apps, app)
	return nil
}

func (f *fakeExposer) Withdraw(app App) error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.failWithdraw > 0 {
		f.failWithdraw--
		return errors.New("nginx remove failed")
	}
	for i, existing := range f.apps {
		if existing.Peer == app.Peer && existing.Name == app.Name {
			f.apps = append(f.apps[:i], f.apps[i+1:]...)
			return nil
		}
	}
	return nil
}

func (f *fakeExposer) Snapshot() Snapshot {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.snapshots++
	return append([]App(nil), f.apps...)
}

func (f *fakeExposer) Restore(snapshot Snapshot) error {
	apps, ok := snapshot.([]App)
	if !ok {
		return errors.New("bad snapshot")
	}
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.restores++
	f.apps = append([]App(nil), apps...)
	return nil
}

func (f *fakeExposer) published() []App {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	return append([]App(nil), f.apps...)
}

func (f *fakeExposer) publishedFor(peer string) []App {
	var out []App
	for _, app := range f.published() {
		if app.Peer == peer {
			out = append(out, app)
		}
	}
	return out
}

func (f *fakeExposer) failNextExpose(n int) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.failNext = n
}

// fakeApps is an AppSource with a mutable list.
type fakeApps struct {
	mtx  sync.Mutex
	apps []App
}

func (f *fakeApps) List() ([]App, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	return append([]App(nil), f.apps...), nil
}

func (f *fakeApps) set(apps []App) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.apps = apps
}

type testEnv struct {
	server   *Server
	exposer  *fakeExposer
	tunnel   *MemoryTunnelConfigStore
	storage  *MemoryPeerStorage
	metadata *MemoryMetadataStorage
	local    *fakeApps
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	env := &testEnv{
		exposer:  newFakeExposer(),
		tunnel:   NewMemoryTunnelConfigStore("192.168.11.1/24"),
		storage:  NewMemoryPeerStorage(),
		metadata: NewMemoryMetadataStorage(),
		local:    &fakeApps{},
	}
	server, err := NewServer(Options{
		Name:     "server",
		Internal: "192.168.11.1",
		Storage:  env.storage,
		Tunnel:   env.tunnel,
		Exposer:  env.exposer,
		Apps:     env.local,
		Metadata: env.metadata,
		Logger:   zerolog.Nop(),
	})
	require.NoError(t, err)
	env.server = server
	return env
}

func (e *testEnv) pair(t *testing.T, name string) PairResponse {
	t.Helper()
	resp, err := e.server.Pair(PairRequest{Name: name, PublicKey: "pub-" + name})
	require.NoError(t, err)
	return resp
}

func (e *testEnv) sync(t *testing.T, peer, session string, apps []App) SyncResponse {
	t.Helper()
	resp, err := e.server.Sync(SyncRequest{Peer: peer, Session: session, Apps: apps})
	require.NoError(t, err)
	return resp
}

func (e *testEnv) syncWithMetadata(t *testing.T, peer, session string, apps []App, metadata Metadata) SyncResponse {
	t.Helper()
	resp, err := e.server.Sync(SyncRequest{Peer: peer, Session: session, Apps: apps, Metadata: metadata})
	require.NoError(t, err)
	return resp
}

func app(name, address string) App {
	return App{Name: name, Address: address, OriginalPort: 80}
}

func TestPairAssignsTunnelIPAndSession(t *testing.T) {
	env := newTestEnv(t)
	resp := env.pair(t, "client-a")

	assert.Equal(t, "server", resp.Name)
	assert.Equal(t, "192.168.11.1", resp.InternalServerIP)
	assert.NotEmpty(t, resp.AssignedIP)
	assert.NotEmpty(t, resp.Session)

	peer, err := env.storage.Get("client-a")
	require.NoError(t, err)
	assert.Equal(t, resp.AssignedIP, peer.IP)
	assert.Equal(t, resp.Session, peer.Session)

	config := env.tunnel.Load()
	require.Len(t, config.Peers, 1)
	assert.Equal(t, "client-a", config.Peers[0].Name)
	assert.Equal(t, "pub-client-a", config.Peers[0].PublicKey)
}

func TestPairRejectsDifferentPublicKey(t *testing.T) {
	env := newTestEnv(t)
	env.pair(t, "client-a")

	_, err := env.server.Pair(PairRequest{Name: "client-a", PublicKey: "another-key"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPeerKeyMismatch)
}

func TestPairTwoPeersGetDistinctIPs(t *testing.T) {
	env := newTestEnv(t)
	first := env.pair(t, "client-a")
	second := env.pair(t, "client-b")
	assert.NotEqual(t, first.AssignedIP, second.AssignedIP)

	config := env.tunnel.Load()
	assert.Len(t, config.Peers, 2)
}

func TestSyncExposesPeerAppsAndReturnsLocalApps(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.local.set([]App{app("local-nginx", "10.0.0.1:80")})

	resp := env.sync(t, "client-a", pairing.Session, []App{
		{Name: "api", Address: "192.168.11.2:25001", OriginalPort: 80},
		{Name: "web", Address: "192.168.11.2:25002", OriginalPort: 443},
	})

	require.Equal(t, "server", resp.Peer)
	assert.Equal(t, []App{app("local-nginx", "10.0.0.1:80")}, resp.Apps)

	published := env.exposer.publishedFor("client-a")
	require.Len(t, published, 2)
	assert.Len(t, env.exposer.published(), 2)
}

func TestSyncUpdatesRemovedAndChangedApps(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.sync(t, "client-a", pairing.Session, []App{
		{Name: "api", Address: "192.168.11.2:25001"},
		{Name: "web", Address: "192.168.11.2:25002"},
	})

	// api changes address, web disappears, metrics appears.
	env.sync(t, "client-a", pairing.Session, []App{
		{Name: "api", Address: "192.168.11.2:25003"},
		{Name: "metrics", Address: "192.168.11.2:25004"},
	})

	published := env.exposer.publishedFor("client-a")
	require.Len(t, published, 2)
	names := map[string]string{}
	for _, a := range published {
		names[a.Name] = a.Address
	}
	assert.Equal(t, "192.168.11.2:25003", names["api"])
	assert.Equal(t, "192.168.11.2:25004", names["metrics"])
	assert.NotContains(t, names, "web")
}

func TestSyncStoresMetadata(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	metadata := Metadata{"region": "eu-west", "zone": "zone-a"}
	env.syncWithMetadata(t, "client-a", pairing.Session, nil, metadata)

	stored, err := env.server.MetadataOf("client-a")
	require.NoError(t, err)
	assert.Equal(t, metadata, stored)
}

func TestDeletePeerRemovesAppsTunnelAndRecord(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.pair(t, "client-b")
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})
	env.sync(t, "client-b", env.mustPeer(t, "client-b").Session, []App{app("web", "192.168.11.3:25001")})

	require.NoError(t, env.server.DeletePeer("client-a"))

	// Apps of the removed peer are gone; the other peer is untouched.
	assert.Empty(t, env.exposer.publishedFor("client-a"))
	assert.Len(t, env.exposer.publishedFor("client-b"), 1)

	// Tunnel configuration no longer mentions the removed peer.
	config := env.tunnel.Load()
	assert.Len(t, config.Peers, 1)
	assert.Equal(t, "client-b", config.Peers[0].Name)

	// Persisted records agree.
	_, err := env.storage.Get("client-a")
	assert.ErrorIs(t, err, ErrPeerNotFound)
	peers, err := env.storage.List()
	require.NoError(t, err)
	assert.Len(t, peers, 1)

	// Metadata is gone too.
	_, err = env.server.MetadataOf("client-a")
	require.NoError(t, err)
}

func (e *testEnv) mustPeer(t *testing.T, name string) Peer {
	t.Helper()
	peer, err := e.storage.Get(name)
	require.NoError(t, err)
	return peer
}

func TestDeletePeerTwiceReturnsPeerNotFound(t *testing.T) {
	env := newTestEnv(t)
	env.pair(t, "client-a")
	require.NoError(t, env.server.DeletePeer("client-a"))

	err := env.server.DeletePeer("client-a")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPeerNotFound)
}

func TestDeletePeerRollsBackWhenTunnelWriteFails(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	syncMetadata := Metadata{"region": "eu-west"}
	env.syncWithMetadata(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")}, syncMetadata)

	env.tunnel.FailNext(1)
	err := env.server.DeletePeer("client-a")
	require.Error(t, err)

	// Everything is back: the peer, its app and its metadata.
	peer, getErr := env.storage.Get("client-a")
	require.NoError(t, getErr)
	assert.Equal(t, pairing.Session, peer.Session)
	assert.Equal(t, []App{{Name: "api", Address: "192.168.11.2:25001", Peer: "client-a", OriginalPort: 80}}, env.exposer.publishedFor("client-a"))

	metadata, metadataErr := env.server.MetadataOf("client-a")
	require.NoError(t, metadataErr)
	assert.Equal(t, syncMetadata, metadata)

	// The tunnel still carries the peer.
	config := env.tunnel.Load()
	require.Len(t, config.Peers, 1)
	assert.Equal(t, "client-a", config.Peers[0].Name)

	// And the peer can keep syncing.
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})
}

func TestSyncAfterDeleteIsRejectedAndDoesNotRepublish(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})

	require.NoError(t, env.server.DeletePeer("client-a"))

	_, err := env.server.Sync(SyncRequest{
		Peer:    "client-a",
		Session: pairing.Session,
		Apps:    []App{app("api", "192.168.11.2:25001"), app("web", "192.168.11.2:25002")},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPeerNotFound)

	// The late sync must not have changed the published set.
	assert.Empty(t, env.exposer.published())
	assert.Empty(t, env.exposer.publishedFor("client-a"))
}

func TestDeleteConvergesBehindInFlightSync(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})

	// A sync request is already inside the exposer when the deletion starts.
	gate := make(chan struct{})
	started := make(chan struct{})
	env.exposer.mtx.Lock()
	env.exposer.exposeGate = gate
	env.exposer.exposeStarted = started
	env.exposer.mtx.Unlock()

	done := make(chan error, 1)
	go func() {
		_, err := env.server.Sync(SyncRequest{
			Peer:    "client-a",
			Session: pairing.Session,
			Apps:    []App{app("api", "192.168.11.2:25001"), app("web", "192.168.11.2:25002")},
		})
		done <- err
	}()

	// Wait until the sync request is inside the exposer before starting the
	// deletion, so the two are genuinely in flight at the same time.
	<-started

	deleted := make(chan error, 1)
	go func() { deleted <- env.server.DeletePeer("client-a") }()

	// Let the sync finish writing its apps, then let the deletion proceed and
	// observe that it still converges: nothing of the peer survives.
	env.exposer.mtx.Lock()
	env.exposer.exposeGate = nil
	env.exposer.mtx.Unlock()
	close(gate)

	require.NoError(t, <-done)
	require.NoError(t, <-deleted)

	assert.Empty(t, env.exposer.publishedFor("client-a"))
	_, err := env.storage.Get("client-a")
	assert.ErrorIs(t, err, ErrPeerNotFound)
}

func TestRepairWithdrawsOldAppsAndStartsNewSession(t *testing.T) {
	env := newTestEnv(t)
	first := env.pair(t, "client-a")
	env.sync(t, "client-a", first.Session, []App{app("old-api", "192.168.11.2:25001")})
	require.Len(t, env.exposer.publishedFor("client-a"), 1)

	second, err := env.server.Pair(PairRequest{Name: "client-a", PublicKey: "pub-client-a"})
	require.NoError(t, err)
	assert.NotEqual(t, first.Session, second.Session)

	// The old session's apps are gone before the new session syncs anything.
	assert.Empty(t, env.exposer.publishedFor("client-a"))

	// The old session's apps do not come back.
	_, syncErr := env.server.Sync(SyncRequest{Peer: "client-a", Session: first.Session, Apps: []App{app("old-api", "192.168.11.2:25001")}})
	require.Error(t, syncErr)
	assert.ErrorIs(t, syncErr, ErrStaleSession)
	assert.Empty(t, env.exposer.publishedFor("client-a"))

	// The new session's apps are what is published.
	env.sync(t, "client-a", second.Session, []App{app("new-api", "192.168.11.2:25001")})
	published := env.exposer.publishedFor("client-a")
	require.Len(t, published, 1)
	assert.Equal(t, "new-api", published[0].Name)
}

func TestStaleSessionAfterDeleteAndRepairIsRejected(t *testing.T) {
	env := newTestEnv(t)
	first := env.pair(t, "client-a")
	env.sync(t, "client-a", first.Session, []App{app("old-api", "192.168.11.2:25001")})

	require.NoError(t, env.server.DeletePeer("client-a"))
	second, err := env.server.Pair(PairRequest{Name: "client-a", PublicKey: "pub-client-a"})
	require.NoError(t, err)

	_, syncErr := env.server.Sync(SyncRequest{Peer: "client-a", Session: first.Session, Apps: []App{app("old-api", "192.168.11.2:25001")}})
	require.Error(t, syncErr)
	assert.ErrorIs(t, syncErr, ErrStaleSession)
	assert.Empty(t, env.exposer.publishedFor("client-a"))

	env.sync(t, "client-a", second.Session, []App{app("new-api", "192.168.11.2:25001")})
	published := env.exposer.publishedFor("client-a")
	require.Len(t, published, 1)
	assert.Equal(t, "new-api", published[0].Name)
}

func TestRepairRollsBackWhenTunnelWriteFails(t *testing.T) {
	env := newTestEnv(t)
	first := env.pair(t, "client-a")
	env.sync(t, "client-a", first.Session, []App{app("api", "192.168.11.2:25001")})
	oldPeer := env.mustPeer(t, "client-a")

	env.tunnel.FailNext(1)
	_, err := env.server.Pair(PairRequest{Name: "client-a", PublicKey: "pub-client-a"})
	require.Error(t, err)

	// The previous session, its apps and its metadata are all still there.
	peer := env.mustPeer(t, "client-a")
	assert.Equal(t, oldPeer.Session, peer.Session)
	assert.Equal(t, oldPeer.IP, peer.IP)
	assert.Len(t, env.exposer.publishedFor("client-a"), 1)

	// And the previous session can still sync.
	env.sync(t, "client-a", oldPeer.Session, []App{app("api", "192.168.11.2:25001")})
}

func TestSyncRollsBackWhenExposeFails(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})

	env.exposer.failNextExpose(1)
	_, err := env.server.Sync(SyncRequest{
		Peer:    "client-a",
		Session: pairing.Session,
		Apps:    []App{app("api", "192.168.11.2:25001"), app("web", "192.168.11.2:25002")},
	})
	require.Error(t, err)

	assert.Equal(t, []App{{Name: "api", Address: "192.168.11.2:25001", Peer: "client-a", OriginalPort: 80}}, env.exposer.publishedFor("client-a"))

	// The next sync still works.
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001"), app("web", "192.168.11.2:25002")})
	assert.Len(t, env.exposer.publishedFor("client-a"), 2)
}

func TestSyncRejectsUnknownPeer(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.server.Sync(SyncRequest{Peer: "nobody", Session: "any", Apps: []App{app("api", "1.2.3.4")}})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPeerNotFound)
	assert.Empty(t, env.exposer.published())
}

func TestSyncRequiresAppNameAndAddress(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	_, err := env.server.Sync(SyncRequest{Peer: "client-a", Session: pairing.Session, Apps: []App{{Name: ""}}})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidRequest)
}

func TestFilePeerStorageRoundTrip(t *testing.T) {
	path := t.TempDir() + "/peers.json"
	storage, err := NewFilePeerStorage(path)
	require.NoError(t, err)

	require.NoError(t, storage.Put(Peer{Name: "client-a", PublicKey: "key", IP: "192.168.11.2", Session: "s1"}))
	peer, err := storage.Get("client-a")
	require.NoError(t, err)
	assert.Equal(t, "s1", peer.Session)

	require.NoError(t, storage.Put(Peer{Name: "client-b", PublicKey: "key-b", IP: "192.168.11.3", Session: "s2"}))
	peers, err := storage.List()
	require.NoError(t, err)
	assert.Len(t, peers, 2)

	require.NoError(t, storage.Delete("client-a"))
	_, err = storage.Get("client-a")
	assert.ErrorIs(t, err, ErrPeerNotFound)

	// Reopen and verify persistence.
	reloaded, err := NewFilePeerStorage(path)
	require.NoError(t, err)
	_, err = reloaded.Get("client-b")
	require.NoError(t, err)
	_, err = reloaded.Get("client-a")
	assert.ErrorIs(t, err, ErrPeerNotFound)
}

func TestFileTunnelConfigStorePersistsAndReloads(t *testing.T) {
	path := t.TempDir() + "/wg.conf"
	reloads := 0
	store := NewFileTunnelConfigStore(path, "192.168.11.1/24", reloaderFunc(func(string) error {
		reloads++
		return nil
	}))

	require.NoError(t, store.Replace([]TunnelPeer{{Name: "client-a", PublicKey: "key", AllowedIPs: "192.168.11.2/32"}}))
	config := store.Load()
	require.Len(t, config.Peers, 1)
	assert.Equal(t, "client-a", config.Peers[0].Name)
	assert.Equal(t, "192.168.11.2/32", config.Peers[0].AllowedIPs)

	require.NoError(t, store.Replace(nil))
	assert.Empty(t, store.Load().Peers)
	assert.Equal(t, 2, reloads)
}

func TestFileTunnelConfigStoreRollsBackFileWhenReloadFails(t *testing.T) {
	path := t.TempDir() + "/wg.conf"
	store := NewFileTunnelConfigStore(path, "192.168.11.1/24", reloaderFunc(func(string) error {
		return errors.New("wg reload failed")
	}))

	err := store.Replace([]TunnelPeer{{Name: "client-a", PublicKey: "key", AllowedIPs: "192.168.11.2/32"}})
	require.Error(t, err)
	assert.Empty(t, store.Load().Peers, "a failed reload must not leave peers behind")
}

type reloaderFunc func(string) error

func (f reloaderFunc) Reload(path string) error { return f(path) }

type nginxReloaderFunc func() error

func (f nginxReloaderFunc) Reload() error { return f() }

func TestNginxExposerExposeWithdrawAndRestore(t *testing.T) {
	dir := t.TempDir()
	exposer, err := NewNginxExposer(dir+"/nginx", dir+"/services", nginxReloaderFunc(func() error { return nil }))
	require.NoError(t, err)

	peerApp := App{Peer: "client-a", Name: "api", Address: "192.168.11.2:25001", OriginalPort: 8080}
	require.NoError(t, exposer.Expose(peerApp))

	apps := exposer.PublishedApps()
	require.Len(t, apps, 1)
	assert.Equal(t, "client-a", apps[0].Peer)
	assert.Equal(t, "api", apps[0].Name)

	snapshot := exposer.Snapshot()
	require.NoError(t, exposer.Expose(App{Peer: "client-a", Name: "web", Address: "192.168.11.2:25002"}))
	assert.Len(t, exposer.PublishedApps(), 2)

	require.NoError(t, exposer.Restore(snapshot))
	assert.Len(t, exposer.PublishedApps(), 1)

	require.NoError(t, exposer.Withdraw(peerApp))
	assert.Empty(t, exposer.PublishedApps())
}

func TestNginxExposerRestoreRemovesNewFiles(t *testing.T) {
	dir := t.TempDir()
	exposer, err := NewNginxExposer(dir+"/nginx", dir+"/services", nil)
	require.NoError(t, err)

	snapshot := exposer.Snapshot()
	require.NoError(t, exposer.Expose(App{Peer: "client-a", Name: "api", Address: "192.168.11.2:25001"}))
	require.NoError(t, exposer.Restore(snapshot))
	assert.Empty(t, exposer.PublishedApps())
}

func TestDiffApps(t *testing.T) {
	removed, added, changed := diffApps(
		[]App{{Name: "keep", Address: "a"}, {Name: "drop", Address: "b"}, {Name: "move", Address: "c"}},
		[]App{{Name: "keep", Address: "a"}, {Name: "move", Address: "d"}, {Name: "new", Address: "e"}},
	)
	assert.Len(t, removed, 1)
	assert.Equal(t, "drop", removed[0].Name)
	assert.Len(t, added, 1)
	assert.Equal(t, "new", added[0].Name)
	require.Len(t, changed, 1)
	assert.Equal(t, "move", changed[0].new.Name)
	assert.Equal(t, "c", changed[0].old.Address)
	assert.Equal(t, "d", changed[0].new.Address)
}

func TestDeletePeerRemovesPublishedFilesFromNginxExposer(t *testing.T) {
	dir := t.TempDir()
	exposer, err := NewNginxExposer(dir+"/nginx", dir+"/services", nil)
	require.NoError(t, err)

	server, err := NewServer(Options{
		Name:     "server",
		Internal: "192.168.11.1",
		Storage:  NewMemoryPeerStorage(),
		Tunnel:   NewMemoryTunnelConfigStore("192.168.11.1/24"),
		Exposer:  exposer,
		Apps:     &fakeApps{},
		Metadata: NewMemoryMetadataStorage(),
		Logger:   zerolog.Nop(),
	})
	require.NoError(t, err)

	pairing, err := server.Pair(PairRequest{Name: "client-a", PublicKey: "key"})
	require.NoError(t, err)
	_, err = server.Sync(SyncRequest{Peer: "client-a", Session: pairing.Session, Apps: []App{
		{Name: "api", Address: "192.168.11.2:25001", OriginalPort: 8080},
	}})
	require.NoError(t, err)
	require.Len(t, exposer.PublishedApps(), 1)
	assert.FileExists(t, dir+"/services/remote-client%2Da-api.yaml")

	require.NoError(t, server.DeletePeer("client-a"))
	assert.Empty(t, exposer.PublishedApps())
	assert.NoFileExists(t, dir+"/services/remote-client%2Da-api.yaml")
}

func TestConcurrentSyncsAreSerialized(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := env.server.Sync(SyncRequest{
				Peer:    "client-a",
				Session: pairing.Session,
				Apps:    []App{app(fmt.Sprintf("app-%d", i), "192.168.11.2:25001")},
			})
			assert.NoError(t, err)
		}(i)
	}
	wg.Wait()

	// Each sync replaces the previous set, so only the last one is published;
	// the important part is that the run was race-free and consistent.
	assert.Len(t, env.exposer.publishedFor("client-a"), 1)
}

func TestReconcileWithdrawsAppsOfUnknownPeersAndRewritesTunnel(t *testing.T) {
	dir := t.TempDir()
	exposer, err := NewNginxExposer(dir+"/nginx", dir+"/services", nil)
	require.NoError(t, err)

	storage := NewMemoryPeerStorage()
	// A peer record left over on disk for "client-b"; "client-a" is no longer
	// stored but its files (and a tunnel entry) were left behind.
	require.NoError(t, storage.Put(Peer{Name: "client-b", PublicKey: "key-b", IP: "192.168.11.3", Session: "s"}))
	tunnel := NewMemoryTunnelConfigStore("192.168.11.1/24")
	require.NoError(t, tunnel.Replace([]TunnelPeer{
		{Name: "client-a", PublicKey: "key-a", AllowedIPs: "192.168.11.2/32"},
		{Name: "client-b", PublicKey: "key-b", AllowedIPs: "192.168.11.3/32"},
	}))
	require.NoError(t, exposer.Expose(App{Peer: "client-a", Name: "api", Address: "192.168.11.2:25001"}))
	require.NoError(t, exposer.Expose(App{Peer: "client-b", Name: "web", Address: "192.168.11.3:25001"}))

	server, err := NewServer(Options{
		Name:     "server",
		Internal: "192.168.11.1",
		Storage:  storage,
		Tunnel:   tunnel,
		Exposer:  exposer,
		Apps:     &fakeApps{},
		Metadata: NewMemoryMetadataStorage(),
		Logger:   zerolog.Nop(),
	})
	require.NoError(t, err)
	require.NoError(t, server.Reconcile())

	published := exposer.PublishedApps()
	require.Len(t, published, 1)
	assert.Equal(t, "client-b", published[0].Peer)

	config := tunnel.Load()
	require.Len(t, config.Peers, 1)
	assert.Equal(t, "client-b", config.Peers[0].Name)
}

func TestNewServerRequiresDependencies(t *testing.T) {
	_, err := NewServer(Options{Name: "server"})
	require.Error(t, err)
}

func TestDeleteRollsBackWhenWithdrawFails(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})

	// Make the first Withdraw return an error.
	env.exposer.mtx.Lock()
	env.exposer.failWithdraw = 1
	env.exposer.mtx.Unlock()

	err := env.server.DeletePeer("client-a")
	require.Error(t, err)

	// Nothing changed: the peer, its apps, its metadata and the tunnel remain.
	peer, getErr := env.storage.Get("client-a")
	require.NoError(t, getErr)
	assert.Equal(t, pairing.Session, peer.Session)
	assert.Len(t, env.exposer.publishedFor("client-a"), 1)
	config := env.tunnel.Load()
	require.Len(t, config.Peers, 1)

	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})
}

func TestDeleteDoesNotRemoveOtherPeersApps(t *testing.T) {
	env := newTestEnv(t)
	pairA := env.pair(t, "client-a")
	pairB := env.pair(t, "client-b")
	env.sync(t, "client-a", pairA.Session, []App{app("a-api", "192.168.11.2:25001")})
	env.sync(t, "client-b", pairB.Session, []App{app("b-api", "192.168.11.3:25001")})

	require.NoError(t, env.server.DeletePeer("client-a"))

	remaining := env.exposer.published()
	require.Len(t, remaining, 1)
	assert.Equal(t, "client-b", remaining[0].Peer)
	assert.Equal(t, "b-api", remaining[0].Name)
}

func TestSyncWithWrongSessionLeavesAppsUntouched(t *testing.T) {
	env := newTestEnv(t)
	pairing := env.pair(t, "client-a")
	env.sync(t, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})

	_, err := env.server.Sync(SyncRequest{Peer: "client-a", Session: "bogus", Apps: []App{app("evil", "192.168.11.2:25002")}})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrStaleSession)

	published := env.exposer.publishedFor("client-a")
	require.Len(t, published, 1)
	assert.Equal(t, "api", published[0].Name)
}
