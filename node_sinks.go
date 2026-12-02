// WebRTC sinks management

package main

// Generates an unique ID for each sink
func (node *WebRTC_CDN_Node) getSinkID() uint64 {
	node.mutexSinkCount.Lock()
	defer node.mutexSinkCount.Unlock()

	node.sinkCount++

	return node.sinkCount
}

// Registers a sink
func (node *WebRTC_CDN_Node) registerSink(sink *WRTC_Sink) {
	node.mutexStatus.Lock()

	if node.sinks[sink.sid] == nil {
		node.sinks[sink.sid] = make(map[uint64]*WRTC_Sink)
	}

	node.sinks[sink.sid][sink.sinkId] = sink

	// Determine whether tracks are already available. The object pointers are
	// write-once and the ready flags are published under mutexStatus, so the
	// snapshot is safe to use after releasing the lock.
	var readySource *WRTC_Source
	var readyRelay *WRTC_Relay

	if source := node.sources[sink.sid]; source != nil && source.ready {
		readySource = source
	} else if relay := node.relays[sink.sid]; relay != nil && relay.ready {
		readyRelay = relay
	}

	node.mutexStatus.Unlock()

	// Notify the sink outside the node status lock to avoid lock-order
	// cycles with the sink's own mutex and close path.
	if readySource != nil {
		sink.onTracksReady(readySource.localTrackVideo, readySource.localTrackAudio)
		return
	}

	if readyRelay != nil {
		sink.onTracksReady(readyRelay.localTrackVideo, readyRelay.localTrackAudio)
		return
	}

	// Can't find any source, maybe other node has it?
	// Announce to other nodes to create the relay
	node.sendResolveMessage(sink.sid)
}

// Removes a sink.
//
// The removal is identity-aware and idempotent: removing a sink that is not
// registered anymore is a no-op. When the last viewer of a stream leaves, the
// stream group and its relay are removed together; if other viewers remain,
// the relay is left running.
//
// The relay is closed outside the node status lock, because relay close takes
// the relay mutex and may interact with relay state callbacks.
func (node *WebRTC_CDN_Node) removeSink(sink *WRTC_Sink) {
	node.mutexStatus.Lock()

	group := node.sinks[sink.sid]
	if group == nil || group[sink.sinkId] == nil {
		node.mutexStatus.Unlock()
		return
	}

	delete(group, sink.sinkId)

	var relayToClose *WRTC_Relay

	if len(group) == 0 {
		// Last viewer left: remove the stream group and the relay.
		delete(node.sinks, sink.sid)

		if relay := node.relays[sink.sid]; relay != nil {
			relayToClose = relay
			delete(node.relays, sink.sid)
		}
	}

	node.mutexStatus.Unlock()

	if relayToClose != nil {
		relayToClose.close()
	}
}
