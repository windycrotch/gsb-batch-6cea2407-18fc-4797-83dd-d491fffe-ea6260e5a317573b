// SPDX-License-Identifier: GPL-3.0-or-later

package core

import (
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/K4ryuu/CS2-Egg-Go/internal/proto"
	"github.com/K4ryuu/CS2-Egg-Go/internal/version"
)

// SocketName is the file inside <volume>/egg the egg connects to.
const SocketName = "cs2node.sock"

// SocketPath is the host-side path for a container's socket.
func SocketPath(volume string) string { return filepath.Join(volume, "egg", SocketName) }

// sockServer is one container generation's listener. One egg connection at
// a time; a new connection replaces the previous one (the egg reconnects on
// its own). The generation fences every callback, so when the container
// restarts and gets a fresh listener, nothing the old one does can touch
// the new entry.
type sockServer struct {
	core      *Core
	container Container
	gen       int
	path      string
	ln        net.Listener
	dir       *os.File // egg/, held open while listening

	nextConn atomic.Int64 // ids handed to accepted connections
	mu       sync.Mutex
	conn     net.Conn
	curID    int64 // id of the live connection, 0 when none
	wmu      sync.Mutex
}

// openSocket listens inside the volume. egg/ is created if missing and
// handed to the volume owner, so the egg keeps owning its directory.
//
// The volume belongs to the container user, who can turn any path in it
// into a symlink; every step goes through os.Root so nothing the daemon
// does as root can be steered outside the volume.
func (c *Core) openSocket(cont Container, gen int) *sockServer {
	root, err := os.OpenRoot(cont.Volume)
	if err != nil {
		c.log.Warn("cannot open volume", "container", cont.Name, "err", err)
		return nil
	}
	defer root.Close()
	if err := root.MkdirAll("egg", 0o755); err != nil {
		c.log.Warn("cannot create egg dir (a symlink in the way?)", "container", cont.Name, "err", err)
		return nil
	}
	root.Lchown("egg", cont.Owner.UID, cont.Owner.GID)
	dir, err := root.Open("egg")
	if err != nil {
		c.log.Warn("cannot open egg dir", "container", cont.Name, "err", err)
		return nil
	}
	rel := "egg/" + SocketName
	root.Remove(rel)
	// bind through the open directory, so a swapped egg/ cannot move the
	// socket elsewhere between the checks and the bind (and the 108-byte
	// sun_path limit never bites on a deep volume path)
	ln, err := net.Listen("unix", listenPath(dir, SocketName))
	if err != nil {
		dir.Close()
		c.log.Warn("cannot listen on volume socket", "container", cont.Name, "path", SocketPath(cont.Volume), "err", err)
		return nil
	}
	root.Lchown(rel, cont.Owner.UID, cont.Owner.GID)
	root.Chmod(rel, 0o660)
	s := &sockServer{core: c, container: cont, gen: gen, path: SocketPath(cont.Volume), ln: ln, dir: dir}
	go s.acceptLoop()
	return s
}

func (s *sockServer) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return // listener closed
		}
		go s.serve(conn)
	}
}

func (s *sockServer) serve(conn net.Conn) {
	id := s.nextConn.Add(1)

	// a new connection replaces the previous one; the old reader then exits
	// and is fenced out by its id, so it can never clear the new connection
	s.mu.Lock()
	if s.conn != nil {
		s.conn.Close()
	}
	s.conn = conn
	s.curID = id
	s.mu.Unlock()

	// an egg that connects and says nothing must not hold the slot open
	conn.SetReadDeadline(time.Now().Add(HelloTimeout))
	r := proto.NewReader(conn)
	first, err := r.Next()
	hello, ok := first.(*proto.Hello)
	if err != nil || !ok {
		s.core.log.Warn("egg connection without hello", "container", s.container.Name, "err", err)
		s.drop(conn, id)
		return
	}
	if err := s.send(&proto.Hello{Version: version.Version, Modules: s.core.modules}); err != nil {
		s.drop(conn, id)
		return
	}
	conn.SetReadDeadline(time.Time{}) // the connection is live, let it idle

	// the hello starts a clean connection: prior map/players/name are gone.
	// A stale generation (container already restarted/removed) is ignored.
	v, live := s.core.onHello(s.container.Name, s.gen, int(id), *hello)
	if !live {
		conn.Close()
		return
	}
	s.core.log.Info("egg connected", "container", s.container.Name, "egg", hello.Version, "built", hello.Built, "boot", hello.BootID)
	s.core.emit(Event{Kind: EggConnected, Container: v.container})

	for {
		msg, err := r.Next()
		if err != nil {
			break
		}
		s.core.dispatch(s.container.Name, s.gen, int(id), msg)
	}
	if s.drop(conn, id) {
		if dv, ok := s.core.onDisconnect(s.container.Name, s.gen, int(id)); ok {
			s.core.log.Info("egg disconnected", "container", s.container.Name)
			s.core.emit(Event{Kind: EggGone, Container: dv.container})
		}
	}
}

// Timeouts on the volume socket. A container is not trusted to be alive or
// to keep reading: the daemon is root and serves every other server on the
// node, so nothing it does for one container may block on that container.
const (
	HelloTimeout = 30 * time.Second // from accept to the egg's hello
	WriteTimeout = 10 * time.Second // for one message to reach the egg
)

// drop closes conn and forgets it only while it is still the current
// connection. It reports whether this call owned the slot, which is what
// lets the reader distinguish a real disconnect from being replaced.
func (s *sockServer) drop(conn net.Conn, id int64) bool {
	conn.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.curID == id && s.conn == conn {
		s.conn = nil
		s.curID = 0
		return true
	}
	return false
}

func (s *sockServer) send(msg proto.Message) error {
	s.mu.Lock()
	conn := s.conn
	id := s.curID
	s.mu.Unlock()
	if conn == nil {
		return ErrNotConnected
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	// Without a deadline, a container that stops reading blocks this write
	// forever while holding wmu, and then every other writer to it blocks
	// too: the single /dev/kmsg reader that feeds block notices to EVERY
	// server on the node, the idle watcher, the vpksync announcer. One
	// container could stall the daemon for all of them.
	if err := conn.SetWriteDeadline(time.Now().Add(WriteTimeout)); err != nil {
		return err
	}
	err := proto.Encode(conn, msg)
	if err != nil {
		// a half-written message leaves the stream out of frame, and the
		// egg reconnects on its own
		s.drop(conn, id)
	}
	return err
}

func (s *sockServer) close() {
	s.ln.Close() // unlinks the socket through the still-open dir
	s.mu.Lock()
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
		s.curID = 0
	}
	s.mu.Unlock()
	s.dir.Close()
}
