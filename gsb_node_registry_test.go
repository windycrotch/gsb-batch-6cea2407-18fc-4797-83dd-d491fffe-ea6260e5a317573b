// Tests for the node-level viewer registry grouped by stream id and for
// relay lifecycle: the last viewer leaving removes the group and the relay;
// remaining viewers keep the relay alive; concurrent active-close and
// disconnect reclaim converge to the serial-close state.

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// gsbAddRelay installs a relay for sid directly into the node registry.
// The relay has no PeerConnection, so close() is a pure state/registry op.
func gsbAddRelay(t *testing.T, node *WebRTC_CDN_Node, sid, remoteID string) *WRTC_Relay {
	t.Helper()

	relay := &WRTC_Relay{
		sid:      sid,
		remoteId: remoteID,
		node:     node,
	}
	relay.init()

	node.mutexStatus.Lock()
	node.relays[sid] = relay
	node.mutexStatus.Unlock()

	return relay
}

// TestGSB_ViewerGroupKeepsRelayUntilLastLeaves verifies the grouped viewer
// registry and the relay cleanup rule.
func TestGSB_ViewerGroupKeepsRelayUntilLastLeaves(t *testing.T) {
	node := gsbNewTestNode(t, 10)

	hA, wsA := gsbNewTestHandler(t, node, 31)
	hB, wsB := gsbNewTestHandler(t, node, 32)

	// Two viewers on the same stream, from two different sockets.
	hA.receivePlayMessage(gsbPlayMsg("pA", "live"))
	wsA.gsbWaitForFrame(t, time.Second, gsbOKPredicate("pA"))

	hB.receivePlayMessage(gsbPlayMsg("pB", "live"))
	wsB.gsbWaitForFrame(t, time.Second, gsbOKPredicate("pB"))

	node.mutexStatus.Lock()
	group := node.sinks["live"]
	groupSize := len(group)
	node.mutexStatus.Unlock()

	if groupSize != 2 {
		t.Fatalf("gsb: expected viewer group of size 2, got %d", groupSize)
	}

	relay := gsbAddRelay(t, node, "live", "remote-node")

	// First viewer leaves: the group must shrink but survive, and the relay
	// must NOT be closed or removed.
	hA.receiveCloseMessage(gsbCloseMsg("pA"))

	gsbWaitForCondition(t, time.Second, func() bool {
		return hA.requestCountSnapshot() == 0
	}, "viewer A quota released")

	node.mutexStatus.Lock()
	group = node.sinks["live"]
	_, relayPresent := node.relays["live"]
	node.mutexStatus.Unlock()

	if group == nil || len(group) != 1 {
		t.Fatalf("gsb: viewer group should remain with one viewer, got %v", group)
	}

	if !relayPresent {
		t.Fatalf("gsb: relay must not be removed while other viewers remain")
	}

	if relay.isClosed() {
		t.Fatalf("gsb: relay must not be closed while other viewers remain")
	}

	// The remaining viewer is B. Closing it removes the group and the relay.
	hB.receiveCloseMessage(gsbCloseMsg("pB"))

	gsbWaitForCondition(t, time.Second, func() bool {
		return hB.requestCountSnapshot() == 0
	}, "viewer B quota released")

	node.mutexStatus.Lock()
	_, groupPresent := node.sinks["live"]
	_, relayPresent = node.relays["live"]
	node.mutexStatus.Unlock()

	if groupPresent {
		t.Fatalf("gsb: stream viewer group was not removed after last viewer left")
	}

	if relayPresent {
		t.Fatalf("gsb: relay was not removed when the last viewer left")
	}

	if !relay.isClosed() {
		t.Fatalf("gsb: relay was not closed when the last viewer left")
	}

	gsbAssertNodeEmpty(t, node)
}

// TestGSB_ViewerCloseConcurrencyMatchesSerial runs active CLOSE, socket
// disconnect reclaim and relay-close events concurrently for one stream with
// many viewers. The final registry state must be exactly the state produced by
// a serial close of all viewers and the relay.
func TestGSB_ViewerCloseConcurrencyMatchesSerial(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		t.Run(fmt.Sprintf("iter-%d", iter), func(t *testing.T) {
			node := gsbNewTestNode(t, 50)
			h, _ := gsbNewTestHandler(t, node, uint64(2000+iter))

			const viewers = 8
			const sid = "shared-live"

			for i := 0; i < viewers; i++ {
				id := fmt.Sprintf("p-%d", i)
				h.receivePlayMessage(gsbPlayMsg(id, sid))
			}

			gsbAssertQuota(t, h, viewers)

			node.mutexStatus.Lock()
			if len(node.sinks[sid]) != viewers {
				node.mutexStatus.Unlock()
				t.Fatalf("gsb: expected %d viewers in group", viewers)
			}
			node.mutexStatus.Unlock()

			relay := gsbAddRelay(t, node, sid, "remote-node")

			var wg sync.WaitGroup

			// Active per-request CLOSE from the signaling read loop.
			for i := 0; i < viewers; i++ {
				id := fmt.Sprintf("p-%d", i)
				wg.Add(1)
				go func(requestID string) {
					defer wg.Done()
					h.receiveCloseMessage(gsbCloseMsg(requestID))
				}(id)
			}

			// Whole websocket disconnect reclaim racing with the closes.
			wg.Add(1)
			go func() {
				defer wg.Done()
				h.onClose()
			}()

			// Relay disappearing at the same time (remote source gone).
			wg.Add(1)
			go func() {
				defer wg.Done()
				relay.onClose()
			}()

			wg.Wait()

			// Serial-equivalent final state.
			gsbAssertQuota(t, h, 0)
			gsbAssertHandlerTablesEmpty(t, h)

			node.mutexStatus.Lock()
			group := node.sinks[sid]
			relayEntry := node.relays[sid]
			sourceCount := len(node.sources)
			node.mutexStatus.Unlock()

			if group != nil {
				t.Fatalf("gsb: viewer group leaked after concurrent cleanup: %d sinks", len(group))
			}
			if relayEntry != nil {
				t.Fatalf("gsb: relay leaked after concurrent cleanup")
			}
			if sourceCount != 0 {
				t.Fatalf("gsb: unexpected sources in registry")
			}
			if !relay.isClosed() {
				t.Fatalf("gsb: relay not closed after concurrent cleanup")
			}
		})
	}
}

// TestGSB_RemoveSinkIdempotent verifies that removing the same sink twice
// (e.g. CLOSE plus disconnect teardown) is a no-op after the first removal
// and never closes a relay that belongs to a still-populated group.
func TestGSB_RemoveSinkIdempotent(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	h, _ := gsbNewTestHandler(t, node, 41)

	h.receivePlayMessage(gsbPlayMsg("solo", "solo-stream"))
	gsbAssertQuota(t, h, 1)

	h.statusMutex.Lock()
	sink := h.sinks["solo"]
	h.statusMutex.Unlock()

	relay := gsbAddRelay(t, node, "solo-stream", "remote")

	// First removal through the sink close path (client CLOSE -> release).
	h.receiveCloseMessage(gsbCloseMsg("solo"))
	gsbWaitForCondition(t, time.Second, func() bool {
		return h.requestCountSnapshot() == 0
	}, "solo released")

	// Repeated direct close / removal must not panic or double-clean.
	sink.close()
	node.removeSink(sink)
	node.removeSink(sink)

	if !relay.isClosed() {
		t.Fatalf("gsb: relay should have been closed with the last viewer")
	}

	node.mutexStatus.Lock()
	_, groupPresent := node.sinks["solo-stream"]
	_, relayPresent := node.relays["solo-stream"]
	node.mutexStatus.Unlock()

	if groupPresent || relayPresent {
		t.Fatalf("gsb: group/relay should be gone after the last viewer left")
	}
}

// TestGSB_RealWebsocketLoopback wires the real gorilla websocket server
// through httptest and a real client to prove the wsConn abstraction stays
// compatible with *websocket.Conn and that disconnect removes the connection
// from the node table. It uses only loopback networking.
func TestGSB_RealWebsocketLoopback(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	node.upgrader = &websocket.Upgrader{
		CheckOrigin: func(_ *http.Request) bool { return true },
	}

	server := httptest.NewServer(node)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("gsb: dial loopback websocket: %v", err)
	}

	// A heartbeat is a valid text message the handler understands.
	if err := conn.WriteMessage(websocket.TextMessage, []byte("HEARTBEAT\n")); err != nil {
		t.Fatalf("gsb: write heartbeat: %v", err)
	}

	// Closing the client must make the server read loop exit and run cleanup.
	if err := conn.Close(); err != nil {
		t.Fatalf("gsb: close client websocket: %v", err)
	}

	gsbWaitForCondition(t, 5*time.Second, func() bool {
		node.mutexConnections.Lock()
		defer node.mutexConnections.Unlock()
		return len(node.connections) == 0
	}, "server removed the connection after client disconnect")
}
