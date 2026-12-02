// WebRTC sources management

package main

// Checks if the node has a WebRTC source
// for the specified Stream Id (sid)
func (node *WebRTC_CDN_Node) resolveSource(sid string) bool {
	node.mutexStatus.Lock()
	defer node.mutexStatus.Unlock()

	return node.sources[sid] != nil
}

// Registers a WebRTC source
func (node *WebRTC_CDN_Node) registerSource(source *WRTC_Source) {
	node.mutexStatus.Lock()

	// Replace any previous source for the same stream. The map entry is
	// swapped first; the old object is torn down after releasing the lock.
	oldSource := node.sources[source.sid]
	node.sources[source.sid] = source

	// Remove any relays for that source
	var oldRelay *WRTC_Relay
	if node.relays[source.sid] != nil {
		oldRelay = node.relays[source.sid]
		delete(node.relays, source.sid)
	}

	// Remove all the senders
	var oldSenders map[string]*WRTC_Source_Sender
	if node.senders[source.sid] != nil {
		oldSenders = node.senders[source.sid]
		delete(node.senders, source.sid)
	}

	node.mutexStatus.Unlock()

	// Tear down the replaced objects outside the node lock.
	// close(true, false) notifies the old publisher connection with a CLOSE
	// and releases its request quota, but does not deregister the source:
	// the node map already points to the new source.
	if oldSource != nil && oldSource != source {
		oldSource.close(true, false)
	}

	if oldRelay != nil {
		oldRelay.close()
	}

	for _, sender := range oldSenders {
		sender.close()
	}

	// Announce to other nodes
	node.sendInfoMessage(REDIS_BROADCAST_CHANNEL, source.sid)
}

// Called when a WebRTC source is ready
// This means the tracks can be played
func (node *WebRTC_CDN_Node) onSourceReady(source *WRTC_Source) {
	node.mutexStatus.Lock()

	source.ready = true

	// Snapshot the targets while holding the lock; notify outside it to
	// avoid lock-order cycles with the sink/sender mutexes.
	var sinks []*WRTC_Sink
	if node.sinks[source.sid] != nil {
		for _, sink := range node.sinks[source.sid] {
			sinks = append(sinks, sink)
		}
	}

	var senders []*WRTC_Source_Sender
	if node.senders[source.sid] != nil {
		for _, sender := range node.senders[source.sid] {
			senders = append(senders, sender)
		}
	}

	node.mutexStatus.Unlock()

	// The track pointers are read here while the source's own status mutex
	// is held by the WebRTC OnTrack callback that invoked this method.
	for _, sink := range sinks {
		sink.onTracksReady(source.localTrackVideo, source.localTrackAudio)
	}

	for _, sender := range senders {
		sender.onTracksReady(source.localTrackVideo, source.localTrackAudio)
	}
}

// Called when the WebRTC source closes by itself (by the client, a disconnection, etc)
// Do not call from another status methods
func (node *WebRTC_CDN_Node) onSourceClosed(source *WRTC_Source) {
	node.mutexStatus.Lock()

	// Identity-aware removal: a newer source may already have replaced this
	// one (registerSource swaps the map entry). In that case the replacement
	// flow owns the map and its viewers must not be notified of a track
	// closure from the stale source.
	if node.sources[source.sid] != source {
		node.mutexStatus.Unlock()
		return
	}

	delete(node.sources, source.sid)

	// Close and remove all the senders
	var senders map[string]*WRTC_Source_Sender
	if node.senders[source.sid] != nil {
		senders = node.senders[source.sid]
		delete(node.senders, source.sid)
	}

	// Any sinks waiting, tell them the tracks are closed
	var sinks []*WRTC_Sink
	if node.sinks[source.sid] != nil {
		for _, sink := range node.sinks[source.sid] {
			sinks = append(sinks, sink)
		}
	}

	node.mutexStatus.Unlock()

	for _, sender := range senders {
		sender.close()
	}

	videoTrack, audioTrack := source.tracks()

	for _, sink := range sinks {
		sink.onTracksClosed(videoTrack, audioTrack)
	}
}
