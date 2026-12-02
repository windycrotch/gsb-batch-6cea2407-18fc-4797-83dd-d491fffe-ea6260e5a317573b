package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/kernelshard/expose/internal/server"
	"github.com/kernelshard/expose/internal/server/protocol"
)

// fakeTunnelServer is a minimal protocol peer: it assigns a distinct
// subdomain/secret to every control registration and records the data sockets
// that clients open for it.
type fakeTunnelServer struct {
	t  *testing.T
	ln net.Listener

	mu           sync.Mutex
	controls     int
	dataRequests []protocol.TunnelRequest
	controlConns []net.Conn
	dataClosed   []chan struct{}
}

func newFakeTunnelServer(t *testing.T) *fakeTunnelServer {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	f := &fakeTunnelServer{t: t, ln: ln}
	go f.acceptLoop()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeTunnelServer) addr() string { return f.ln.Addr().String() }

func (f *fakeTunnelServer) acceptLoop() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeTunnelServer) handle(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var req protocol.TunnelRequest
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	if req.Type == protocol.TypeData {
		closed := make(chan struct{})
		f.mu.Lock()
		f.dataRequests = append(f.dataRequests, req)
		f.dataClosed = append(f.dataClosed, closed)
		f.mu.Unlock()

		go func() {
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
			close(closed)
		}()
		return
	}

	f.mu.Lock()
	idx := f.controls + 1
	f.controls = idx
	f.controlConns = append(f.controlConns, conn)
	f.mu.Unlock()

	resp := protocol.TunnelResponse{
		Subdomain:      fmt.Sprintf("session-%d", idx),
		PublicURL:      fmt.Sprintf("http://session-%d.test", idx),
		SessionSecret:  fmt.Sprintf("secret-%d", idx),
		MaxConnections: 1,
	}
	_ = json.NewEncoder(conn).Encode(resp)

	go func() {
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
	}()
}

func (f *fakeTunnelServer) controlCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.controls
}

func (f *fakeTunnelServer) dataRequestsSnapshot() []protocol.TunnelRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]protocol.TunnelRequest, len(f.dataRequests))
	copy(out, f.dataRequests)
	return out
}

func (f *fakeTunnelServer) waitDataRequests(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if len(f.dataRequestsSnapshot()) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d data requests, got %d", want, len(f.dataRequestsSnapshot()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *fakeTunnelServer) dropControl(idx int) {
	f.mu.Lock()
	conn := f.controlConns[idx]
	f.mu.Unlock()
	_ = conn.Close()
}

func (f *fakeTunnelServer) dataConnClosedCh(idx int) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dataClosed[idx]
}

func TestSelfHosted_ControlLoss_StopsReplenishingAndReportsDisconnected(t *testing.T) {
	f := newFakeTunnelServer(t)

	p := NewSelfHosted(f.addr(), "")
	if _, err := p.Connect(t.Context(), 3000); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer p.Close()

	if !p.IsConnected() {
		t.Fatal("expected connected after Connect")
	}
	f.waitDataRequests(t, 1)

	// The server drops the control connection (crash / network glitch).
	f.dropControl(0)

	deadline := time.Now().Add(2 * time.Second)
	for p.IsConnected() {
		if time.Now().After(deadline) {
			t.Fatal("expected provider to report disconnected after control connection loss")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// No new data sockets may be opened once the control connection is gone.
	before := len(f.dataRequestsSnapshot())
	time.Sleep(300 * time.Millisecond)
	if after := len(f.dataRequestsSnapshot()); after != before {
		t.Fatalf("expected no new data connections after control loss, got %d -> %d", before, after)
	}
}

func TestSelfHosted_Reconnect_UsesNewSubdomainAndCredentials(t *testing.T) {
	f := newFakeTunnelServer(t)

	p := NewSelfHosted(f.addr(), "")
	if _, err := p.Connect(t.Context(), 3000); err != nil {
		t.Fatalf("first Connect failed: %v", err)
	}
	defer p.Close()

	f.waitDataRequests(t, 1)

	firstSession := p.currentSession()
	if firstSession == nil {
		t.Fatal("expected an active session")
	}
	firstDataClosed := f.dataConnClosedCh(0)

	// Reconnect: the server assigns a new subdomain and a new secret.
	url, err := p.Connect(t.Context(), 3000)
	if err != nil {
		t.Fatalf("second Connect failed: %v", err)
	}
	if url != "http://session-2.test" {
		t.Fatalf("expected public URL of the new session, got %q", url)
	}

	second := p.currentSession()
	if second == nil {
		t.Fatal("expected a session after reconnect")
	}
	if second == firstSession {
		t.Fatal("expected a brand new session after reconnect")
	}
	if second.subdomain != "session-2" || second.secret != "secret-2" {
		t.Fatalf("expected new credentials session-2/secret-2, got %s/%s", second.subdomain, second.secret)
	}

	// The old session's data socket must be closed, never reused.
	select {
	case <-firstDataClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("old session's data connection was not closed on reconnect")
	}

	// Every data socket opened after the reconnect carries the new credentials.
	deadline := time.Now().Add(2 * time.Second)
	for {
		found := false
		for _, req := range f.dataRequestsSnapshot() {
			if req.Subdomain == "session-2" && req.SessionSecret == "secret-2" {
				found = true
				break
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no data connection used the new session credentials: %+v", f.dataRequestsSnapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSelfHosted_ControlLoss_RealServer(t *testing.T) {
	srv := server.NewServer("localhost", 0, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() { _ = srv.Start(ctx) }()
	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("server did not become ready")
	}

	p := NewSelfHosted(srv.ControlAddr(), "")
	if _, err := p.Connect(ctx, 3000); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer p.Close()

	if !p.IsConnected() {
		t.Fatal("expected connected after Connect")
	}

	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for p.IsConnected() {
		if time.Now().After(deadline) {
			t.Fatal("expected provider to report disconnected after server stop")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSelfHosted_DialDataConn_NotConnected(t *testing.T) {
	p := NewSelfHosted("localhost:0", "example")
	if _, err := p.dialDataConn(t.Context()); err == nil {
		t.Fatal("expected error when dialing without an active session")
	}
}
