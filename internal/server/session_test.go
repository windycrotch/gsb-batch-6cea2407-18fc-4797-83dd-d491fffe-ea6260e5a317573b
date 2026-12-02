package server

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kernelshard/expose/internal/server/protocol"
)

// registerOverPipe performs a full control registration over a net.Pipe and
// returns the client side of the control connection plus the server response.
func registerOverPipe(t *testing.T, srv *Server, subdomain string) (net.Conn, protocol.TunnelResponse) {
	t.Helper()

	clientConn, serverConn := net.Pipe()
	go srv.handleControlConnection(serverConn)

	req := protocol.TunnelRequest{Type: protocol.TypeControl, Subdomain: subdomain}
	if err := json.NewEncoder(clientConn).Encode(req); err != nil {
		t.Fatalf("failed to encode registration: %v", err)
	}

	var resp protocol.TunnelResponse
	if err := json.NewDecoder(clientConn).Decode(&resp); err != nil {
		t.Fatalf("failed to decode registration response: %v", err)
	}
	return clientConn, resp
}

// openDataSocket performs a data-socket handshake for the given session.
func openDataSocket(t *testing.T, srv *Server, subdomain, secret string) (net.Conn, net.Conn) {
	t.Helper()

	clientConn, serverConn := net.Pipe()
	go srv.handleControlConnection(serverConn)

	req := protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     subdomain,
		SessionSecret: secret,
	}
	if err := json.NewEncoder(clientConn).Encode(req); err != nil {
		t.Fatalf("failed to encode data handshake: %v", err)
	}
	return clientConn, serverConn
}

func TestServer_SessionIsolation_NewSessionAfterRelease(t *testing.T) {
	srv := NewServer("tunnel.example.com", 0, 0)

	// Session one registers "alice".
	ctrl1, resp1 := registerOverPipe(t, srv, "alice")
	if resp1.Error != "" {
		t.Fatalf("unexpected registration error: %s", resp1.Error)
	}
	defer ctrl1.Close()

	// Park one data socket for session one.
	dataSock1, _ := openDataSocket(t, srv, "alice", resp1.SessionSecret)
	defer dataSock1.Close()

	val, ok := srv.tunnels.Load("alice")
	if !ok {
		t.Fatal("expected alice to be registered")
	}
	oldSession := val.(*ClientConnection)
	deadline := time.Now().Add(time.Second)
	for len(oldSession.dataConns) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("data connection was not queued for session one")
		}
		time.Sleep(time.Millisecond)
	}

	// Session one ends (client crash / heartbeat timeout): the subdomain and
	// the queued data socket are both released.
	srv.releaseSession(oldSession)
	if _, ok := srv.tunnels.Load("alice"); ok {
		t.Fatal("expected alice to be unregistered after release")
	}
	if len(oldSession.dataConns) != 0 {
		t.Fatalf("expected queued data connections to be closed, %d left", len(oldSession.dataConns))
	}

	// The old data socket must have been closed by the server.
	_ = dataSock1.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := dataSock1.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected old session's data socket to be closed")
	}

	// Session two can register the same subdomain and must get fresh credentials.
	ctrl2, resp2 := registerOverPipe(t, srv, "alice")
	defer ctrl2.Close()
	if resp2.Error != "" {
		t.Fatalf("expected re-registration to succeed, got error: %s", resp2.Error)
	}
	if resp2.SessionSecret == resp1.SessionSecret {
		t.Fatal("expected a new session secret after re-registration")
	}

	// The stale secret must be rejected, and rejection must not enqueue anything.
	staleSock, _ := openDataSocket(t, srv, "alice", resp1.SessionSecret)
	defer staleSock.Close()
	_ = staleSock.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := staleSock.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected data socket with stale session secret to be closed")
	}

	val2, _ := srv.tunnels.Load("alice")
	sessionTwo := val2.(*ClientConnection)
	if len(sessionTwo.dataConns) != 0 {
		t.Fatal("stale data socket must not be queued for the new session")
	}

	// A socket with the new secret is accepted.
	freshSock, _ := openDataSocket(t, srv, "alice", resp2.SessionSecret)
	defer freshSock.Close()

	deadline = time.Now().Add(time.Second)
	for len(sessionTwo.dataConns) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("fresh data socket was not queued for the new session")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestServer_DataSocket_UnknownSubdomainRejected(t *testing.T) {
	srv := NewServer("tunnel.example.com", 0, 0)

	dataSock, _ := openDataSocket(t, srv, "nobody", "irrelevant")
	defer dataSock.Close()

	_ = dataSock.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := dataSock.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected data socket for unknown subdomain to be closed")
	}
}

func TestServer_ConcurrentRegistration_SameSubdomain(t *testing.T) {
	srv := NewServer("tunnel.example.com", 0, 0)

	const attempts = 16

	type result struct {
		resp protocol.TunnelResponse
	}
	results := make(chan result, attempts)
	start := make(chan struct{})
	var wg sync.WaitGroup

	// Every control socket is kept open until all results are collected.
	// Otherwise a loser's socket closing could release its own registration
	// before the other contenders run, and the registrations would be
	// serialized instead of concurrent.
	controlConns := make([]net.Conn, 0, attempts)
	var connMu sync.Mutex

	for range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			clientConn, serverConn := net.Pipe()

			connMu.Lock()
			controlConns = append(controlConns, clientConn)
			connMu.Unlock()

			// The control handler keeps the socket open after replying, so feed
			// the registration before it starts and read the response after.
			go func() {
				_ = json.NewEncoder(clientConn).Encode(protocol.TunnelRequest{
					Type:      protocol.TypeControl,
					Subdomain: "raced",
				})
			}()

			<-start
			go srv.handleControlConnection(serverConn)

			var resp protocol.TunnelResponse
			_ = json.NewDecoder(clientConn).Decode(&resp)
			results <- result{resp: resp}
		}()
	}

	close(start)

	// Drain exactly one result per attempt without closing the channel yet:
	// the winner must still be registered while its control socket is open.
	successes, conflicts := 0, 0
	for range attempts {
		r := <-results
		switch {
		case r.resp.Error == "" && r.resp.Subdomain == "raced":
			successes++
		case r.resp.Error != "" && r.resp.PublicURL == "":
			conflicts++
		default:
			t.Errorf("unexpected response: %+v", r.resp)
		}
	}
	wg.Wait()

	if successes != 1 {
		t.Fatalf("expected exactly one successful registration, got %d", successes)
	}
	if conflicts != attempts-1 {
		t.Fatalf("expected %d conflicts, got %d", attempts-1, conflicts)
	}

	// The single winner is still registered and untouched by the losers.
	val, ok := srv.tunnels.Load("raced")
	if !ok {
		t.Fatal("expected the winning session to remain registered")
	}
	if val.(*ClientConnection).subdomain != "raced" {
		t.Fatal("registered session does not own the contested subdomain")
	}

	for _, conn := range controlConns {
		_ = conn.Close()
	}
}

func TestServer_Stop_UnblocksWaitingRequest(t *testing.T) {
	srv := NewServer("localhost", 0, 0)
	srv.SetDataConnTimeout(30 * time.Second) // long timeout on purpose

	ctrl, resp := registerOverPipe(t, srv, "alice")
	defer ctrl.Close()
	if resp.Error != "" {
		t.Fatalf("registration failed: %s", resp.Error)
	}

	// A public request arrives while no data connection is queued.
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = "alice.localhost"
		srv.ServeHTTP(rec, req)
		done <- rec.Code
	}()

	// Give ServeHTTP time to start waiting.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	select {
	case code := <-done:
		if code != http.StatusBadGateway {
			t.Errorf("expected 502 after server stop, got %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting public request was not released by server stop")
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("request took %v to finish after stop, expected prompt release", elapsed)
	}

	if _, ok := srv.tunnels.Load("alice"); ok {
		t.Error("expected all subdomains to be released on stop")
	}
}

func TestServer_Stop_ClosesQueuedDataConnections(t *testing.T) {
	srv := NewServer("localhost", 0, 0)
	ctrl, resp := registerOverPipe(t, srv, "alice")
	defer ctrl.Close()
	if resp.Error != "" {
		t.Fatalf("registration failed: %s", resp.Error)
	}

	dataSock, _ := openDataSocket(t, srv, "alice", resp.SessionSecret)
	defer dataSock.Close()

	val, _ := srv.tunnels.Load("alice")
	sess := val.(*ClientConnection)
	deadline := time.Now().Add(time.Second)
	for len(sess.dataConns) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("data socket was not queued")
		}
		time.Sleep(time.Millisecond)
	}

	_ = srv.Stop()

	_ = dataSock.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := dataSock.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected queued data socket to be closed on server stop")
	}
	if len(sess.dataConns) != 0 {
		t.Fatalf("expected empty queue after stop, got %d", len(sess.dataConns))
	}
}

func TestServer_ServeHTTP_WaitsForDataConn_WithinTimeout(t *testing.T) {
	srv := NewServer("localhost", 0, 0)
	srv.SetDataConnTimeout(2 * time.Second)

	ctrl, resp := registerOverPipe(t, srv, "alice")
	defer ctrl.Close()
	if resp.Error != "" {
		t.Fatalf("registration failed: %s", resp.Error)
	}

	val, _ := srv.tunnels.Load("alice")
	sess := val.(*ClientConnection)

	// Queue a data socket shortly after the request starts waiting.
	go func() {
		time.Sleep(100 * time.Millisecond)
		dataClient, dataServer := net.Pipe()
		defer dataClient.Close()
		if !sess.enqueue(dataServer) {
			return
		}
		// Read the forwarded request and answer it.
		buf := make([]byte, 1024)
		n, err := dataClient.Read(buf)
		if err != nil || n == 0 {
			return
		}
		_, _ = dataClient.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nhi"))
	}()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
	req.Host = "alice.localhost"

	respHTTP, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer respHTTP.Body.Close()

	body, _ := io.ReadAll(respHTTP.Body)
	if string(body) != "hi" {
		t.Errorf("expected body %q, got %q", "hi", string(body))
	}
}

func TestServer_ServeHTTP_TimesOutWithoutDataConn(t *testing.T) {
	srv := NewServer("localhost", 0, 0)
	srv.SetDataConnTimeout(100 * time.Millisecond)

	ctrl, resp := registerOverPipe(t, srv, "alice")
	defer ctrl.Close()
	if resp.Error != "" {
		t.Fatalf("registration failed: %s", resp.Error)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "alice.localhost"

	start := time.Now()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("expected 504, got %d", rec.Code)
	}
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Errorf("returned before the configured wait, elapsed %v", elapsed)
	}
}

func TestServer_ServeHTTP_VisitorDisconnect_DoesNotRequeueDataConn(t *testing.T) {
	srv := NewServer("localhost", 0, 0)

	regClient, regServer := net.Pipe()
	defer regClient.Close()
	_, _, sess, err := srv.registerSubdomain(regServer, "stale")
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	defer sess.close()

	mockLaptop, serverDataConn := net.Pipe()
	defer mockLaptop.Close()
	if !sess.enqueue(serverDataConn) {
		t.Fatal("failed to queue data connection")
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	visitor, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}

	_, _ = visitor.Write([]byte("GET / HTTP/1.1\r\nHost: stale.localhost\r\n\r\n"))

	// Wait until the tunnel side sees the forwarded request, then hang up.
	buf := make([]byte, 1024)
	if _, err := mockLaptop.Read(buf); err != nil {
		t.Fatalf("tunnel failed to read forwarded request: %v", err)
	}
	_ = visitor.Close()

	// The data socket must be closed by the server, not returned to the queue.
	readDone := make(chan error, 1)
	go func() {
		_, err := mockLaptop.Read(buf)
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err == nil {
			t.Error("expected EOF on data socket after visitor disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("data socket was not closed after visitor disconnect")
	}

	if got := len(sess.dataConns); got != 0 {
		t.Fatalf("expected consumed data connection not to be requeued, queue has %d", got)
	}
}

func TestServer_HeartbeatTimeout_ReleasesSessionAndAllowsReregistration(t *testing.T) {
	srv := NewServer("tunnel.example.com", 0, 0)
	srv.SetControlTimeout(50 * time.Millisecond)

	ctrl1, resp1 := registerOverPipe(t, srv, "ghost-app")
	defer ctrl1.Close()
	if resp1.Error != "" {
		t.Fatalf("initial registration failed: %s", resp1.Error)
	}

	dataSock1, _ := openDataSocket(t, srv, "ghost-app", resp1.SessionSecret)
	defer dataSock1.Close()

	val, _ := srv.tunnels.Load("ghost-app")
	first := val.(*ClientConnection)
	deadline := time.Now().Add(time.Second)
	for len(first.dataConns) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("data socket was not queued")
		}
		time.Sleep(time.Millisecond)
	}

	// Client goes silent: heartbeat timeout must release the session.
	deadlineWait := time.Now().Add(2 * time.Second)
	for {
		if _, ok := srv.tunnels.Load("ghost-app"); !ok {
			break
		}
		if time.Now().After(deadlineWait) {
			t.Fatal("session was not released after heartbeat timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}

	_ = dataSock1.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := dataSock1.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected queued data socket to be closed after heartbeat timeout")
	}

	// The same subdomain can be registered again and served normally.
	ctrl2, resp2 := registerOverPipe(t, srv, "ghost-app")
	defer ctrl2.Close()
	if resp2.Error != "" {
		t.Fatalf("re-registration after heartbeat timeout failed: %s", resp2.Error)
	}

	val2, ok := srv.tunnels.Load("ghost-app")
	if !ok {
		t.Fatal("expected ghost-app to be registered again")
	}
	sessionTwo := val2.(*ClientConnection)

	mockLaptop, serverDataConn := net.Pipe()
	defer mockLaptop.Close()
	if !sessionTwo.enqueue(serverDataConn) {
		t.Fatal("failed to queue data connection for new session")
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	go func() {
		buf := make([]byte, 1024)
		if n, err := mockLaptop.Read(buf); err == nil && n > 0 {
			_, _ = mockLaptop.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nlive"))
		}
	}()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	reqHTTP, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
	reqHTTP.Host = "ghost-app.tunnel.example.com"
	respHTTP, err := client.Do(reqHTTP)
	if err != nil {
		t.Fatalf("request to re-registered session failed: %v", err)
	}
	defer respHTTP.Body.Close()

	body, _ := io.ReadAll(respHTTP.Body)
	if string(body) != "live" {
		t.Errorf("expected body %q, got %q", "live", string(body))
	}

}
