// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/internal/guard"
	"github.com/otfabric/go-profinet/internal/logx"
)

// Request is a reassembled call a [Server] hands to its [Handler].
type Request struct {
	Header Header
	Body   []byte
	// Addr is the address the request came from.
	Addr net.Addr
}

// Order returns the byte order of the request's data representation, in
// which an NDR body is encoded.
func (r *Request) Order() ByteOrder { return r.Header.Order() }

// Handler serves the calls of one interface. A returned *Fault is sent as
// a FAULT (or REJECT); any other error as a FAULT with
// StatusFaultUnspec.
//
// The server runs each call of ServeRPC on a goroutine of its own. A call
// that panics or ends its goroutine (runtime.Goexit) is answered with a
// FAULT with StatusFaultUnspec, whatever it had built: it grants nothing.
// The failure is logged and counted (ServerStats.HandlerFailures), the
// activity is answered and free for its next call, the worker is
// released, and the server goes on. What the handler changed before it
// failed stays changed: the server cannot undo it.
//
// A handler is expected to return when its context ends, at the latest at
// HandlerTimeout. One that keeps running past it is answered with a FAULT
// anyway: the server stops waiting for it, its activity and worker are
// free for the next call, and its late result is discarded. Its goroutine
// ends only when it returns.
type Handler interface {
	ServeRPC(ctx context.Context, req *Request) ([]byte, error)
}

// HandlerFunc adapts a function to [Handler].
type HandlerFunc func(ctx context.Context, req *Request) ([]byte, error)

// ServeRPC calls f.
func (f HandlerFunc) ServeRPC(ctx context.Context, req *Request) ([]byte, error) { return f(ctx, req) }

// ServerOptions configure a [Server].
type ServerOptions struct {
	// MaxFragmentBody bounds the body of one response packet. Zero means
	// DefaultMaxFragmentBody; a value above 65427 (a UDP datagram of 65507
	// octets) is reduced to it.
	MaxFragmentBody int
	// MaxMessage bounds a reassembled request. Zero means
	// DefaultMaxMessage.
	MaxMessage int
	// MaxActivities bounds the activities the server keeps state for.
	// Zero means 64. A new activity beyond it is rejected with
	// StatusServerTooBusy once no idle activity can be evicted.
	MaxActivities int
	// Workers bounds the calls the server waits for at the same time;
	// further complete requests wait for a worker (and are answered
	// WORKING to a ping meanwhile). A handler that keeps running after
	// its call was answered (see HandlerTimeout) does not hold a worker.
	// Zero means 8.
	Workers int
	// ResponseTTL is how long a response is kept to answer a
	// retransmitted request. Zero means 30 s.
	ResponseTTL time.Duration
	// HandlerTimeout bounds one call, from its complete request to its
	// answer. A handler still running then is answered with a FAULT with
	// StatusFaultUnspec and its activity is free for its next call.
	// Zero means 30 s.
	HandlerTimeout time.Duration
	// Logger receives diagnostics. nil logs nothing.
	Logger profinet.Logger
}

type registration struct {
	major   uint16
	handler Handler
}

type actState uint8

const (
	actReceiving actState = iota
	actExecuting
	actDone
)

type serverActivity struct {
	seq      uint32
	state    actState
	asm      *reassembly
	resp     [][]byte
	addr     net.Addr
	lastSeen time.Time
	// reqHash fingerprints the request being executed or answered, so a
	// packet with its sequence number but other content is not taken for
	// its retransmission.
	reqHash uint64
	// cancel ends the context of the call executing on the activity.
	cancel context.CancelFunc
	// touched orders the activities by their last use for eviction; the
	// clock cannot, as two uses can share a timestamp on Windows.
	touched uint64
}

// ServerStats are the counters of a [Server].
type ServerStats struct {
	Requests, Retransmits, Malformed, Rejected, Busy uint64
	// HandlerFailures counts the calls whose handler panicked or ended
	// its goroutine (runtime.Goexit); each was answered with a FAULT.
	HandlerFailures uint64
}

// Server serves CL RPC calls on one UDP socket with at-most-once
// semantics: a retransmitted request is answered from the response cache
// instead of being executed again.
type Server struct {
	conn  net.PacketConn
	owned bool
	opts  ServerOptions
	log   profinet.Logger
	boot  uint32

	mu       sync.Mutex
	handlers map[UUID]registration
	acts     map[UUID]*serverActivity
	clock    uint64 // the last value of serverActivity.touched

	sem chan struct{}

	requests, retransmits, malformed, rejected, busy, failed atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

// NewServer starts a server on conn. When owned is true, Close closes
// conn. Register interfaces before requests arrive; calls of an interface
// that is not registered are rejected with StatusUnknownIf.
func NewServer(conn net.PacketConn, owned bool, opts ServerOptions) *Server {
	opts.MaxFragmentBody = fragmentBody(opts.MaxFragmentBody)
	if opts.MaxMessage <= 0 {
		opts.MaxMessage = DefaultMaxMessage
	}
	if opts.MaxActivities <= 0 {
		opts.MaxActivities = 64
	}
	if opts.Workers <= 0 {
		opts.Workers = 8
	}
	if opts.ResponseTTL <= 0 {
		opts.ResponseTTL = 30 * time.Second
	}
	if opts.HandlerTimeout <= 0 {
		opts.HandlerTimeout = 30 * time.Second
	}
	log := opts.Logger
	if log == nil {
		log = profinet.NopLogger()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		conn:     conn,
		owned:    owned,
		opts:     opts,
		log:      log,
		boot:     bootTime(time.Now()),
		handlers: make(map[UUID]registration),
		acts:     make(map[UUID]*serverActivity),
		sem:      make(chan struct{}, opts.Workers),
		ctx:      ctx,
		cancel:   cancel,
	}
	s.wg.Add(2)
	go s.readLoop()
	go s.sweep()
	return s
}

// Register serves the interface iface, major version major, with h.
func (s *Server) Register(iface UUID, major uint16, h Handler) {
	s.mu.Lock()
	s.handlers[iface] = registration{major: major, handler: h}
	s.mu.Unlock()
}

// BootTime returns the server boot time sent in every packet.
func (s *Server) BootTime() uint32 { return s.boot }

// LocalAddr returns the address of the server's socket.
func (s *Server) LocalAddr() net.Addr { return s.conn.LocalAddr() }

// Stats returns a snapshot of the counters.
func (s *Server) Stats() ServerStats {
	return ServerStats{
		Requests:    s.requests.Load(),
		Retransmits: s.retransmits.Load(),
		Malformed:   s.malformed.Load(),
		Rejected:    s.rejected.Load(),
		Busy:        s.busy.Load(),

		HandlerFailures: s.failed.Load(),
	}
}

// Close stops the server and waits for running handlers, whose context is
// cancelled. It is safe to call more than once and from multiple
// goroutines, but not from a handler.
func (s *Server) Close() error {
	var err error
	s.once.Do(func() {
		s.cancel()
		if s.owned {
			err = s.conn.Close()
		} else {
			_ = s.conn.SetReadDeadline(time.Now())
		}
		s.wg.Wait()
	})
	return err
}

func (s *Server) sweep() {
	defer s.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			now := time.Now()
			s.mu.Lock()
			for id, a := range s.acts {
				if a.state != actExecuting && now.Sub(a.lastSeen) > s.opts.ResponseTTL {
					delete(s.acts, id)
				}
			}
			s.mu.Unlock()
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Server) readLoop() {
	defer s.wg.Done()
	buf := make([]byte, 65536)
	for {
		n, addr, err := s.conn.ReadFrom(buf)
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			s.log.Warnf("rpc: server read: %v", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		h, body, err := DecodeHeader(buf[:n])
		if err != nil {
			s.malformed.Add(1)
			s.log.Debugf("rpc: drop packet from %s: %v", addr, err)
			continue
		}
		s.packet(addr, &h, body)
	}
}

func (s *Server) packet(addr net.Addr, h *Header, body []byte) {
	switch h.Type {
	case TypeRequest:
		s.request(addr, h, body)
	case TypePing:
		s.mu.Lock()
		a := s.acts[h.Activity]
		var resp [][]byte
		t := TypeNoCall
		if a != nil && a.seq == h.SeqNum {
			s.touch(a)
			switch a.state {
			case actExecuting:
				t = TypeWorking
			case actDone:
				resp = a.resp
			case actReceiving:
			}
		}
		s.mu.Unlock()
		if resp != nil {
			s.retransmits.Add(1)
			s.write(resp, addr)
			return
		}
		s.control(addr, h, t, nil)
	case TypeAck:
		s.mu.Lock()
		if a := s.acts[h.Activity]; a != nil && a.seq == h.SeqNum && a.state == actDone {
			a.resp = nil
		}
		s.mu.Unlock()
	case TypeFack, TypeCancel:
		if h.Type == TypeCancel {
			// The client gave up on the call: stop waiting for its
			// handler and free the activity for its next call. The
			// handler's context is cancelled; what it does after that is
			// its own, its late result is discarded.
			s.mu.Lock()
			if a := s.acts[h.Activity]; a != nil && a.seq == h.SeqNum && a.state == actExecuting && a.cancel != nil {
				cancel := a.cancel
				a.cancel = nil
				a.state = actDone
				a.resp = nil
				s.touch(a)
				s.mu.Unlock()
				cancel()
			} else {
				s.mu.Unlock()
			}
			s.control(addr, h, TypeCancelAck, nil)
		}
	case TypeResponse, TypeFault, TypeWorking, TypeNoCall, TypeReject, TypeCancelAck:
		// Client-side packets.
	}
}

func (s *Server) request(addr net.Addr, h *Header, body []byte) {
	s.mu.Lock()
	a := s.acts[h.Activity]
	if a != nil {
		switch {
		case h.SeqNum < a.seq && a.seq-h.SeqNum < 1<<31:
			s.mu.Unlock()
			return // an old call
		case h.SeqNum == a.seq:
			s.touch(a)
			switch a.state {
			case actDone:
				resp := a.resp
				// A packet with the call's sequence number but other
				// content is not its retransmission: it must not get the
				// cached response. (A fragmented packet is not compared:
				// its content is spread over the fragments.)
				if resp != nil && h.Flags1&FlagFrag == 0 && hashRequest(h, body) != a.reqHash {
					s.mu.Unlock()
					s.rejected.Add(1)
					s.control(addr, h, TypeReject, s.status(h, StatusProtoError))
					return
				}
				s.mu.Unlock()
				s.retransmits.Add(1)
				if resp != nil {
					s.write(resp, addr)
				}
				return
			case actExecuting:
				if h.Flags1&FlagFrag == 0 && hashRequest(h, body) != a.reqHash {
					s.mu.Unlock()
					s.rejected.Add(1)
					s.control(addr, h, TypeReject, s.status(h, StatusProtoError))
					return
				}
				s.mu.Unlock()
				s.retransmits.Add(1)
				return
			case actReceiving:
			}
		default:
			if a.state == actExecuting {
				// One call per activity at a time: a newer call while the
				// previous one still runs is refused, so the goroutines
				// waiting for a worker stay bounded by MaxActivities.
				s.mu.Unlock()
				s.busy.Add(1)
				s.control(addr, h, TypeReject, s.status(h, StatusServerTooBusy))
				return
			}
			// A new call on this activity replaces the previous one.
			*a = serverActivity{seq: h.SeqNum, asm: newReassembly(s.opts.MaxMessage)}
		}
	} else {
		if len(s.acts) >= s.opts.MaxActivities && !s.evictLocked() {
			s.mu.Unlock()
			s.busy.Add(1)
			s.control(addr, h, TypeReject, s.status(h, StatusServerTooBusy))
			return
		}
		a = &serverActivity{seq: h.SeqNum, asm: newReassembly(s.opts.MaxMessage)}
		s.acts[h.Activity] = a
	}
	a.addr = addr
	s.touch(a)
	if h.Flags1&FlagFrag != 0 && h.Flags1&FlagNoFack == 0 {
		defer s.control(addr, h, TypeFack, fackBody(h.DRep, h.Serial))
	}
	full, ok, err := a.asm.add(h, body)
	if err != nil {
		a.state = actDone
		a.asm = nil
		a.resp = s.faultPackets(h, true, StatusProtoError)
		resp := a.resp
		s.mu.Unlock()
		s.rejected.Add(1)
		s.write(resp, addr)
		return
	}
	if !ok {
		s.mu.Unlock()
		return
	}
	a.state = actExecuting
	a.asm = nil
	a.reqHash = hashRequest(h, full)
	reg, known := s.handlers[h.Iface]
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.HandlerTimeout)
	a.cancel = cancel
	s.mu.Unlock()

	s.requests.Add(1)
	if !known || h.IfaceVersion&0xFFFF != uint32(reg.major) {
		cancel()
		s.rejected.Add(1)
		s.finish(h, a, s.faultPackets(h, true, StatusUnknownIf))
		return
	}
	req := &Request{Header: *h, Body: full, Addr: addr}
	// At most one call per activity executes, so the goroutines waiting
	// for a worker are bounded by MaxActivities.
	s.wg.Go(func() {
		defer cancel()
		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			s.abandon(h, a)
			return
		}
		// The worker is released when the call is answered, not when the
		// handler ends: one stuck past HandlerTimeout holds nothing.
		defer func() { <-s.sem }()
		// The handler runs guarded and on a goroutine of its own, so the
		// server stops waiting for it when the call's context ends: one
		// that panics or calls runtime.Goexit is answered with a FAULT,
		// and one stuck past HandlerTimeout is answered with a FAULT as
		// well — its activity would otherwise stay executing for ever,
		// its slot lost and its next call rejected as busy.
		type outcome struct {
			out  []byte
			err  error
			gerr error
		}
		res := make(chan outcome, 1)
		s.wg.Go(func() {
			var o outcome
			o.gerr = guard.Call(func() { o.out, o.err = reg.handler.ServeRPC(ctx, req) })
			res <- o
		})
		var pkts [][]byte
		select {
		case o := <-res:
			switch {
			case o.gerr != nil:
				s.failed.Add(1)
				logx.Log(ctx, s.log, logx.Warn, "rpc: handler failed", "opnum", h.OpNum, "source", addr, "error", o.gerr)
				pkts = s.faultPackets(h, false, StatusFaultUnspec)
			case o.err != nil:
				if f, ok := errors.AsType[*Fault](o.err); ok {
					pkts = s.faultPackets(h, f.Reject, f.Status)
				} else {
					logx.Log(ctx, s.log, logx.Warn, "rpc: handler error", "opnum", h.OpNum, "source", addr, "error", o.err)
					pkts = s.faultPackets(h, false, StatusFaultUnspec)
				}
			default:
				rh := s.responseHeader(h, TypeResponse)
				var perr error
				if pkts, perr = packets(rh, o.out, s.opts.MaxFragmentBody); perr != nil {
					logx.Log(ctx, s.log, logx.Warn, "rpc: response not sent", "opnum", h.OpNum, "source", addr, "error", perr)
					pkts = s.faultPackets(h, false, StatusFaultUnspec)
				}
			}
			s.finish(h, a, pkts)
		case <-ctx.Done():
			s.abandon(h, a)
		}
	})
}

// touch records a use of an activity; s.mu is held.
func (s *Server) touch(a *serverActivity) {
	a.lastSeen = time.Now()
	s.clock++
	a.touched = s.clock
}

// evictLocked removes the idle activity used longest ago.
func (s *Server) evictLocked() bool {
	var oldest UUID
	var t uint64
	found := false
	for id, a := range s.acts {
		if a.state == actExecuting {
			continue
		}
		if !found || a.touched < t {
			oldest, t, found = id, a.touched, true
		}
	}
	if found {
		delete(s.acts, oldest)
	}
	return found
}

// abandon ends a call whose context ended before its handler answered.
// A call that ran into HandlerTimeout is answered with a FAULT and its
// activity is free for its next call at once; a call cancelled by the
// client was answered already (its CANCEL was acknowledged) and one ended
// by Close needs no answer, so only the slot is released.
func (s *Server) abandon(h *Header, a *serverActivity) {
	if s.ctx.Err() != nil {
		return // Close: no more replies
	}
	s.mu.Lock()
	lost := a.seq == h.SeqNum && a.state == actExecuting
	addr := a.addr
	s.mu.Unlock()
	if !lost {
		return // cancelled by the client, or replaced
	}
	logx.Log(s.ctx, s.log, logx.Warn, "rpc: handler timeout", "opnum", h.OpNum, "source", addr)
	s.finish(h, a, s.faultPackets(h, false, StatusFaultUnspec))
}

// finish answers the call of h on its activity. The answer goes out only
// when the activity still waits for it: a call cancelled by the client or
// answered already (a handler that ended after its timeout) gets no
// second one, and Close ends all replies.
func (s *Server) finish(h *Header, a *serverActivity, pkts [][]byte) {
	s.mu.Lock()
	addr := a.addr
	deliver := a.seq == h.SeqNum && a.state == actExecuting
	if deliver {
		a.state = actDone
		a.resp = pkts
		a.cancel = nil
		s.touch(a)
	}
	s.mu.Unlock()
	if deliver && s.ctx.Err() == nil {
		s.write(pkts, addr)
	}
}

// hashRequest fingerprints a call so its retransmissions are recognized:
// a packet with the call's sequence number but other content is not its
// retransmission and must not get its cached response.
func hashRequest(h *Header, body []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	hash := uint64(offset64)
	add := func(b []byte) {
		for _, c := range b {
			hash ^= uint64(c)
			hash *= prime64
		}
	}
	add(h.Object[:])
	add(h.Iface[:])
	var tmp [4]byte
	binary.LittleEndian.PutUint32(tmp[:], h.IfaceVersion)
	add(tmp[:])
	binary.LittleEndian.PutUint16(tmp[:2], h.OpNum)
	add(tmp[:2])
	add(body)
	return hash
}

// bootTime is the ServerBoot of a server started at t: its time in
// seconds since 1970, modulo 2^32 as the 32-bit field carries it (DCE
// RPC uses it only to tell server instances apart).
func bootTime(t time.Time) uint32 {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(t.Unix()&math.MaxUint32))
	return binary.BigEndian.Uint32(b[4:])
}

func (s *Server) responseHeader(h *Header, t PacketType) Header {
	r := *h
	r.Type = t
	r.Flags1 = 0
	r.Flags2 = 0
	r.ServerBoot = s.boot
	r.FragNum = 0
	r.BodyLen = 0
	r.Serial = 0
	return r
}

func (s *Server) status(h *Header, status uint32) []byte {
	return h.Order().AppendUint32(nil, status)
}

func (s *Server) faultPackets(h *Header, reject bool, status uint32) [][]byte {
	t := TypeFault
	if reject {
		t = TypeReject
	}
	return [][]byte{single(s.responseHeader(h, t), s.status(h, status))}
}

func (s *Server) control(addr net.Addr, h *Header, t PacketType, body []byte) {
	rh := s.responseHeader(h, t)
	if t == TypeFack {
		rh.FragNum = h.FragNum
	}
	s.write([][]byte{single(rh, body)}, addr)
}

func (s *Server) write(pkts [][]byte, addr net.Addr) {
	for _, p := range pkts {
		if _, err := s.conn.WriteTo(p, addr); err != nil {
			s.log.Debugf("rpc: send to %s: %v", addr, err)
			return
		}
	}
}

// Errorf returns a FAULT with status code, for handlers.
func Errorf(status uint32) error { return &Fault{Status: status} }
