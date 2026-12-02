// Controls the logic of WebRTC senders and relays
// Functionality of inter-node interaction

package main

// Called when a CONNECT message is received
// If the node has a WebRTC source for the specified Stream ID,
// it will create a sender for the node that requested the connection
func (node *WebRTC_CDN_Node) receiveConnectMessage(from string, sid string) {
	node.mutexStatus.Lock()

	source := node.sources[sid]

	if source == nil {
		node.mutexStatus.Unlock()
		return // Ignore, no source available
	}

	var oldSender *WRTC_Source_Sender
	if node.senders[sid] != nil && node.senders[sid][from] != nil {
		// Close previous sender
		oldSender = node.senders[sid][from]
	}

	// Create a sender
	sender := WRTC_Source_Sender{
		sid:      sid,
		remoteId: from,
		node:     node,
	}

	sender.init()

	if node.senders[sid] == nil {
		node.senders[sid] = make(map[string]*WRTC_Source_Sender)
	}

	node.senders[sid][from] = &sender

	// Capture whether the source tracks are already available.
	sourceReady := source.ready

	node.mutexStatus.Unlock()

	// Tear down the previous sender outside the node lock.
	if oldSender != nil {
		oldSender.close()
	}

	if sourceReady {
		// Tracks already available
		sender.onTracksReady(source.localTrackVideo, source.localTrackAudio)
	}
}

// Called when a sender is closed (disconnection)
func (node *WebRTC_CDN_Node) onSenderClosed(sender *WRTC_Source_Sender) {
	node.mutexStatus.Lock()
	defer node.mutexStatus.Unlock()

	if node.senders[sender.sid] != nil && node.senders[sender.sid][sender.remoteId] != nil {
		delete(node.senders[sender.sid], sender.remoteId)

		if len(node.senders[sender.sid]) == 0 {
			delete(node.senders, sender.sid)
		}
	}
}

// Called when an ANSWER message is received
// This message is managed by the sender
func (node *WebRTC_CDN_Node) receiveAnswerMessage(from string, sid string, sdp string) {
	node.mutexStatus.Lock()

	var sender *WRTC_Source_Sender
	if node.senders[sid] != nil {
		sender = node.senders[sid][from]
	}

	node.mutexStatus.Unlock()

	if sender != nil {
		sender.onAnswer(sdp)
	}
}

// Called when a CANDIDATE message is received
// It may be forwarded to a sender or a relay
func (node *WebRTC_CDN_Node) receiveCandidateMessage(from string, sid string, candidate string) {
	node.mutexStatus.Lock()

	// Check senders
	var sender *WRTC_Source_Sender
	if node.senders[sid] != nil {
		sender = node.senders[sid][from]
	}

	// Check relays
	relay := node.relays[sid]

	node.mutexStatus.Unlock()

	if sender != nil {
		sender.onICECandidate(candidate)
	}

	if relay != nil {
		relay.onICECandidate(candidate)
	}
}

// Called when an INFO message is received
func (node *WebRTC_CDN_Node) receiveInfoMessage(from string, sid string) {
	node.mutexStatus.Lock()

	// If we receive an INFO message from another node
	// and we have an existing connection for that stream,
	// we must close it to prevent duplicates
	var oldSource *WRTC_Source
	if node.sources[sid] != nil {
		oldSource = node.sources[sid]
		delete(node.sources, sid)
	}

	// If we have any pending sinks for that stream,
	// we create a relay for that source
	createRelay := node.sinks[sid] != nil && len(node.sinks[sid]) > 0

	var oldRelay *WRTC_Relay
	var relay *WRTC_Relay

	if createRelay {
		// Close old relay
		if node.relays[sid] != nil {
			oldRelay = node.relays[sid]
			delete(node.relays, sid)
		}

		// Create new relay
		relay = &WRTC_Relay{
			sid:      sid,
			remoteId: from,
			node:     node,
		}

		relay.init()

		node.relays[sid] = relay
	}

	node.mutexStatus.Unlock()

	// Tear down replaced objects and send inter-node messages outside
	// the node status lock.
	if oldSource != nil {
		// notifyConnection=true sends a CLOSE to the old publisher;
		// deregister=false because we already removed the map entry above.
		oldSource.close(true, false)
	}

	if oldRelay != nil {
		oldRelay.close()
	}

	if relay != nil {
		// Send a connect message
		node.sendConnectMessage(from, sid)
	}
}

// Called when an OFFER message is received
// This message is managed by the relay
func (node *WebRTC_CDN_Node) receiveOfferMessage(sid string, data string, hasVideo bool, hasAudio bool) {
	node.mutexStatus.Lock()

	relay := node.relays[sid]

	node.mutexStatus.Unlock()

	if relay != nil {
		go relay.onOffer(data, hasVideo, hasAudio)
	}
}

// Called when a relay is ready
// This means the tracks are available
func (node *WebRTC_CDN_Node) onRelayReady(relay *WRTC_Relay) {
	node.mutexStatus.Lock()

	relay.ready = true

	// Notify sinks, snapshotting them under the lock first.
	var sinks []*WRTC_Sink
	if node.sinks[relay.sid] != nil {
		for _, sink := range node.sinks[relay.sid] {
			sinks = append(sinks, sink)
		}
	}

	node.mutexStatus.Unlock()

	// Track pointers are read while the relay status mutex is held by the
	// WebRTC OnTrack callback that invoked this method.
	for _, sink := range sinks {
		sink.onTracksReady(relay.localTrackVideo, relay.localTrackAudio)
	}
}

// Called when a relay is closed
func (node *WebRTC_CDN_Node) onRelayClosed(relay *WRTC_Relay) {
	node.mutexStatus.Lock()

	// Identity-aware removal: a replacement relay or a viewer-driven cleanup
	// may already have removed this entry.
	if node.relays[relay.sid] != relay {
		node.mutexStatus.Unlock()
		return
	}

	delete(node.relays, relay.sid)

	// Any sinks waiting, tell them the tracks are closed
	var sinks []*WRTC_Sink
	hasSinks := false

	if group := node.sinks[relay.sid]; group != nil {
		hasSinks = len(group) > 0
		for _, sink := range group {
			sinks = append(sinks, sink)
		}
	}

	node.mutexStatus.Unlock()

	videoTrack, audioTrack := relay.tracks()

	for _, sink := range sinks {
		sink.onTracksClosed(videoTrack, audioTrack)
	}

	// If there are sinks for that stream ID
	// and there are no source, try resolving it
	if hasSinks {
		node.sendResolveMessage(relay.sid)
	}
}
