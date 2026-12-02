// Hermetic checks that media startup on already-released objects is a no-op.
// These call the startup methods directly on closed objects; the closed guard
// returns before any PeerConnection / UDP socket is created, so the tests
// stay free of real media.

package main

import (
	"testing"
)

// TestGSB_ClosedSourceDoesNotStartRun verifies that WRTC_Source.run() on a
// closed source (e.g. CLOSE raced with the startup goroutine) never creates a
// PeerConnection or sends an OFFER for a released request.
func TestGSB_ClosedSourceDoesNotStartRun(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	h, _ := gsbNewTestHandler(t, node, 51)

	source := &WRTC_Source{
		requestId:  "late-src",
		sid:        "late-stream",
		node:       node,
		connection: h,
		hasAudio:   true,
		hasVideo:   true,
	}
	source.init()

	// Release the source before its run() goroutine gets going.
	source.close(false, false)

	// Must return immediately without creating a peer connection.
	source.run()

	source.statusMutex.Lock()
	pc := source.peerConnection
	closed := source.closed
	source.statusMutex.Unlock()

	if !closed {
		t.Fatalf("gsb: source should remain closed")
	}
	if pc != nil {
		t.Fatalf("gsb: run() on a closed source created a PeerConnection")
	}
}

// TestGSB_ClosedSinkDoesNotStartRun verifies a closed sink never starts its
// peer connection pipeline when tracks become ready late.
func TestGSB_ClosedSinkDoesNotStartRun(t *testing.T) {
	node := gsbNewTestNode(t, 10)
	h, _ := gsbNewTestHandler(t, node, 52)

	sink := &WRTC_Sink{
		sinkId:     999,
		requestId:  "late-sink",
		sid:        "late-stream",
		node:       node,
		connection: h,
		hasAudio:   true,
		hasVideo:   true,
	}
	sink.init()

	// close() also removes the sink from the node registry.
	sink.close()

	// A late tracks-ready notification / reconnect-style startup must not
	// create a PeerConnection.
	sink.onTracksReady(nil, nil)
	sink.runAfterTracksReady()

	sink.statusMutex.Lock()
	pc := sink.peerConnection
	closed := sink.closed
	sink.statusMutex.Unlock()

	if !closed {
		t.Fatalf("gsb: sink should remain closed")
	}
	if pc != nil {
		t.Fatalf("gsb: media startup on a closed sink created a PeerConnection")
	}
}

// TestGSB_ClosedRelayIgnoresOffer verifies a relay closed by the last viewer
// does not process a late OFFER into a new PeerConnection.
func TestGSB_ClosedRelayIgnoresOffer(t *testing.T) {
	node := gsbNewTestNode(t, 10)

	relay := &WRTC_Relay{
		sid:      "late-relay",
		remoteId: "remote-node",
		node:     node,
		hasAudio: true,
		hasVideo: true,
	}
	relay.init()
	relay.close()

	// onOffer would normally parse SDP and create a PeerConnection; the
	// closed guard must stop it first.
	relay.onOffer("not-valid-sdp", true, true)

	relay.statusMutex.Lock()
	pc := relay.peerConnection
	closed := relay.closed
	relay.statusMutex.Unlock()

	if !closed {
		t.Fatalf("gsb: relay should remain closed")
	}
	if pc != nil {
		t.Fatalf("gsb: onOffer on a closed relay created a PeerConnection")
	}
}
