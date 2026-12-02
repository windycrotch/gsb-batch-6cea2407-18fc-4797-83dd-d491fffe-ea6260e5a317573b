// Hermetic test doubles and helpers for the request-quota / release tests.
//
// The fake websocket implements the same wsConn interface as
// *websocket.Conn and records every outgoing signaling frame while allowing
// tests to queue inbound messages or simulate a socket drop. No real network,
// Redis or WebRTC media is involved.

package main

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// gsbFakeWS is an in-memory websocket connection.
type gsbFakeWS struct {
	mu      sync.Mutex
	sent    []string
	closed  bool
	writeEr error

	closeCh chan struct{}
	readCh  chan gsbRead
}

type gsbRead struct {
	messageType int
	data        []byte
	err         error
}

func gsbNewFakeWS() *gsbFakeWS {
	return &gsbFakeWS{
		sent:    make([]string, 0, 32),
		closeCh: make(chan struct{}),
		readCh:  make(chan gsbRead, 256),
	}
}

func (f *gsbFakeWS) ReadMessage() (int, []byte, error) {
	select {
	case r := <-f.readCh:
		return r.messageType, r.data, r.err
	case <-f.closeCh:
		return 0, nil, websocket.ErrCloseSent
	}
}

func (f *gsbFakeWS) WriteMessage(messageType int, data []byte) error {
	if messageType != websocket.TextMessage {
		return nil
	}

	s := string(data)

	f.mu.Lock()
	f.sent = append(f.sent, s)
	f.mu.Unlock()

	return f.writeEr
}

func (f *gsbFakeWS) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed {
		return nil
	}
	f.closed = true
	close(f.closeCh)
	return nil
}

func (f *gsbFakeWS) SetReadLimit(_ int64) {}

// gsbQueueRaw enqueues a raw signaling text message for the handler read loop.
func (f *gsbFakeWS) gsbQueueRaw(raw string) {
	f.readCh <- gsbRead{messageType: websocket.TextMessage, data: []byte(raw)}
}

// gsbQueue enqueues a parsed signaling message.
func (f *gsbFakeWS) gsbQueue(msg SignalingMessage) {
	f.gsbQueueRaw(msg.serialize())
}

// gsbDisconnect simulates the underlying websocket dropping (ReadMessage fails).
func (f *gsbFakeWS) gsbDisconnect() {
	_ = f.Close()
}

// gsbRawFrames returns copies of all serialized frames sent so far.
func (f *gsbFakeWS) gsbRawFrames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.sent))
	copy(out, f.sent)
	return out
}

// gsbFrames parses all frames sent so far.
func (f *gsbFakeWS) gsbFrames() []SignalingMessage {
	raw := f.gsbRawFrames()

	out := make([]SignalingMessage, 0, len(raw))
	for _, s := range raw {
		out = append(out, parseSignalingMessage(s))
	}
	return out
}

// gsbCountMethod counts sent frames with the given method (case-insensitive).
func (f *gsbFakeWS) gsbCountMethod(method string) int {
	count := 0
	for _, msg := range f.gsbFrames() {
		if msg.method == method {
			count++
		}
	}
	return count
}

// gsbWaitForFrame polls the sent frames until pred matches one or the timeout
// elapses. It returns the matching frame.
func (f *gsbFakeWS) gsbWaitForFrame(t *testing.T, timeout time.Duration, pred func(SignalingMessage) bool) SignalingMessage {
	t.Helper()

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		for _, msg := range f.gsbFrames() {
			if pred(msg) {
				return msg
			}
		}
		time.Sleep(2 * time.Millisecond)
	}

	t.Fatalf("gsb: timed out waiting for frame; sent frames: %v", f.gsbRawFrames())
	return SignalingMessage{}
}

// gsbWaitForCondition polls cond until it reports true or the timeout elapses.
func gsbWaitForCondition(t *testing.T, timeout time.Duration, cond func() bool, description string) {
	t.Helper()

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}

	t.Fatalf("gsb: condition not met within %s: %s", timeout, description)
}

// gsbNewTestNode builds a standalone node with no Redis connection and a
// configurable per-socket request limit.
func gsbNewTestNode(t *testing.T, requestLimit uint32) *WebRTC_CDN_Node {
	t.Helper()

	// Never require JWT in tests.
	t.Setenv("JWT_SECRET", "")

	// Keep test output readable.
	LOG_REQUESTS_ENABLED = false
	LOG_DEBUG_ENABLED = false

	node := &WebRTC_CDN_Node{id: "gsb-test-node"}
	node.init()

	// Standalone mode makes all Redis send paths no-ops; no redis client
	// is ever created because node.run() is not called.
	node.standAlone = true
	node.requestLimit = requestLimit
	node.ipLimit = 1000

	return node
}

// gsbNewTestHandler builds a Connection_Handler backed by a fake websocket.
// Real WebRTC source startup is replaced with a no-op so tests stay
// hermetic and fast.
func gsbNewTestHandler(t *testing.T, node *WebRTC_CDN_Node, id uint64) (*Connection_Handler, *gsbFakeWS) {
	t.Helper()

	ws := gsbNewFakeWS()

	h := &Connection_Handler{
		id:         id,
		ip:         "127.0.0.1",
		node:       node,
		connection: ws,
	}

	h.init()

	// Avoid creating real pion PeerConnections for PUBLISH requests.
	h.startSourceMedia = func(_ *WRTC_Source) {}

	return h, ws
}

// gsbRegisterInNode adds the handler to the node connection table, mirroring
// http_server.ServeHTTP, so the disconnect cleanup can remove it.
func gsbRegisterInNode(node *WebRTC_CDN_Node, h *Connection_Handler) {
	node.mutexConnections.Lock()
	defer node.mutexConnections.Unlock()

	node.connections[h.id] = h
}

// --- signaling message builders (keys use the wire/lowercase form) ---

func gsbPublishMsg(requestID, streamID, streamType string) SignalingMessage {
	return SignalingMessage{
		method: "PUBLISH",
		params: map[string]string{
			"request-id":  requestID,
			"stream-id":   streamID,
			"stream-type": streamType,
		},
	}
}

func gsbPlayMsg(requestID, streamID string) SignalingMessage {
	return SignalingMessage{
		method: "PLAY",
		params: map[string]string{
			"request-id": requestID,
			"stream-id":  streamID,
		},
	}
}

func gsbCloseMsg(requestID string) SignalingMessage {
	return SignalingMessage{
		method: "CLOSE",
		params: map[string]string{
			"request-id": requestID,
		},
	}
}

func gsbAnswerMsg(requestID, body string) SignalingMessage {
	return SignalingMessage{
		method: "ANSWER",
		params: map[string]string{
			"request-id": requestID,
		},
		body: body,
	}
}

func gsbCandidateMsg(requestID, body string) SignalingMessage {
	return SignalingMessage{
		method: "CANDIDATE",
		params: map[string]string{
			"request-id": requestID,
		},
		body: body,
	}
}

// gsbOKPredicate matches an OK frame for the given request id.
func gsbOKPredicate(requestID string) func(SignalingMessage) bool {
	return func(msg SignalingMessage) bool {
		return msg.method == "OK" && msg.params["request-id"] == requestID
	}
}

// gsbErrorPredicate matches an ERROR frame with the given code and request id.
func gsbErrorPredicate(code, requestID string) func(SignalingMessage) bool {
	return func(msg SignalingMessage) bool {
		return msg.method == "ERROR" &&
			msg.params["error-code"] == code &&
			msg.params["request-id"] == requestID
	}
}

// gsbClosePredicate matches a CLOSE notification for the request id.
func gsbClosePredicate(requestID, streamID string) func(SignalingMessage) bool {
	return func(msg SignalingMessage) bool {
		if msg.method != "CLOSE" || msg.params["request-id"] != requestID {
			return false
		}
		if streamID != "" && msg.params["stream-id"] != streamID {
			return false
		}
		return true
	}
}

// gsbAssertQuota asserts the counter and the table size both equal want.
func gsbAssertQuota(t *testing.T, h *Connection_Handler, want uint32) {
	t.Helper()

	h.statusMutex.Lock()
	gotCount := h.requestCount
	gotTable := len(h.requests)
	h.statusMutex.Unlock()

	if gotCount != want || uint32(gotTable) != want {
		t.Fatalf("gsb: quota mismatch: requestCount=%d tableSize=%d, want both %d", gotCount, gotTable, want)
	}
}

// gsbAssertHandlerTablesEmpty asserts all per-connection request tables are empty.
func gsbAssertHandlerTablesEmpty(t *testing.T, h *Connection_Handler) {
	t.Helper()

	h.statusMutex.Lock()
	defer h.statusMutex.Unlock()

	if len(h.requests) != 0 || len(h.sources) != 0 || len(h.sinks) != 0 || h.requestCount != 0 {
		t.Fatalf("gsb: handler tables not empty: requests=%v sources=%d sinks=%d count=%d",
			h.requests, len(h.sources), len(h.sinks), h.requestCount)
	}
}

// gsbAssertNodeState asserts the node registry has no sources, viewer groups
// or relays for the tested streams.
func gsbAssertNodeEmpty(t *testing.T, node *WebRTC_CDN_Node) {
	t.Helper()

	node.mutexStatus.Lock()
	defer node.mutexStatus.Unlock()

	if len(node.sources) != 0 {
		t.Fatalf("gsb: node.sources not empty: %v", gsbMapKeys(node.sources))
	}
	if len(node.sinks) != 0 {
		t.Fatalf("gsb: node.sinks not empty: %v", gsbMapKeys(node.sinks))
	}
	if len(node.relays) != 0 {
		t.Fatalf("gsb: node.relays not empty: %v", gsbMapKeys(node.relays))
	}
}

func gsbMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// gsbLogFrames is a small helper used in failure messages.
func gsbLogFrames(ws *gsbFakeWS) string {
	return fmt.Sprintf("%v", ws.gsbRawFrames())
}
