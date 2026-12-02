package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/kernelshard/expose/internal/pool"
	"github.com/kernelshard/expose/internal/server/protocol"
)

const (
	defaultMaxDataConnections = 10
	clientMaxDataConnections  = 30
	defaultHeartBeatInterval  = 20 * time.Second
	dataConnRetryDelay        = 500 * time.Millisecond
	heartbeatWriteTimeout     = 5 * time.Second
)

// SelfHosted implements the Provider interface that connects to self-hosted expose server.
type SelfHosted struct {
	serverAddr        string // e.g: tunnel.mysite.com:7890
	subdomain         string // requested subdomain; never overwritten by the server-assigned one
	token             string
	heartbeatInterval time.Duration

	mu             sync.RWMutex
	session        *session
	publicURL      string
	connected      bool
	maxConnections int
}

// session is one registration of a tunnel. Everything that belongs to the
// session - the control socket, the credentials and the data sockets opened
// for it - is owned by this struct. When the session ends it is closed exactly
// once, and both the control connection and every data connection are closed
// so a later Connect can never write to state belonging to an older session.
type session struct {
	provider  *SelfHosted
	conn      net.Conn
	subdomain string
	secret    string
	ctx       context.Context
	cancel    context.CancelFunc

	mu        sync.Mutex
	closed    bool
	dataConns map[net.Conn]struct{}
}

// NewSelfHosted creates a new self-hosted provider.
// publicURL and connected will be set after the first connection.
// serverAddr is the address of the control plane. eg. localhost:7890
// subdomain is the requested subdomain. empty = random subdomain
func NewSelfHosted(serverAddr string, subdomain string) *SelfHosted {
	return &SelfHosted{
		serverAddr:        serverAddr,
		subdomain:         subdomain,
		heartbeatInterval: defaultHeartBeatInterval,
	}
}

func (s *SelfHosted) WithToken(token string) *SelfHosted {
	s.token = strings.TrimSpace(token)
	return s
}

// Name returns the name of the provider.
func (s *SelfHosted) Name() string {
	return "selfhosted"
}

// currentSession returns the active session, if any.
func (s *SelfHosted) currentSession() *session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.session
}

// track registers a data connection with the session. It reports false when the
// session has already ended, in which case the caller must close the socket.
func (sess *session) track(conn net.Conn) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.closed {
		return false
	}
	sess.dataConns[conn] = struct{}{}
	return true
}

func (sess *session) untrack(conn net.Conn) {
	sess.mu.Lock()
	delete(sess.dataConns, conn)
	sess.mu.Unlock()
}

// close ends the session: it cancels every goroutine bound to it, closes the
// control connection and closes all data connections that were opened for it.
func (sess *session) close() {
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	conns := make([]net.Conn, 0, len(sess.dataConns))
	for conn := range sess.dataConns {
		conns = append(conns, conn)
	}
	sess.dataConns = nil
	sess.mu.Unlock()

	sess.cancel()
	if sess.conn != nil {
		_ = sess.conn.Close()
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// sessionLost handles an unexpected end of a session (control socket closed or
// heartbeat failure): the session is torn down and, if it is still the active
// one, the provider reports itself as disconnected. No new data connections
// are opened afterwards.
func (s *SelfHosted) sessionLost(sess *session) {
	sess.close()

	s.mu.Lock()
	if s.session == sess {
		s.session = nil
		s.connected = false
	}
	s.mu.Unlock()
}

// startHeartBeat periodically pings the server to keep the control connection alive.
func (s *SelfHosted) startHeartBeat(ctx context.Context) {
	sess := s.currentSession()
	if sess == nil {
		return
	}

	interval := s.heartbeatInterval
	if interval <= 0 {
		interval = defaultHeartBeatInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.ctx.Done():
			return
		case <-ticker.C:
			if sess.conn == nil {
				return
			}
			_ = sess.conn.SetWriteDeadline(time.Now().Add(heartbeatWriteTimeout))
			if _, err := sess.conn.Write([]byte("PING\n")); err != nil {
				fmt.Printf("[selfhosted] control connection lost: %v\n", err)
				s.sessionLost(sess)
				return
			}
			_ = sess.conn.SetWriteDeadline(time.Time{})
		}
	}
}

// watchControl blocks reading the control connection and tears the session down
// as soon as the server closes it.
func (s *SelfHosted) watchControl(sess *session) {
	buf := make([]byte, 1024)
	for {
		if _, err := sess.conn.Read(buf); err != nil {
			s.sessionLost(sess)
			return
		}
	}
}

// Connect establishes a connection to the self-hosted server.
// It sends a registration request and returns the public URL & set connection to
// conn to user for further use.
func (s *SelfHosted) Connect(ctx context.Context, localPort int) (string, error) {
	// 1. Connect to server control plane
	conn, err := net.Dial("tcp", s.serverAddr)
	if err != nil {
		return "", fmt.Errorf("failed to connect to server %w", err)
	}

	// 2. Send registration request
	req := protocol.TunnelRequest{
		Type:      protocol.TypeControl,
		Subdomain: s.subdomain,
		Token:     s.token,
	}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		return "", err
	}
	// 3. Read server response (we expect a RegisterResponse) which contains the public URL
	var resp protocol.TunnelResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		conn.Close()
		return "", err
	}

	if resp.Error != "" {
		conn.Close()
		return "", fmt.Errorf("server error: %s", resp.Error)
	}

	maxConns := defaultMaxDataConnections
	if resp.MaxConnections > 0 {
		maxConns = min(resp.MaxConnections, clientMaxDataConnections)
	}

	// 4. Create a fresh session. Credentials and the assigned subdomain are
	// captured here, so a reconnect always uses the values generated for the
	// new registration rather than anything left over from a previous one.
	sessCtx, cancel := context.WithCancel(ctx)
	sess := &session{
		provider:  s,
		conn:      conn,
		subdomain: resp.Subdomain,
		secret:    resp.SessionSecret,
		ctx:       sessCtx,
		cancel:    cancel,
		dataConns: make(map[net.Conn]struct{}),
	}

	s.mu.Lock()
	old := s.session
	s.session = sess
	s.publicURL = resp.PublicURL
	s.connected = true
	s.maxConnections = maxConns
	s.mu.Unlock()

	// Any previous session is now obsolete: close it before its goroutines can
	// touch the new registration's state.
	if old != nil && old != sess {
		old.close()
	}

	// 5. Open data connections
	go s.openDataConnections(sess, localPort, maxConns)
	// 6. Start heartbeat and control watcher to notice a lost control connection
	go s.startHeartBeat(sessCtx)
	go s.watchControl(sess)

	return resp.PublicURL, nil
}

// IsConnected returns true if the provider is connected to the server.
func (s *SelfHosted) IsConnected() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connected
}

// PublicURL returns the public URL of the tunnel. e.g format: http://subdomain.domain.com:port
func (s *SelfHosted) PublicURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.publicURL
}

// Close disconnects the tunnel and cleans up resources.
func (s *SelfHosted) Close() error {
	s.mu.Lock()
	s.connected = false
	s.publicURL = ""
	sess := s.session
	s.session = nil
	s.mu.Unlock()

	if sess != nil {
		sess.close()
	}
	return nil
}

// openDataConnections continuously maintains a pool of TCP connections to the server.
// Each connection is held ready to proxy an incoming visitor request to the local port.
func (s *SelfHosted) openDataConnections(sess *session, localPort, maxConns int) {
	for range maxConns {
		go s.handleDataConnection(sess, localPort)
	}
}

// handleDataConnection handles a single data connection slot. It only
// replenishes while the session is alive, so a lost control connection stops
// the tunnel from registering further data sockets.
func (s *SelfHosted) handleDataConnection(sess *session, localPort int) {
	for {
		select {
		case <-sess.ctx.Done():
			return
		default:
		}

		conn, err := s.dialDataConnFor(sess.ctx, sess)
		if err != nil {
			select {
			case <-sess.ctx.Done():
				return
			case <-time.After(dataConnRetryDelay):
				continue
			}
		}

		// A connection that finished dialing after the session ended must never
		// be used or placed in somebody else's queue.
		if !sess.track(conn) {
			_ = conn.Close()
			return
		}

		s.proxyRequest(sess.ctx, conn, localPort)
		sess.untrack(conn)
	}
}

// dialDataConn dials to the server and tries to get a net.Conn or error using
// the credentials of the current session.
func (s *SelfHosted) dialDataConn(ctx context.Context) (net.Conn, error) {
	sess := s.currentSession()
	if sess == nil {
		return nil, errors.New("selfhosted: not connected")
	}
	return s.dialDataConnFor(ctx, sess)
}

// dialDataConnFor dials the server and registers a data socket for the given session.
func (s *SelfHosted) dialDataConnFor(ctx context.Context, sess *session) (net.Conn, error) {
	var dialer net.Dialer

	serverConn, err := dialer.DialContext(ctx, "tcp", s.serverAddr)
	if err != nil {
		return nil, err
	}

	dataReq := protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     sess.subdomain,
		SessionSecret: sess.secret,
	}
	if err := json.NewEncoder(serverConn).Encode(dataReq); err != nil {
		serverConn.Close()
		return nil, err
	}

	return serverConn, nil
}

// proxyRequest proxies traffic bidirectionally between the tunnel and the local server.
func (s *SelfHosted) proxyRequest(ctx context.Context, tunnelConn net.Conn, localPort int) {
	defer tunnelConn.Close()

	// 1. Defer local dial: wait for visitor request bytes to arrive over the tunnel.
	// This prevents holding open idle connections to localhost and avoids log spam
	// if the local app hasn't been started yet.
	buf := make([]byte, 4*1024)
	n, err := tunnelConn.Read(buf)
	if err != nil {
		return

	}

	localAddr := fmt.Sprintf("localhost:%d", localPort)
	var dialer net.Dialer
	localConn, err := dialer.DialContext(ctx, "tcp", localAddr)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Printf("[selfhosted] failed to connect to localhost:%d: %v\n", localPort, err)
			resp := fmt.Sprintf(
				"HTTP/1.1 502 Bad Gateway\r\n"+
					"Content-Type: text/html\r\n"+
					"Connection: close\r\n\r\n"+
					"<html><body><h2>502 Bad Gateway</h2><p>Failed to connect to localhost:%d - is your server running?</p></body></html>\n",
				localPort,
			)
			_, _ = tunnelConn.Write([]byte(resp))
		}
		return
	}
	defer localConn.Close()

	// 2. Forward the initial chunk of the request (already read into buf) to the local app.
	if _, err := localConn.Write(buf[:n]); err != nil {
		return
	}

	var wg sync.WaitGroup

	// Forward request: stays open until tunnel closes or response completes
	wg.Go(func() {
		_, _ = pool.Copy(localConn, tunnelConn)
		localConn.Close()
	})

	// Forward response: when local server finishes (EOF), closing tunnelConn
	// intentionally unblocks the reader above
	wg.Go(func() {
		_, _ = pool.Copy(tunnelConn, localConn)
		tunnelConn.Close()
	})

	wg.Wait()
}
