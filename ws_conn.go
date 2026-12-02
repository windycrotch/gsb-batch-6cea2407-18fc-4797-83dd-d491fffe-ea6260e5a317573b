// Websocket transport abstraction.
//
// Connection_Handler only needs a small subset of the gorilla/websocket
// connection API. Depending on this interface instead of the concrete
// *websocket.Conn allows tests to drive the handler with an in-memory fake
// socket while the production server keeps using the real websocket conn.

package main

import "github.com/gorilla/websocket"

// wsConn is the websocket operations used by Connection_Handler.
type wsConn interface {
	ReadMessage() (messageType int, p []byte, err error)
	WriteMessage(messageType int, data []byte) error
	Close() error
	SetReadLimit(limit int64)
}

// Compile-time guarantee that the production connection satisfies the interface.
var _ wsConn = (*websocket.Conn)(nil)
