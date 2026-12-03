package mesh

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestServer(t *testing.T, username, password string) (string, *testEnv) {
	t.Helper()
	env := newTestEnv(t)
	handler := NewHandler(env.server, username, password)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts.URL, env
}

func doPair(t *testing.T, url, name string) PairResponse {
	t.Helper()
	body, err := json.Marshal(PairRequest{Name: name, PublicKey: "pub-" + name})
	require.NoError(t, err)
	resp, err := http.Post(url+"/pairing", "application/json", strings.NewReader(string(body)))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var pairing PairResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pairing))
	return pairing
}

func doSync(t *testing.T, url, peer, session string, apps []App) *http.Response {
	t.Helper()
	body, err := json.Marshal(SyncRequest{Peer: peer, Session: session, Apps: apps})
	require.NoError(t, err)
	resp, err := http.Post(url+"/sync", "application/json", strings.NewReader(string(body)))
	require.NoError(t, err)
	return resp
}

func deleteRequest(t *testing.T, url, name, username, password string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, url+"/api/peers/v1/"+name, nil)
	require.NoError(t, err)
	if username != "" || password != "" {
		req.SetBasicAuth(username, password)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func TestHTTPDeleteRequiresBasicAuth(t *testing.T) {
	url, env := newTestServer(t, "admin", "secret")
	doPair(t, url, "client-a")

	resp := deleteRequest(t, url, "client-a", "", "")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp.Body.Close()

	resp = deleteRequest(t, url, "client-a", "admin", "wrong")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp.Body.Close()

	_, err := env.storage.Get("client-a")
	require.NoError(t, err, "a rejected deletion must not remove the peer")
}

func TestHTTPDeleteRefusesWhenAuthNotConfigured(t *testing.T) {
	url, _ := newTestServer(t, "", "")
	doPair(t, url, "client-a")

	resp := deleteRequest(t, url, "client-a", "", "")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	resp.Body.Close()
}

func TestHTTPDeleteSucceedsAndRepeatedDeleteIsAnError(t *testing.T) {
	url, env := newTestServer(t, "admin", "secret")
	pairing := doPair(t, url, "client-a")
	require.Equal(t, http.StatusOK, doSync(t, url, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")}).StatusCode)

	resp := deleteRequest(t, url, "client-a", "admin", "secret")
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	resp.Body.Close()

	assert.Empty(t, env.exposer.publishedFor("client-a"))
	_, err := env.storage.Get("client-a")
	assert.ErrorIs(t, err, ErrPeerNotFound)

	// Deleting the same peer again is an explicit error, not a silent success.
	resp = deleteRequest(t, url, "client-a", "admin", "secret")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	var body errorBody
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	resp.Body.Close()
	assert.Contains(t, body.Error, "peer not found")
}

func TestHTTPDeleteRollsBackOnWireguardFailure(t *testing.T) {
	url, env := newTestServer(t, "admin", "secret")
	pairing := doPair(t, url, "client-a")
	require.Equal(t, http.StatusOK, doSync(t, url, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")}).StatusCode)

	env.tunnel.FailNext(1)
	resp := deleteRequest(t, url, "client-a", "admin", "secret")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	resp.Body.Close()

	// The peer is still there, with its apps, and can sync again.
	peer, err := env.storage.Get("client-a")
	require.NoError(t, err)
	assert.Equal(t, pairing.Session, peer.Session)
	assert.Len(t, env.exposer.publishedFor("client-a"), 1)

	syncResp := doSync(t, url, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})
	assert.Equal(t, http.StatusOK, syncResp.StatusCode)
	syncResp.Body.Close()
}

func TestHTTPSyncAfterDeleteReturnsNotFound(t *testing.T) {
	url, env := newTestServer(t, "admin", "secret")
	pairing := doPair(t, url, "client-a")
	doSync(t, url, "client-a", pairing.Session, nil).Body.Close()

	resp := deleteRequest(t, url, "client-a", "admin", "secret")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	resp.Body.Close()

	syncResp := doSync(t, url, "client-a", pairing.Session, []App{app("api", "192.168.11.2:25001")})
	assert.Equal(t, http.StatusNotFound, syncResp.StatusCode)
	syncResp.Body.Close()
	assert.Empty(t, env.exposer.published())
}

func TestHTTPSyncWithOldSessionAfterRepairReturnsNotFound(t *testing.T) {
	url, env := newTestServer(t, "admin", "secret")
	first := doPair(t, url, "client-a")
	doSync(t, url, "client-a", first.Session, []App{app("old-api", "192.168.11.2:25001")}).Body.Close()

	second := doPair(t, url, "client-a")
	require.NotEqual(t, first.Session, second.Session)

	syncResp := doSync(t, url, "client-a", first.Session, []App{app("old-api", "192.168.11.2:25001")})
	assert.Equal(t, http.StatusNotFound, syncResp.StatusCode)
	syncResp.Body.Close()
	assert.Empty(t, env.exposer.publishedFor("client-a"))

	syncResp = doSync(t, url, "client-a", second.Session, []App{app("new-api", "192.168.11.2:25001")})
	assert.Equal(t, http.StatusOK, syncResp.StatusCode)
	syncResp.Body.Close()
	assert.Len(t, env.exposer.publishedFor("client-a"), 1)
}

func TestHTTPListPeersOmitsDeletedPeer(t *testing.T) {
	url, _ := newTestServer(t, "admin", "secret")
	doPair(t, url, "client-a")
	doPair(t, url, "client-b")

	peers := listPeers(t, url)
	assert.Len(t, peers, 2)

	deleteResp := deleteRequest(t, url, "client-a", "admin", "secret")
	require.Equal(t, http.StatusNoContent, deleteResp.StatusCode)
	deleteResp.Body.Close()

	peers = listPeers(t, url)
	require.Len(t, peers, 1)
	assert.Equal(t, "client-b", peers[0].Name)
}

type peerListItem struct {
	Name     string   `json:"name"`
	IP       string   `json:"ip"`
	Metadata Metadata `json:"metadata"`
}

func listPeers(t *testing.T, url string) []peerListItem {
	t.Helper()
	resp, err := http.Get(url + "/api/peers/v1")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var peers []peerListItem
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&peers))
	return peers
}

func TestHTTPPairingKeyMismatchReturnsConflict(t *testing.T) {
	url, _ := newTestServer(t, "admin", "secret")
	doPair(t, url, "client-a")

	body := `{"name":"client-a","publicKey":"different"}`
	resp, err := http.Post(url+"/pairing", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	var errBody errorBody
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&errBody))
	assert.Contains(t, errBody.Error, "different public key")
}

func TestHandlerDecodesMalformedBody(t *testing.T) {
	_, env := newTestServer(t, "admin", "secret")
	handler := NewHandler(env.server, "admin", "secret")
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pairing", strings.NewReader("not json"))
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}
