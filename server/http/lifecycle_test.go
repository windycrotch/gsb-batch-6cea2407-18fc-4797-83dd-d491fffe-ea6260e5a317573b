package http

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/efegreat/forgo/logger"
	"github.com/efegreat/forgo/operation"
	"github.com/efegreat/forgo/transport"

	"github.com/rs/zerolog"
)

// testClient sends the requests of the lifecycle tests. It keeps no connection alive: when no idle connection
// is ready, http.Transport dials a new one, and it pools that one unused when an idle one frees up first, while
// Shutdown waits up to 5 seconds for a connection that has not sent a request.
var testClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

// freeAddr returns a local TCP address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// startServer runs Serve in the background, waits until the server answers, and returns what Serve returns.
func startServer(t *testing.T, s *server) <-chan error {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- s.Serve() }()
	for range 100 {
		resp, err := testClient.Get("http://" + s.cfg.Addr + "/health")
		if err == nil {
			_ = resp.Body.Close()
			return served
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server did not start")
	return nil
}

// waitServed waits for Serve to return and fails the test unless it returned nil.
func waitServed(t *testing.T, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

// blockingRoutes returns testRoutes and a /block route whose handler reports on started, then waits for release
// or for its context to end, which it reports on canceled.
func blockingRoutes(started, canceled chan<- struct{}, release <-chan struct{}) []RouteConfig {
	block := HandlerAs[struct{}, struct{}](func() Handler[struct{}, struct{}] {
		return func(ctx context.Context, _ struct{}) (struct{}, error) {
			started <- struct{}{}
			select {
			case <-release:
				return struct{}{}, nil
			case <-ctx.Done():
				canceled <- struct{}{}
				return struct{}{}, ctx.Err()
			}
		}
	})
	return append(testRoutes(), RouteConfig{Name: "block", Method: "GET", Path: "/block", Handler: block})
}

func TestServeAfterTerminate(t *testing.T) {
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: testRoutes()})
	if err := s.Terminate(context.Background()); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve() }()
	waitServed(t, served)
}

func TestServeListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	s := newTestServer(t, Config{Addr: ln.Addr().String(), Routes: testRoutes()})
	if err := s.Serve(); err == nil {
		t.Fatal("Serve on a taken address returned nil")
	}
}

// ServeListener serves on the listener it is given, whatever Config.Addr says, and closes it.
func TestServeListener(t *testing.T) {
	s := newTestServer(t, Config{Addr: "bogus", Routes: testRoutes()})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- s.ServeListener(ln) }()

	resp, err := testClient.Get("http://" + ln.Addr().String() + "/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	if err := s.Terminate(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitServed(t, served)
	if _, err := ln.Accept(); err == nil {
		t.Fatal("listener open after Terminate")
	}
}

// Handler serves a request in process with the values of the server's context, such as its logger, and the
// cancellation of the request's own.
func TestHandler(t *testing.T) {
	started, canceled, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	s := newTestServer(t, Config{Routes: blockingRoutes(started, canceled, release)})
	var logs bytes.Buffer
	if err := s.Init(logger.NewCtx(context.Background(), zerolog.New(&logs).With().Str("server", "in-process").Logger())); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if !bytes.Contains(logs.Bytes(), []byte(`"server":"in-process"`)) {
		t.Fatalf("request not logged with the server's logger: %s", logs.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/block", nil).WithContext(ctx))
	}()
	<-started
	cancel()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not see its request canceled")
	}
	<-served
}

// TestTerminateWaitsForRequests checks that Terminate returns only once the request in flight is answered.
func TestTerminateWaitsForRequests(t *testing.T) {
	started, canceled, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: blockingRoutes(started, canceled, release)})
	served := startServer(t, s)

	answered := make(chan int, 1)
	go func() {
		resp, err := testClient.Get("http://" + s.cfg.Addr + "/block")
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	<-started

	terminated := make(chan error, 1)
	go func() { terminated <- s.Terminate(context.Background()) }()
	select {
	case err := <-terminated:
		t.Fatalf("Terminate returned %v while a request was in flight", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-terminated; err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if status := <-answered; status != http.StatusOK {
		t.Fatalf("request answered %d, want 200", status)
	}
	waitServed(t, served)
}

// TestKillClosesConnections checks that Terminate gives up when its context ends, and that Kill then closes the
// connection of the request in flight, which cancels its context.
func TestKillClosesConnections(t *testing.T) {
	started, canceled, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: blockingRoutes(started, canceled, release)})
	served := startServer(t, s)

	failed := make(chan error, 1)
	go func() {
		resp, err := testClient.Get("http://" + s.cfg.Addr + "/block")
		if err == nil {
			_ = resp.Body.Close()
		}
		failed <- err
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Terminate(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("terminate: %v, want the context's error", err)
	}

	s.Kill()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Kill did not cancel the request's context")
	}
	if err := <-failed; err == nil {
		t.Fatal("the client got a response from a killed server")
	}
	waitServed(t, served)
}

// TestTerminatingClosesOnTerminate checks that a long-lived response, such as server-sent events, learns
// from State.Terminating that the server terminates, so that Terminate does not wait for its deadline.
func TestTerminatingClosesOnTerminate(t *testing.T) {
	started := make(chan struct{}, 1)
	events := HandlerAs[struct{}, struct{}](func() Handler[struct{}, struct{}] {
		return func(ctx context.Context, _ struct{}) (struct{}, error) {
			op, _ := operation.FromCtx(ctx)
			started <- struct{}{}
			<-op.State.(*State).Terminating()
			return struct{}{}, nil
		}
	})
	routes := append(testRoutes(), RouteConfig{Name: "events", Method: "GET", Path: "/events", Handler: events})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: routes})
	served := startServer(t, s)

	answered := make(chan int, 1)
	go func() {
		resp, err := testClient.Get("http://" + s.cfg.Addr + "/events")
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Terminate(ctx); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if status := <-answered; status != http.StatusOK {
		t.Fatalf("request answered %d, want 200", status)
	}
	waitServed(t, served)
}

// hijackRoutes returns testRoutes and a /hijack route whose handler hijacks the connection, answers 101 on it,
// and runs then, before it closes the connection and returns nil.
func hijackRoutes(then func(st *State, conn net.Conn)) []RouteConfig {
	hijack := HandlerAs[struct{}, struct{}](func() Handler[struct{}, struct{}] {
		return func(ctx context.Context, _ struct{}) (struct{}, error) {
			op, _ := operation.FromCtx(ctx)
			st := op.State.(*State)
			conn, rw, err := http.NewResponseController(st.Writer).Hijack()
			if err != nil {
				return struct{}{}, err
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
			_ = rw.Flush()
			then(st, conn)
			return struct{}{}, nil
		}
	})
	return append(testRoutes(), RouteConfig{Name: "hijack", Method: "GET", Path: "/hijack", Handler: hijack})
}

// dialHijack sends a request to /hijack and reads the 101 its handler answers.
func dialHijack(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, "GET /hijack HTTP/1.1\r\nHost: test\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("answered %d, want 101", resp.StatusCode)
	}
	return conn
}

// lockedBuffer is a bytes.Buffer that is safe for concurrent use, for net/http's error log.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTerminateWaitsForHijacked checks that Terminate closes State.Terminating and waits for the handler of a
// hijacked connection to return, which http.Server.Shutdown does not, and that the server writes no response
// on a hijacked connection.
func TestTerminateWaitsForHijacked(t *testing.T) {
	terminating, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	routes := hijackRoutes(func(st *State, _ net.Conn) {
		<-st.Terminating()
		close(terminating)
		<-release
		close(returned)
	})
	errorLog := &lockedBuffer{}
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: routes, ErrorLog: log.New(errorLog, "", 0)})
	served := startServer(t, s)
	dialHijack(t, s.cfg.Addr)

	terminated := make(chan error, 1)
	go func() { terminated <- s.Terminate(context.Background()) }()
	<-terminating
	select {
	case err := <-terminated:
		t.Fatalf("Terminate returned %v while the handler of a hijacked connection ran", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-terminated; err != nil {
		t.Fatalf("terminate: %v", err)
	}
	select {
	case <-returned:
	default:
		t.Fatal("Terminate returned before the handler")
	}
	waitServed(t, served)
	if logged := errorLog.String(); logged != "" {
		t.Fatalf("net/http logged %q", logged)
	}
}

// TestKillClosesHijacked checks that Terminate gives up on a hijacked connection when its context ends, and
// that Kill then closes the connection, so that its handler's reads fail.
func TestKillClosesHijacked(t *testing.T) {
	started, readFailed := make(chan struct{}), make(chan error, 1)
	routes := hijackRoutes(func(_ *State, conn net.Conn) {
		close(started)
		_, err := conn.Read(make([]byte, 1))
		readFailed <- err
	})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: routes})
	served := startServer(t, s)
	dialHijack(t, s.cfg.Addr)
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Terminate(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("terminate: %v, want the context's error", err)
	}

	s.Kill()
	select {
	case err := <-readFailed:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("read: %v, want net.ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Kill did not close the hijacked connection")
	}
	waitServed(t, served)
}

// Outside the server, Hijack reaches the writer below the recorder, and a connection is hijacked once.
func TestHijackOutsideServer(t *testing.T) {
	var _ http.Hijacker = (*ResponseRecorder)(nil)
	if _, _, err := newResponseRecorder(httptest.NewRecorder(), 0).Hijack(); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("hijack: %v, want http.ErrNotSupported", err)
	}

	server, client := net.Pipe()
	defer client.Close()
	rec := newResponseRecorder(hijackableWriter{ResponseWriter: httptest.NewRecorder(), conn: server}, 0)
	if conn, _, err := rec.Hijack(); err != nil || conn != server {
		t.Fatalf("hijack: %v, %v", conn, err)
	}
	if !rec.Written() {
		t.Fatal("a hijacked response is not written")
	}
	if _, _, err := rec.Hijack(); !errors.Is(err, http.ErrHijacked) {
		t.Fatalf("second hijack: %v, want http.ErrHijacked", err)
	}
}

// hijackableWriter is an http.ResponseWriter that hands conn over.
type hijackableWriter struct {
	http.ResponseWriter
	conn net.Conn
}

func (w hijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

// A connection that net/http hijacks while the server is killed is closed as soon as it is recorded.
func TestHijackedAfterKill(t *testing.T) {
	var h hijacks
	w := &ResponseRecorder{}
	h.start(w)
	h.kill()

	server, client := net.Pipe()
	defer client.Close()
	h.hijacked(w, server)
	if _, err := server.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write: %v, want the connection closed", err)
	}

	h.done(w)
	if err := h.wait(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

// TestHijackedAfterDrain checks that a connection hijacked once Terminate started is closed at once, since its
// request began after Shutdown stopped accepting them: waiting for its handler would hold the termination.
func TestHijackedAfterDrain(t *testing.T) {
	var h hijacks
	w := &ResponseRecorder{}
	h.start(w)
	h.drain()

	server, client := net.Pipe()
	defer client.Close()
	h.hijacked(w, server)
	if _, err := server.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write: %v, want the connection closed", err)
	}

	h.done(w)
	if err := h.wait(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}
}

// TestHijackedConcurrentlyWithDrain checks under the race detector that drain and hijack meet without losing
// the connection: whichever order they run in, the connection is closed at most once, and only once it is
// closed does its handler return, so that done never reports a connection twice.
func TestHijackedConcurrentlyWithDrain(t *testing.T) {
	for range 50 {
		var h hijacks
		var closed atomic.Int32
		w := &ResponseRecorder{}
		h.start(w)

		server, client := net.Pipe()
		defer client.Close()

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); <-start; h.drain() }()
		go func() { defer wg.Done(); <-start; h.hijacked(w, countingConn{Conn: server, closed: &closed}) }()
		close(start)
		wg.Wait()

		if h.conns[w] == nil {
			t.Fatalf("drain or hijack lost the handler")
		}
		if got := closed.Load(); got > 1 {
			t.Fatalf("connection closed %d times, want at most 1", got)
		}
		h.done(w)
		if got := closed.Load(); got > 1 {
			t.Fatalf("connection closed %d times, want at most 1", got)
		}
	}
}

// countingConn counts the Closes of its connection.
type countingConn struct {
	net.Conn
	closed *atomic.Int32
}

func (c countingConn) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

// TestTerminateRejectsNewConnection checks that a request sent once Terminate started is refused, while a
// request in flight is answered, with real listeners: the caller sees a refused connection, not one to a server
// that is about to exit.
func TestTerminateRejectsNewConnection(t *testing.T) {
	started, canceled, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: blockingRoutes(started, canceled, release)})
	served := startServer(t, s)

	answered := make(chan int, 1)
	go func() {
		resp, err := testClient.Get("http://" + s.cfg.Addr + "/block")
		if err != nil {
			answered <- 0
			return
		}
		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()
	<-started

	terminated := make(chan error, 1)
	go func() { terminated <- s.Terminate(context.Background()) }()

	// The listener is closed before the request in flight finishes.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if conn, err := net.DialTimeout("tcp", s.cfg.Addr, time.Second); err != nil {
			break // refused: the listener is closed
		} else {
			_ = conn.Close()
		}
		if time.Now().After(deadline) {
			t.Fatal("the listener accepted a connection while the request in flight was still answered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	close(release)
	if err := <-terminated; err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if status := <-answered; status != http.StatusOK {
		t.Fatalf("request in flight answered %d, want 200", status)
	}
	waitServed(t, served)
}

// TestTerminateDrainsHijacked checks the whole termination on real listeners: a hijacked connection that returns
// when Terminating closes ends within the deadline, Terminate returns before its deadline, and no hijacked
// connection outlives the server.
func TestTerminateDrainsHijacked(t *testing.T) {
	hijacked, returned := make(chan struct{}), make(chan struct{})
	routes := hijackRoutes(func(st *State, _ net.Conn) {
		close(hijacked)
		<-st.Terminating()
		close(returned)
	})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: routes})
	served := startServer(t, s)
	dialHijack(t, s.cfg.Addr)
	<-hijacked

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Terminate(ctx); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	select {
	case <-returned:
	default:
		t.Fatal("Terminate returned before the handler of the hijacked connection")
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("Terminate outlived its deadline: %v", err)
	}
	waitServed(t, served)
}

// TestTerminateForcesHijacked checks that a hijacked connection whose handler did not return by the deadline is
// forced closed after Terminate gave up, so that its reads fail and the server can exit: Terminate returns
// ctx's error, and Kill then closes the connection.
func TestTerminateForcesHijacked(t *testing.T) {
	started, readFailed := make(chan struct{}), make(chan error, 1)
	routes := hijackRoutes(func(_ *State, conn net.Conn) {
		close(started)
		_, err := conn.Read(make([]byte, 1)) // until Kill closes it
		readFailed <- err
	})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: routes})
	served := startServer(t, s)
	dialHijack(t, s.cfg.Addr)
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Terminate(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("terminate: %v, want the context's error", err)
	}

	s.Kill()
	select {
	case err := <-readFailed:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("read: %v, want net.ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hijacked connection did not end after Kill")
	}
	waitServed(t, served)
}

// TestTerminateThenHijackIsClosed checks the concurrent case on real listeners: a request that reaches a handler
// once the listener is closed hijacks its connection after Terminate started, and that connection is closed at
// once, so the handler's reads fail and Terminate returns without waiting for it.
func TestTerminateThenHijackIsClosed(t *testing.T) {
	proceed := make(chan struct{})
	hijacked, readFailed := make(chan struct{}), make(chan error, 1)
	hijack := HandlerAs[struct{}, struct{}](func() Handler[struct{}, struct{}] {
		return func(ctx context.Context, _ struct{}) (struct{}, error) {
			op, _ := operation.FromCtx(ctx)
			<-proceed // the connection was accepted before Terminate, its handler runs after it
			conn, rw, err := http.NewResponseController(op.State.(*State).Writer).Hijack()
			if err != nil {
				readFailed <- err
				return struct{}{}, err
			}
			defer conn.Close()
			close(hijacked)
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
			_ = rw.Flush()
			_, err = conn.Read(make([]byte, 1))
			readFailed <- err
			return struct{}{}, nil
		}
	})
	routes := append(testRoutes(), RouteConfig{Name: "late", Method: "GET", Path: "/late", Handler: hijack})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: routes})
	served := startServer(t, s)

	conn, err := net.Dial("tcp", s.cfg.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET /late HTTP/1.1\r\nHost: test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// The request reached its handler, which blocks until Terminate started.
	time.Sleep(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	terminated := make(chan error, 1)
	go func() { terminated <- s.Terminate(ctx) }()
	time.Sleep(20 * time.Millisecond) // Shutdown is waiting for the request handed to the handler
	close(proceed)                    // the handler hijacks now, after Terminate started

	select {
	case <-hijacked:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not hijack")
	}
	select {
	case err := <-readFailed:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("read: %v, want net.ErrClosed: the connection hijacked after Terminate started must be closed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the connection hijacked after Terminate started was not closed")
	}
	if err := <-terminated; err != nil {
		t.Fatalf("terminate: %v", err)
	}
	waitServed(t, served)
}

// TestTerminateRepeated checks that Terminate may run concurrently, and more than once, without closing a
// connection twice or panicking: every call returns the ctx error while a hijacked handler runs, and Kill then
// closes it once.
func TestTerminateRepeated(t *testing.T) {
	started := make(chan struct{})
	routes := hijackRoutes(func(_ *State, conn net.Conn) {
		close(started)
		_, _ = conn.Read(make([]byte, 1)) // until Kill closes it
	})
	s := newTestServer(t, Config{Addr: freeAddr(t), Routes: routes})
	served := startServer(t, s)
	dialHijack(t, s.cfg.Addr)
	<-started

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if err := s.Terminate(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("terminate: %v, want the context's error", err)
			}
		}()
	}
	wg.Wait()
	s.Kill()
	waitServed(t, served)
}

// TestHijackedAfterDone checks that a hijack that reaches the tracker after its handler returned, which no wait
// covers, closes the connection and reports it closed once, since done could not.
func TestHijackedAfterDone(t *testing.T) {
	var h hijacks
	states := &stateRecorder{}
	h.state = states
	w := &ResponseRecorder{}
	h.start(w)
	h.done(w) // the handler returned before net/http finished hijacking

	server, client := net.Pipe()
	defer client.Close()
	h.hijacked(w, server)
	if _, err := server.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write: %v, want the connection closed", err)
	}
	if !slices.Equal(states.states, []transport.ConnState{transport.ConnClosed}) {
		t.Fatalf("reported %v, want one ConnClosed", states.states)
	}
}

// stateRecorder records the connection states reported to it.
type stateRecorder struct {
	states []transport.ConnState
}

func (r *stateRecorder) OnAcceptError(error) {}

func (r *stateRecorder) OnConnState(_ net.Conn, state transport.ConnState) {
	r.states = append(r.states, state)
}
