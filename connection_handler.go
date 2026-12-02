// Connection handler

package main

import (
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Period to send HEARTBEAT messages to the client
const HEARTBEAT_MSG_PERIOD_SECONDS = 30

// Max time with no HEARTBEAT messages to consider the connection dead
const HEARTBEAT_TIMEOUT_MS = 2 * HEARTBEAT_MSG_PERIOD_SECONDS * 1000

// Request types
const REQUEST_TYPE_PUBLISH = 1
const REQUEST_TYPE_PLAY = 2

// Connection_Handler - Stores status data
// of an active connection
type Connection_Handler struct {
	id uint64 // Connection ID
	ip string // Client IP address

	node       *WebRTC_CDN_Node // Reference to the node
	connection wsConn           // Reference to the websocket connection

	lastHeartbeat int64 // Timestamp: Last time a HEARTBEAT message was received

	closed bool // True if the connection is closed

	sendingMutex *sync.Mutex // Mutex to control sending messages
	statusMutex  *sync.Mutex // Mutex to control access to the status data

	requests     map[string]int // Map request-id -> REQUEST_TYPE_* for live requests
	requestCount uint32         // Number of live requests (always equals len(requests))

	sources map[string]*WRTC_Source // References to associated WebRTCs sources
	sinks   map[string]*WRTC_Sink   // References to associated WebRTC sinks

	// startSourceMedia, when non-nil, replaces the default
	// "go source.run()" media startup. It is used by tests to avoid
	// creating real WebRTC peer connections.
	startSourceMedia func(source *WRTC_Source)
}

// Initialize
func (h *Connection_Handler) init() {
	h.closed = false
	h.sendingMutex = &sync.Mutex{}
	h.statusMutex = &sync.Mutex{}
	h.requestCount = 0
	h.requests = make(map[string]int)
	h.sources = make(map[string]*WRTC_Source)
	h.sinks = make(map[string]*WRTC_Sink)
}

func (h *Connection_Handler) setClosed(value bool) {
	h.statusMutex.Lock()
	defer h.statusMutex.Unlock()
	h.closed = value
}

func (h *Connection_Handler) isClosed() bool {
	h.statusMutex.Lock()
	defer h.statusMutex.Unlock()
	return h.closed
}

// requestCountSnapshot returns the current quota counter.
// Used by tests and diagnostics.
func (h *Connection_Handler) requestCountSnapshot() uint32 {
	h.statusMutex.Lock()
	defer h.statusMutex.Unlock()
	return h.requestCount
}

// requestTableSize returns the number of entries in the request table.
func (h *Connection_Handler) requestTableSize() int {
	h.statusMutex.Lock()
	defer h.statusMutex.Unlock()
	return len(h.requests)
}

// Runs the handler
// Reads messages, parses them and applies them
func (h *Connection_Handler) run() {
	defer func() {
		if err := recover(); err != nil {
			switch x := err.(type) {
			case string:
				h.log("Error: " + x)
			case error:
				h.log("Error: " + x.Error())
			default:
				h.log("Connection Crashed!")
			}
		}
		h.log("Connection closed.")
		// Ensure connection is closed
		_ = h.connection.Close()
		h.setClosed(true)
		// Release all the request resources through the canonical path
		h.onClose()
		// Remove connection
		h.node.onConnectionClose(h.id, h.ip)
	}()

	c := h.connection

	h.log("Connection established.")

	h.lastHeartbeat = time.Now().UnixMilli()
	go h.sendHeartbeatMessages() // Start heartbeat

	for {
		mt, message, err := c.ReadMessage()
		if err != nil {
			break // Closed
		}

		if mt != websocket.TextMessage {
			continue
		}

		msg := parseSignalingMessage(string(message))
		h.logDebug("Received msg: " + msg.method)

		switch msg.method {
		case "HEARTBEAT":
			h.receiveHeartbeat()
		case "PUBLISH":
			h.receivePublishMessage(msg)
		case "PLAY":
			h.receivePlayMessage(msg)
		case "ANSWER":
			h.receiveAnswerMessage(msg)
		case "CANDIDATE":
			h.receiveCandidateMessage(msg)
		case "CLOSE":
			h.receiveCloseMessage(msg)
		default:
			h.logDebug("Unknown message: " + msg.method)
		}
	}
}

// Called when a HEARTBEAT message is received from the client
func (h *Connection_Handler) receiveHeartbeat() {
	h.statusMutex.Lock()
	defer h.statusMutex.Unlock()

	h.lastHeartbeat = time.Now().UnixMilli()
}

// Checks if the client is sending HEARTBEAT messages
// If not, closes the connection
func (h *Connection_Handler) checkHeartbeat() {
	h.statusMutex.Lock()

	now := time.Now().UnixMilli()
	mustClose := (now - h.lastHeartbeat) >= HEARTBEAT_TIMEOUT_MS

	h.statusMutex.Unlock()

	if mustClose {
		_ = h.connection.Close()
	}
}

// Task to send HEARTBEAT periodically
func (h *Connection_Handler) sendHeartbeatMessages() {
	for {
		time.Sleep(HEARTBEAT_MSG_PERIOD_SECONDS * time.Second)

		if h.isClosed() {
			return // Closed
		}

		// Send heartbeat message
		msg := SignalingMessage{
			method: "HEARTBEAT",
			params: nil,
			body:   "",
		}
		h.send(msg)

		// Check heartbeat
		h.checkHeartbeat()
	}
}

// addRequestLocked validates the request-id uniqueness and the per-socket
// quota, then inserts the request into the connection table.
//
// Returns an empty string on success or the error code to send back.
// The caller must hold h.statusMutex.
func (h *Connection_Handler) addRequestLocked(requestId string, requestType int) string {
	if h.requests[requestId] != 0 {
		return "PROTOCOL_ERROR"
	}

	// The limit is the maximum number of LIVE requests allowed on this
	// socket, so reaching it (count == limit) must reject the new request.
	if h.requestCount >= h.node.requestLimit {
		return "LIMIT_REQUESTS"
	}

	h.requestCount++
	h.requests[requestId] = requestType

	return ""
}

// removeRequestLocked removes the request entry for requestId from the
// connection table. The quota counter is decremented exactly once, and only
// when an entry was actually present. It returns the request kind together
// with the associated media objects (which may be nil for inconsistent state).
//
// The caller must hold h.statusMutex.
func (h *Connection_Handler) removeRequestLocked(requestId string) (requestType int, source *WRTC_Source, sink *WRTC_Sink) {
	requestType = h.requests[requestId]

	if requestType == 0 {
		return 0, nil, nil // Unknown or already released
	}

	if requestType == REQUEST_TYPE_PUBLISH {
		source = h.sources[requestId]
		delete(h.sources, requestId)
	} else if requestType == REQUEST_TYPE_PLAY {
		sink = h.sinks[requestId]
		delete(h.sinks, requestId)
	}

	delete(h.requests, requestId)

	if h.requestCount > 0 {
		h.requestCount--
	} else {
		// Defensive: keep the counter aligned with the table even if some
		// legacy path drifted.
		h.requestCount = 0
	}

	return requestType, source, sink
}

// releaseRequest is the canonical release path for a request owned by this
// connection: it is used by the client CLOSE message and by the whole
// websocket disconnection cleanup.
//
// The request table entry and the quota slot are removed exactly once. The
// media object and the node registry entry are torn down AFTER releasing the
// connection status lock, which prevents lock-order cycles with the WebRTC
// objects and the node registry.
//
// It returns true when a live request was released (false for unknown or
// already released request-ids).
func (h *Connection_Handler) releaseRequest(requestId string) bool {
	h.statusMutex.Lock()
	requestType, source, sink := h.removeRequestLocked(requestId)
	h.statusMutex.Unlock()

	if requestType == 0 {
		return false // Duplicate release or unknown request: ignore
	}

	switch requestType {
	case REQUEST_TYPE_PUBLISH:
		if source != nil {
			// Closes the peer connection and deregisters the source from
			// the node registry. No CLOSE frame is sent here: the release
			// was initiated by the client or by the socket going away.
			source.close(false, true)
		}
	case REQUEST_TYPE_PLAY:
		if sink != nil {
			// Closes the peer connection and removes the sink from the
			// node viewer registry (including relay cleanup when it was
			// the last viewer).
			sink.close()
		}
	}

	return true
}

// Called when a PUBLISH message is received from the client
func (h *Connection_Handler) receivePublishMessage(msg SignalingMessage) {
	requestId := msg.params["request-id"]
	streamId := msg.params["stream-id"]
	streamType := strings.ToUpper(msg.params["stream-type"])
	auth := msg.params["auth"]

	// Validate params

	if len(requestId) == 0 || len(requestId) > 255 {
		h.sendErrorMessage("INVALID_REQUEST_ID", "Request ID must be an string from 1 to 255 characters.", requestId)
		return
	}

	if len(streamId) == 0 || len(streamId) > 255 {
		h.sendErrorMessage("INVALID_STREAM_ID", "Stream ID must be an string from 1 to 255 characters.", requestId)
		return
	}

	if !checkAuthentication(auth, "stream_publish", streamId) {
		h.sendErrorMessage("INVALID_AUTH", "Invalid authentication provided.", requestId)
		return
	}

	hasAudio := true
	hasVideo := true

	if streamType == "AUDIO" {
		hasVideo = false
	} else if streamType == "VIDEO" {
		hasAudio = false
	}

	// Create source
	source := WRTC_Source{
		requestId:  requestId,
		sid:        streamId,
		node:       h.node,
		hasAudio:   hasAudio,
		hasVideo:   hasVideo,
		connection: h,
	}

	source.init()

	// Validate uniqueness and quota and reserve the table slot atomically.
	h.statusMutex.Lock()
	errorCode := h.addRequestLocked(requestId, REQUEST_TYPE_PUBLISH)
	if errorCode != "" {
		h.statusMutex.Unlock()

		if errorCode == "PROTOCOL_ERROR" {
			h.sendErrorMessage("PROTOCOL_ERROR", "You reused the same request ID for 2 different requests.", requestId)
		} else {
			h.sendErrorMessage("LIMIT_REQUESTS", "Too many requests on the same socket.", requestId)
		}
		return
	}

	h.sources[requestId] = &source
	h.statusMutex.Unlock()

	// Success response (sent outside the status lock)
	h.sendOkMessage(requestId)

	// Register the source in the node registry
	h.node.registerSource(&source)

	// Run the source media pipeline
	if h.startSourceMedia != nil {
		h.startSourceMedia(&source)
	} else {
		go source.run()
	}
}

// Called when a PLAY message is received from the client
func (h *Connection_Handler) receivePlayMessage(msg SignalingMessage) {
	requestId := msg.params["request-id"]
	streamId := msg.params["stream-id"]
	auth := msg.params["auth"]

	// Validate params

	if len(requestId) == 0 || len(requestId) > 255 {
		h.sendErrorMessage("INVALID_REQUEST_ID", "Request ID must be an string from 1 to 255 characters.", requestId)
		return
	}

	if len(streamId) == 0 || len(streamId) > 255 {
		h.sendErrorMessage("INVALID_STREAM_ID", "Stream ID must be an string from 1 to 255 characters.", requestId)
		return
	}

	if !checkAuthentication(auth, "stream_play", streamId) {
		h.sendErrorMessage("INVALID_AUTH", "Invalid authentication provided.", requestId)
		return
	}

	sinkId := h.node.getSinkID()

	// Create sink
	sink := WRTC_Sink{
		sinkId:     sinkId,
		requestId:  requestId,
		sid:        streamId,
		node:       h.node,
		connection: h,
	}

	sink.init()

	// Validate uniqueness and quota and reserve the table slot atomically.
	h.statusMutex.Lock()
	errorCode := h.addRequestLocked(requestId, REQUEST_TYPE_PLAY)
	if errorCode != "" {
		h.statusMutex.Unlock()

		if errorCode == "PROTOCOL_ERROR" {
			h.sendErrorMessage("PROTOCOL_ERROR", "You reused the same request ID for 2 different requests.", requestId)
		} else {
			h.sendErrorMessage("LIMIT_REQUESTS", "Too many requests on the same socket.", requestId)
		}
		return
	}

	h.sinks[requestId] = &sink
	h.statusMutex.Unlock()

	// Success responses (sent outside the status lock)
	h.sendOkMessage(requestId)
	h.sendStandbyMessage(requestId)

	// Register the sink in the node viewer registry
	h.node.registerSink(&sink)
}

// Called when an ANSWER message is received from the client
func (h *Connection_Handler) receiveAnswerMessage(msg SignalingMessage) {
	requestId := msg.params["request-id"]

	// Resolve the target object under the status lock only. Dispatching the
	// WebRTC call happens outside the lock so a slow/failing peer operation
	// cannot block request accounting or deadlock against close paths.
	h.statusMutex.Lock()
	requestType := h.requests[requestId]
	var source *WRTC_Source
	var sink *WRTC_Sink
	if requestType == REQUEST_TYPE_PUBLISH {
		source = h.sources[requestId]
	} else if requestType == REQUEST_TYPE_PLAY {
		sink = h.sinks[requestId]
	}
	h.statusMutex.Unlock()

	if source != nil {
		source.onAnswer(msg.body)
	} else if sink != nil {
		sink.onAnswer(msg.body)
	}
	// Unknown request-id or already released request: ignore.
}

// Called when a CANDIDATE message is received from the client
func (h *Connection_Handler) receiveCandidateMessage(msg SignalingMessage) {
	requestId := msg.params["request-id"]

	h.statusMutex.Lock()
	requestType := h.requests[requestId]
	var source *WRTC_Source
	var sink *WRTC_Sink
	if requestType == REQUEST_TYPE_PUBLISH {
		source = h.sources[requestId]
	} else if requestType == REQUEST_TYPE_PLAY {
		sink = h.sinks[requestId]
	}
	h.statusMutex.Unlock()

	if source != nil {
		source.onICECandidate(msg.body)
	} else if sink != nil {
		sink.onICECandidate(msg.body)
	}
	// Unknown request-id or already released request: ignore.
}

// Called when a CLOSE message is received from the client
func (h *Connection_Handler) receiveCloseMessage(msg SignalingMessage) {
	requestId := msg.params["request-id"]

	// Canonical idempotent release. A repeated CLOSE for an already released
	// request is a no-op.
	h.releaseRequest(requestId)
}

// Sends a message to the client
func (h *Connection_Handler) send(msg SignalingMessage) {
	h.sendingMutex.Lock()
	defer h.sendingMutex.Unlock()

	_ = h.connection.WriteMessage(websocket.TextMessage, []byte(msg.serialize()))
}

// Sends an ERROR message to the client
func (h *Connection_Handler) sendErrorMessage(code string, errMsg string, requestID string) {
	msg := SignalingMessage{
		method: "ERROR",
		params: make(map[string]string),
		body:   "",
	}

	msg.params["Error-Code"] = code
	msg.params["Error-Message"] = errMsg
	msg.params["Request-ID"] = requestID

	h.send(msg)
}

// Sends an OK message to the client
func (h *Connection_Handler) sendOkMessage(requestID string) {
	msg := SignalingMessage{
		method: "OK",
		params: make(map[string]string),
		body:   "",
	}

	msg.params["Request-ID"] = requestID

	h.send(msg)
}

// Sends a STANDBY message
func (h *Connection_Handler) sendStandbyMessage(requestID string) {
	msg := SignalingMessage{
		method: "STANDBY",
		params: make(map[string]string),
		body:   "",
	}

	msg.params["Request-ID"] = requestID

	h.send(msg)
}

// Sends an OFFER message to the client
func (h *Connection_Handler) sendOffer(reqId string, sid string, offerJSON string) {
	msg := SignalingMessage{
		method: "OFFER",
		params: make(map[string]string),
		body:   offerJSON,
	}

	msg.params["Request-ID"] = reqId
	msg.params["Stream-ID"] = sid

	h.send(msg)
}

// Sends a CANDIDATE message to the client
func (h *Connection_Handler) sendICECandidate(reqId string, sid string, candidateJSON string) {
	msg := SignalingMessage{
		method: "CANDIDATE",
		params: make(map[string]string),
		body:   candidateJSON,
	}

	msg.params["Request-ID"] = reqId
	msg.params["Stream-ID"] = sid

	h.send(msg)
}

// sendCloseNotification sends a CLOSE signaling message to the client.
func (h *Connection_Handler) sendCloseNotification(reqId string, sid string) {
	msg := SignalingMessage{
		method: "CLOSE",
		params: make(map[string]string),
		body:   "",
	}

	msg.params["Request-ID"] = reqId
	msg.params["Stream-ID"] = sid

	h.send(msg)
}

// sendSourceClose is the release path triggered by the media side: a source's
// WebRTC peer connection closed/failed ("peer source closed") or the source
// was replaced by a newer publisher for the same stream.
//
// It removes the request from the connection request table and frees the
// quota slot exactly once (concurrent or repeated calls are ignored after the
// first removal) and delivers the CLOSE notification to the client.
//
// The WebRTC source shutdown and the node registry deregistration are performed
// by the WRTC_Source caller through its idempotent close/onClose logic, so this
// method never calls back into the source and cannot deadlock.
func (h *Connection_Handler) sendSourceClose(reqId string, sid string) {
	h.statusMutex.Lock()
	requestType, _, _ := h.removeRequestLocked(reqId)
	h.statusMutex.Unlock()

	if requestType == 0 {
		// Already released by a client CLOSE or by the socket disconnect.
		return
	}

	h.sendCloseNotification(reqId, sid)
}

// Logs a message for this connection
func (h *Connection_Handler) log(msg string) {
	LogRequest(h.id, h.ip, msg)
}

// Logs a debug message for this connection
func (h *Connection_Handler) logDebug(msg string) {
	LogDebugSession(h.id, h.ip, msg)
}

// Called when connection is closed to release resources.
//
// Every live request is released through the canonical releaseRequest path,
// which removes it from the connection table and the node registry and
// decrements the quota exactly once. A snapshot of the request ids is taken
// under the lock and each release happens outside it, so concurrent source
// callbacks cannot deadlock against this cleanup.
func (h *Connection_Handler) onClose() {
	h.statusMutex.Lock()
	requestIds := make([]string, 0, len(h.requests))
	for requestId := range h.requests {
		requestIds = append(requestIds, requestId)
	}
	h.statusMutex.Unlock()

	for _, requestId := range requestIds {
		h.releaseRequest(requestId)
	}
}
