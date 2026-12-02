// Tests for per-connection request quota, request-id uniqueness and the
// three release paths (client CLOSE, source-close CLOSE notification and
// websocket disconnect). All tests use the in-memory fake websocket and the
// real node registry state; no Redis or media services are required.

package main

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestGSB_QuotaHardLimit verifies that at most MAX_REQUESTS_PER_SOCKET live
// requests exist: the (limit+1)-th request gets LIMIT_REQUESTS and creates no
// registry object, and releasing one slot lets a new request succeed
// immediately. Boundary limits 1 and 3 are exercised.
func TestGSB_QuotaHardLimit(t *testing.T) {
	for _, limit := range []uint32{1, 3} {
		t.Run(fmt.Sprintf("limit-%d", limit), func(t *testing.T) {
			node := gsbNewTestNode(t, limit)
			h, ws := gsbNewTestHandler(t, node, 1)

			// Fill the socket up to the hard limit.
			for i := uint32(0); i < limit; i++ {
				id := fmt.Sprintf("pub-%d", i)
				sid := fmt.Sprintf("stream-%d", i)

				h.receivePublishMessage(gsbPublishMsg(id, sid, "DUAL"))
				ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate(id))
			}

			gsbAssertQuota(t, h, limit)

			// One more request must be rejected with LIMIT_REQUESTS.
			h.receivePublishMessage(gsbPublishMsg("overflow", "overflow-stream", "DUAL"))
			ws.gsbWaitForFrame(t, time.Second, gsbErrorPredicate("LIMIT_REQUESTS", "overflow"))

			// The rejected request must not exist in the connection tables.
			h.statusMutex.Lock()
			_, requestPresent := h.requests["overflow"]
			sourcePresent := h.sources["overflow"] != nil
			h.statusMutex.Unlock()

			if requestPresent || sourcePresent {
				t.Fatalf("gsb: rejected request leaked into connection tables")
			}

			// And no source object in the node registry.
			node.mutexStatus.Lock()
			nodeSourcePresent := node.sources["overflow-stream"] != nil
			node.mutexStatus.Unlock()

			if nodeSourcePresent {
				t.Fatalf("gsb: rejected request created a node source")
			}

			gsbAssertQuota(t, h, limit)

			// Release one request through the client CLOSE path.
			h.receiveCloseMessage(gsbCloseMsg("pub-0"))
			gsbWaitForCondition(t, time.Second, func() bool {
				return h.requestCountSnapshot() == limit-1
			}, "quota decremented after CLOSE")

			// The freed slot must allow the previously rejected request id
			// to be accepted immediately.
			h.receivePublishMessage(gsbPublishMsg("overflow", "overflow-stream", "DUAL"))
			ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("overflow"))
			gsbAssertQuota(t, h, limit)

			// The socket is full again: a PLAY request must also be rejected
			// and must not create a viewer registry group.
			h.receivePlayMessage(gsbPlayMsg("overflow-play", "overflow-play-stream"))
			ws.gsbWaitForFrame(t, time.Second, gsbErrorPredicate("LIMIT_REQUESTS", "overflow-play"))

			node.mutexStatus.Lock()
			nodeSinkPresent := node.sinks["overflow-play-stream"] != nil
			h.statusMutex.Lock()
			playPresent := h.requests["overflow-play"] != 0
			h.statusMutex.Unlock()
			node.mutexStatus.Unlock()

			if nodeSinkPresent || playPresent {
				t.Fatalf("gsb: rejected PLAY leaked into tables/registry")
			}

			gsbAssertQuota(t, h, limit)
		})
	}
}

// TestGSB_RequestIDUniqueness verifies that reusing a request-id inside a
// connection reports PROTOCOL_ERROR and leaves the existing request untouched.
// After the original request is released, the id may be reused.
func TestGSB_RequestIDUniqueness(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	h, ws := gsbNewTestHandler(t, node, 2)

	h.receivePublishMessage(gsbPublishMsg("dup", "stream-A", "VIDEO"))
	ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("dup"))

	// Reuse the same id for a PLAY on a different stream.
	h.receivePlayMessage(gsbPlayMsg("dup", "stream-B"))
	ws.gsbWaitForFrame(t, time.Second, gsbErrorPredicate("PROTOCOL_ERROR", "dup"))

	// The existing PUBLISH request must be unchanged.
	h.statusMutex.Lock()
	kind := h.requests["dup"]
	existingSource := h.sources["dup"]
	h.statusMutex.Unlock()

	if kind != REQUEST_TYPE_PUBLISH {
		t.Fatalf("gsb: existing request kind changed: got %d want %d", kind, REQUEST_TYPE_PUBLISH)
	}
	if existingSource == nil || existingSource.sid != "stream-A" {
		t.Fatalf("gsb: existing source was altered: %+v", existingSource)
	}

	node.mutexStatus.Lock()
	sourceA := node.sources["stream-A"]
	sinkB := node.sinks["stream-B"]
	node.mutexStatus.Unlock()

	if sourceA == nil {
		t.Fatalf("gsb: original source missing from node registry")
	}
	if sinkB != nil {
		t.Fatalf("gsb: duplicate PLAY created a viewer group")
	}

	gsbAssertQuota(t, h, 1)

	// Reuse again with another PUBLISH.
	h.receivePublishMessage(gsbPublishMsg("dup", "stream-C", "AUDIO"))
	ws.gsbWaitForFrame(t, time.Second, gsbErrorPredicate("PROTOCOL_ERROR", "dup"))
	gsbAssertQuota(t, h, 1)

	// Release the original request; the id is free again.
	h.receiveCloseMessage(gsbCloseMsg("dup"))
	gsbWaitForCondition(t, time.Second, func() bool {
		return h.requestCountSnapshot() == 0
	}, "quota zero after CLOSE")

	h.receivePublishMessage(gsbPublishMsg("dup", "stream-D", "DUAL"))
	ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("dup"))
	gsbAssertQuota(t, h, 1)

	node.mutexStatus.Lock()
	newSource := node.sources["stream-D"]
	oldSource := node.sources["stream-A"]
	node.mutexStatus.Unlock()

	if newSource == nil {
		t.Fatalf("gsb: reused id did not register the new source")
	}
	if oldSource != nil {
		t.Fatalf("gsb: released source still in node registry")
	}
}

// TestGSB_ClientCloseReleasesOnceAndStaleMessagesIgnored covers the client
// CLOSE release path for both PUBLISH and PLAY, duplicate releases and
// ANSWER/CANDIDATE arriving after release.
func TestGSB_ClientCloseReleasesOnceAndStaleMessagesIgnored(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	h, ws := gsbNewTestHandler(t, node, 3)

	h.receivePublishMessage(gsbPublishMsg("pub1", "pub-stream", "DUAL"))
	ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("pub1"))

	h.receivePlayMessage(gsbPlayMsg("ply1", "play-stream"))
	ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("ply1"))
	ws.gsbWaitForFrame(t, time.Second, func(m SignalingMessage) bool {
		return m.method == "STANDBY" && m.params["request-id"] == "ply1"
	})

	gsbAssertQuota(t, h, 2)

	// Client actively closes both requests.
	h.receiveCloseMessage(gsbCloseMsg("pub1"))
	h.receiveCloseMessage(gsbCloseMsg("ply1"))

	gsbWaitForCondition(t, time.Second, func() bool {
		return h.requestCountSnapshot() == 0
	}, "quota zero after closing both requests")

	gsbAssertHandlerTablesEmpty(t, h)
	gsbAssertNodeEmpty(t, node)

	// Client-initiated CLOSE must not produce a server CLOSE notification.
	if got := ws.gsbCountMethod("CLOSE"); got != 0 {
		t.Fatalf("gsb: expected no CLOSE frames for client-initiated closes, got %d: %v", got, gsbLogFrames(ws))
	}

	// Repeated releases must be ignored and must not decrement twice.
	h.receiveCloseMessage(gsbCloseMsg("pub1"))
	h.receiveCloseMessage(gsbCloseMsg("ply1"))
	h.receiveCloseMessage(gsbCloseMsg("never-existed"))

	// Stale ANSWER/CANDIDATE for released or unknown requests must be ignored
	// without panic and without quota changes.
	h.receiveAnswerMessage(gsbAnswerMsg("pub1", `{"type":"answer","sdp":""}`))
	h.receiveCandidateMessage(gsbCandidateMsg("pub1", `{"candidate":""}`))
	h.receiveAnswerMessage(gsbAnswerMsg("ply1", `{"type":"answer","sdp":""}`))
	h.receiveCandidateMessage(gsbCandidateMsg("ply1", `{"candidate":""}`))
	h.receiveAnswerMessage(gsbAnswerMsg("ghost", "not-json"))
	h.receiveCandidateMessage(gsbCandidateMsg("ghost", "not-json"))

	gsbAssertQuota(t, h, 0)
	gsbAssertHandlerTablesEmpty(t, h)

	// The quota is fully available again.
	h.receivePublishMessage(gsbPublishMsg("after", "after-stream", "DUAL"))
	ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("after"))
	gsbAssertQuota(t, h, 1)
}

// TestGSB_SourceCloseNotificationPath covers the release triggered by the
// source side (peer WebRTC closing): the handler receives a CLOSE
// notification, the request leaves both tables and the node registry, quota is
// decremented once, and duplicate/stale events are ignored.
func TestGSB_SourceCloseNotificationPath(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	h, ws := gsbNewTestHandler(t, node, 4)

	h.receivePublishMessage(gsbPublishMsg("src1", "live-source", "DUAL"))
	ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("src1"))

	h.statusMutex.Lock()
	source := h.sources["src1"]
	h.statusMutex.Unlock()

	if source == nil {
		t.Fatalf("gsb: source not registered in handler table")
	}

	node.mutexStatus.Lock()
	if node.sources["live-source"] != source {
		node.mutexStatus.Unlock()
		t.Fatalf("gsb: source not registered in node registry")
	}
	node.mutexStatus.Unlock()

	// Simulate the WebRTC connection state callback reporting closed.
	source.onClose()

	ws.gsbWaitForFrame(t, time.Second, gsbClosePredicate("src1", "live-source"))

	gsbWaitForCondition(t, time.Second, func() bool {
		return h.requestCountSnapshot() == 0
	}, "quota zero after source close notification")

	gsbAssertHandlerTablesEmpty(t, h)

	node.mutexStatus.Lock()
	sourceGone := node.sources["live-source"] == nil
	node.mutexStatus.Unlock()

	if !sourceGone {
		t.Fatalf("gsb: source still in node registry after close notification")
	}

	if got := ws.gsbCountMethod("CLOSE"); got != 1 {
		t.Fatalf("gsb: expected exactly one CLOSE notification, got %d: %v", got, gsbLogFrames(ws))
	}

	// Duplicate source-close events (e.g. a late state callback plus an
	// explicit close) must not send another notification or change quota.
	source.onClose()
	source.close(true, true)

	if got := ws.gsbCountMethod("CLOSE"); got != 1 {
		t.Fatalf("gsb: duplicate release produced extra CLOSE frames: %d (%v)", got, gsbLogFrames(ws))
	}

	gsbAssertQuota(t, h, 0)
	gsbAssertNodeEmpty(t, node)

	// ANSWER/CANDIDATE after the release are ignored.
	h.receiveAnswerMessage(gsbAnswerMsg("src1", `{}`))
	h.receiveCandidateMessage(gsbCandidateMsg("src1", `{}`))
	gsbAssertQuota(t, h, 0)

	// A new request can use the freed quota immediately.
	h.receivePlayMessage(gsbPlayMsg("new-viewer", "other-stream"))
	ws.gsbWaitForFrame(t, time.Second, gsbOKPredicate("new-viewer"))
	gsbAssertQuota(t, h, 1)
}

// TestGSB_SourceReplacementNotifiesOldConnection verifies that when a new
// publisher takes over a stream id, the old source's connection receives the
// CLOSE notification and its quota/table are released, while the new source
// stays registered. This exercises the cross-connection lock ordering.
func TestGSB_SourceReplacementNotifiesOldConnection(t *testing.T) {
	node := gsbNewTestNode(t, 10)

	hOld, wsOld := gsbNewTestHandler(t, node, 11)
	hNew, wsNew := gsbNewTestHandler(t, node, 12)

	hOld.receivePublishMessage(gsbPublishMsg("old-req", "same-stream", "DUAL"))
	wsOld.gsbWaitForFrame(t, time.Second, gsbOKPredicate("old-req"))

	hOld.statusMutex.Lock()
	oldSource := hOld.sources["old-req"]
	hOld.statusMutex.Unlock()

	// New publisher for the same stream replaces the old source.
	hNew.receivePublishMessage(gsbPublishMsg("new-req", "same-stream", "DUAL"))
	wsNew.gsbWaitForFrame(t, time.Second, gsbOKPredicate("new-req"))

	// The old connection must get the CLOSE notification for its request.
	wsOld.gsbWaitForFrame(t, time.Second, gsbClosePredicate("old-req", "same-stream"))

	gsbWaitForCondition(t, time.Second, func() bool {
		return hOld.requestCountSnapshot() == 0
	}, "old connection quota released after replacement")

	gsbAssertHandlerTablesEmpty(t, hOld)
	gsbAssertQuota(t, hNew, 1)

	hNew.statusMutex.Lock()
	newSource := hNew.sources["new-req"]
	hNew.statusMutex.Unlock()

	node.mutexStatus.Lock()
	current := node.sources["same-stream"]
	node.mutexStatus.Unlock()

	if current != newSource {
		t.Fatalf("gsb: node registry should point at the new source")
	}
	if current == oldSource {
		t.Fatalf("gsb: node registry still points at the replaced source")
	}

	// Late callbacks / repeated closes on the old source must not remove the
	// new source from the registry or crash.
	oldSource.onClose()
	oldSource.close(true, false)
	hOld.receiveCloseMessage(gsbCloseMsg("old-req"))

	node.mutexStatus.Lock()
	currentAfter := node.sources["same-stream"]
	node.mutexStatus.Unlock()

	if currentAfter != newSource {
		t.Fatalf("gsb: stale old-source release changed the current registry source")
	}

	gsbAssertQuota(t, hOld, 0)
	gsbAssertQuota(t, hNew, 1)
}

// TestGSB_RunLoopFakeWebsocket drives the real Connection_Handler.run read
// loop with the fake websocket: a PUBLISH, its CLOSE and a subsequent new
// PUBLISH are processed over the connection, and a simulated socket drop
// reclaims every request and removes the connection from the node table.
func TestGSB_RunLoopFakeWebsocket(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	h, ws := gsbNewTestHandler(t, node, 21)
	gsbRegisterInNode(node, h)

	go h.run()

	// First request over the live read loop.
	ws.gsbQueue(gsbPublishMsg("r1", "s1", "DUAL"))
	ws.gsbWaitForFrame(t, 2*time.Second, gsbOKPredicate("r1"))
	gsbWaitForCondition(t, 2*time.Second, func() bool {
		return h.requestCountSnapshot() == 1
	}, "r1 counted")

	// Client CLOSE over the same connection.
	ws.gsbQueue(gsbCloseMsg("r1"))
	gsbWaitForCondition(t, 2*time.Second, func() bool {
		return h.requestCountSnapshot() == 0
	}, "r1 released via read loop CLOSE")
	gsbAssertNodeEmpty(t, node)

	// A new request on the same connection after release works.
	ws.gsbQueue(gsbPlayMsg("p2", "s2"))
	ws.gsbWaitForFrame(t, 2*time.Second, gsbOKPredicate("p2"))
	ws.gsbWaitForFrame(t, 2*time.Second, func(m SignalingMessage) bool {
		return m.method == "STANDBY" && m.params["request-id"] == "p2"
	})
	gsbAssertQuota(t, h, 1)

	// Simulate the whole websocket disconnecting.
	ws.gsbDisconnect()

	gsbWaitForCondition(t, 2*time.Second, func() bool {
		return h.requestCountSnapshot() == 0
	}, "quota reclaimed on websocket disconnect")

	gsbWaitForCondition(t, 2*time.Second, func() bool {
		node.mutexConnections.Lock()
		_, present := node.connections[h.id]
		node.mutexConnections.Unlock()
		return !present
	}, "connection removed from node after disconnect")

	gsbAssertHandlerTablesEmpty(t, h)
	gsbAssertNodeEmpty(t, node)
}

// TestGSB_ConcurrentReleaseRace hammers the release paths for many requests
// at once (client CLOSE, source close callback, sink close and the whole
// socket onClose). The final state must match a serial single close: zero
// quota, empty tables and empty node registries, and the full quota must be
// usable afterwards. Run under `go test -race` for lock verification.
func TestGSB_ConcurrentReleaseRace(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		t.Run(fmt.Sprintf("iter-%d", iter), func(t *testing.T) {
			node := gsbNewTestNode(t, 100)
			h, _ := gsbNewTestHandler(t, node, uint64(1000+iter))

			const n = 16

			type capturedRequest struct {
				id      string
				source  *WRTC_Source
				sink    *WRTC_Sink
				publish bool
			}

			requests := make([]capturedRequest, 0, n)

			for i := 0; i < n; i++ {
				id := fmt.Sprintf("r-%d", i)
				sid := fmt.Sprintf("stream-%d", i) // distinct streams -> no replacement during setup

				if i%2 == 0 {
					h.receivePublishMessage(gsbPublishMsg(id, sid, "DUAL"))

					h.statusMutex.Lock()
					src := h.sources[id]
					h.statusMutex.Unlock()

					requests = append(requests, capturedRequest{id: id, source: src, publish: true})
				} else {
					h.receivePlayMessage(gsbPlayMsg(id, sid))

					h.statusMutex.Lock()
					snk := h.sinks[id]
					h.statusMutex.Unlock()

					requests = append(requests, capturedRequest{id: id, sink: snk, publish: false})
				}
			}

			gsbAssertQuota(t, h, n)

			var wg sync.WaitGroup

			// Path 1: client-initiated CLOSE for every request.
			for _, req := range requests {
				wg.Add(1)
				go func(r capturedRequest) {
					defer wg.Done()
					h.receiveCloseMessage(gsbCloseMsg(r.id))
				}(req)
			}

			// Path 2: source-side CLOSE notification for publishers.
			for _, req := range requests {
				if req.publish && req.source != nil {
					wg.Add(1)
					go func(src *WRTC_Source) {
						defer wg.Done()
						src.onClose()
					}(req.source)
				}
			}

			// Path 3: direct sink close (as triggered by registry cleanup).
			for _, req := range requests {
				if !req.publish && req.sink != nil {
					wg.Add(1)
					go func(snk *WRTC_Sink) {
						defer wg.Done()
						snk.close()
					}(req.sink)
				}
			}

			// Path 4: whole-socket disconnect reclaim concurrently.
			wg.Add(1)
			go func() {
				defer wg.Done()
				h.onClose()
			}()

			wg.Wait()

			// Final state must be identical to a serial close of everything.
			gsbAssertQuota(t, h, 0)
			gsbAssertHandlerTablesEmpty(t, h)
			gsbAssertNodeEmpty(t, node)

			// No quota slot may have leaked (including uint32 underflow):
			// n fresh requests must all be accepted.
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("new-%d", i)
				h.receivePlayMessage(gsbPlayMsg(id, fmt.Sprintf("new-stream-%d", i)))
			}

			gsbAssertQuota(t, h, n)

			node.mutexStatus.Lock()
			groupCount := len(node.sinks)
			node.mutexStatus.Unlock()

			if groupCount != n {
				t.Fatalf("gsb: expected %d viewer groups after re-apply, got %d", n, groupCount)
			}
		})
	}
}
