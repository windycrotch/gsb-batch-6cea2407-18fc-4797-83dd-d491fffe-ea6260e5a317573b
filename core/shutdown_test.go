package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestReadyReflectsStopping verifies the /ready probe flips to not-ready as
// soon as the coordinated shutdown starts (before the drain/file publish
// finishes), and reports the new "stopping" field. This is the HTTP contract
// required for --http runs during signal/EOF finalization.
func TestReadyReflectsStopping(t *testing.T) {
	b := NewBgpipe("test")
	b.K.Set("http", "127.0.0.1:0")
	b.K.Set("http-open", true)
	require.NoError(t, b.configureHTTP())
	require.NotNil(t, b.httpmux)

	getReady := func() (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		rec := httptest.NewRecorder()
		b.httpmux.ServeHTTP(rec, req)
		body := map[string]any{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return rec.Code, body
	}

	// No BGP keepalives yet: not ready, and not stopping.
	code, body := getReady()
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, false, body["ready"])
	require.Equal(t, false, body["stopping"])

	// Simulate an established session (KEEPALIVE in both directions).
	now := time.Now().Unix()
	b.Pipe.R.LastAlive.Store(now)
	b.Pipe.L.LastAlive.Store(now)
	code, body = getReady()
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, true, body["ready"])
	require.Equal(t, false, body["stopping"])

	// Shutdown begins: /ready must immediately report not-ready even though
	// the (empty here) teardown has not necessarily fully returned.
	b.RequestStop()

	code, body = getReady()
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, false, body["ready"])
	require.Equal(t, true, body["stopping"])
}
