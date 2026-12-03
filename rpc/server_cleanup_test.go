// SPDX-License-Identifier: MIT

package rpc

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/internal/leakcheck"
)

// A handler stuck past HandlerTimeout, ignoring its context: the call is
// answered with a FAULT the client matches with errors.Is against
// profinet.ErrRejected, the handler runs once although the client
// retransmitted, and the activity slot is free for the next call at once,
// although MaxActivities is reached and the handler still runs.
func TestServerTimeoutFreesSlot(t *testing.T) {
	release := make(chan struct{})
	defer func() { close(release) }() // before the server's Close (cleanup)
	var runs atomic.Int32
	srv := NewServer(listen(t), true, ServerOptions{HandlerTimeout: 50 * time.Millisecond, MaxActivities: 1})
	t.Cleanup(func() { _ = srv.Close() })
	srv.Register(testIface, 1, HandlerFunc(func(ctx context.Context, r *Request) ([]byte, error) {
		runs.Add(1)
		if r.Header.OpNum == 1 {
			<-release // stuck past HandlerTimeout, ignoring the context
			return nil, errors.New("late")
		}
		return append([]byte("echo:"), r.Body...), nil
	}))
	c := NewClient(listen(t), true, ClientOptions{Timeout: 2 * time.Second, Retransmit: 20 * time.Millisecond})
	defer func() { _ = c.Close() }()
	_, err := c.Do(context.Background(), srv.LocalAddr(), Call{Iface: testIface, IfaceVersion: 1, OpNum: 1})
	var f *Fault
	if !errors.As(err, &f) || f.Status != StatusFaultUnspec || !errors.Is(err, profinet.ErrRejected) {
		t.Fatalf("err %v", err)
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
	}
	// The slot is free although the handler is still stuck: a new call is
	// served (MaxActivities is 1, so the answered activity had to make
	// way), and the stuck handler does not hold the worker either.
	r, err := c.Do(context.Background(), srv.LocalAddr(), Call{Iface: testIface, IfaceVersion: 1, Body: []byte("x")})
	if err != nil || string(r.Body) != "echo:x" {
		t.Fatalf("second call: %v", err)
	}
}

// A CANCEL of a call in progress: acknowledged, the server stops waiting
// for the handler and cancels its context, the slot is free at once for
// the next call on the same activity, and the stuck handler's late end
// writes nothing.
func TestServerCancelFreesSlot(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	var mu sync.Mutex
	var callCtx context.Context
	s, _, peer := memServer(t, ServerOptions{}, func(ctx context.Context, r *Request) ([]byte, error) {
		if r.Header.OpNum == 1 {
			mu.Lock()
			callCtx = ctx
			mu.Unlock()
			started <- struct{}{}
			<-release // stuck, ignoring even the cancelled context
			return nil, ctx.Err()
		}
		return append([]byte("echo:"), r.Body...), nil
	})
	// The stuck handler must end before the server's Close, even when
	// the test fails halfway (this runs before memServer's cleanup).
	t.Cleanup(closeRelease)
	act := NewRandomUUID()
	h := reqHeader(act, 1)
	h.OpNum = 1
	peer.sendPkt(s.LocalAddr(), h, nil)
	<-started
	cancel := h
	cancel.Type = TypeCancel
	peer.sendPkt(s.LocalAddr(), cancel, nil)
	expect(t, peer, TypeCancelAck)
	// The handler's context is cancelled.
	waitFor(t, "cancelled context", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return callCtx != nil && callCtx.Err() != nil
	})
	// The slot is free at once, although the handler is still stuck: the
	// next call on the same activity executes.
	peer.sendPkt(s.LocalAddr(), reqHeader(act, 2), []byte("z"))
	if _, b, _ := expect(t, peer, TypeResponse); string(b) != "echo:z" {
		t.Fatalf("body %q", b)
	}
	// When the cancelled handler ends, its late result is discarded:
	// nothing more is written for the cancelled call.
	closeRelease()
	noPacket(t, peer)
}

// A packet with the sequence number of a call but other content is not
// its retransmission: it gets a REJECT (matching profinet.ErrRejected),
// never the cached response, while an identical retransmission is
// answered from the cache and counted as a retransmit.
func TestServerRetransmitDifferentContent(t *testing.T) {
	s, _, peer := memServer(t, ServerOptions{}, func(ctx context.Context, r *Request) ([]byte, error) {
		if r.Header.OpNum == 3 {
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
			}
			return []byte("slow"), nil
		}
		return append([]byte("echo:"), r.Body...), nil
	})
	act := NewRandomUUID()
	h := reqHeader(act, 1)
	peer.sendPkt(s.LocalAddr(), h, []byte("a"))
	if _, b, _ := expect(t, peer, TypeResponse); string(b) != "echo:a" {
		t.Fatalf("body %q", b)
	}
	// Identical retransmission: the cached response, counted as such.
	peer.sendPkt(s.LocalAddr(), h, []byte("a"))
	if _, b, _ := expect(t, peer, TypeResponse); string(b) != "echo:a" {
		t.Fatalf("cached body %q", b)
	}
	// Same sequence number, another body: a REJECT, not the cache.
	peer.sendPkt(s.LocalAddr(), h, []byte("b"))
	rh, body, _ := expect(t, peer, TypeReject)
	st := binary.LittleEndian.Uint32(body)
	if st != StatusProtoError || !errors.Is(&Fault{Reject: true, Status: st}, profinet.ErrRejected) {
		t.Fatalf("reject %+v %08x", rh, st)
	}
	// Same sequence number, another operation: a REJECT too.
	other := h
	other.OpNum = 9
	peer.sendPkt(s.LocalAddr(), other, []byte("a"))
	expect(t, peer, TypeReject)
	// While the call executes as well: a slow call, then a packet with
	// its sequence number and another body.
	slow := reqHeader(act, 2)
	slow.OpNum = 3
	peer.sendPkt(s.LocalAddr(), slow, []byte("x"))
	waitFor(t, "executing", func() bool { return s.Stats().Requests == 2 })
	peer.sendPkt(s.LocalAddr(), slow, []byte("y"))
	expect(t, peer, TypeReject)
	// The identical retransmission is counted and not answered; the call
	// completes with its own response.
	peer.sendPkt(s.LocalAddr(), slow, []byte("x"))
	if _, b, _ := expect(t, peer, TypeResponse); string(b) != "slow" {
		t.Fatalf("slow body %q", b)
	}
	// The next call on the activity is unaffected.
	peer.sendPkt(s.LocalAddr(), reqHeader(act, 3), []byte("c"))
	if _, b, _ := expect(t, peer, TypeResponse); string(b) != "echo:c" {
		t.Fatalf("body %q", b)
	}
	if st := s.Stats(); st.Requests != 3 || st.Retransmits != 2 || st.Rejected != 3 {
		t.Fatalf("stats %+v", st)
	}
}

// With every slot executing, a new activity is rejected busy (matching
// profinet.ErrResourceExhausted); once the stuck call is answered at
// HandlerTimeout, its slot is free and the next activity is served.
func TestServerSlotExhaustionRecovery(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer func() { close(release) }() // before the server's Close (cleanup)
	s, _, peer := memServer(t, ServerOptions{MaxActivities: 1, HandlerTimeout: 100 * time.Millisecond}, func(ctx context.Context, r *Request) ([]byte, error) {
		if r.Header.OpNum == 1 {
			started <- struct{}{}
			<-release // stuck past HandlerTimeout, ignoring the context
			return nil, ctx.Err()
		}
		return append([]byte("echo:"), r.Body...), nil
	})
	h := reqHeader(NewRandomUUID(), 1)
	h.OpNum = 1
	peer.sendPkt(s.LocalAddr(), h, nil)
	<-started
	// The only slot executes: a new activity is refused.
	peer.sendPkt(s.LocalAddr(), reqHeader(NewRandomUUID(), 1), nil)
	_, body, _ := expect(t, peer, TypeReject)
	st := binary.LittleEndian.Uint32(body)
	if st != StatusServerTooBusy || !errors.Is(&Fault{Reject: true, Status: st}, profinet.ErrResourceExhausted) {
		t.Fatalf("reject %08x", st)
	}
	if s.Stats().Busy != 1 {
		t.Fatalf("stats %+v", s.Stats())
	}
	// The stuck call is answered at HandlerTimeout although its handler
	// still runs; a retransmission gets the cached fault, and the slot is
	// free: the next activity is served.
	expect(t, peer, TypeFault)
	peer.sendPkt(s.LocalAddr(), h, nil)
	expect(t, peer, TypeFault)
	if st := s.Stats(); st.Retransmits != 1 || st.Requests != 1 {
		t.Fatalf("stats %+v", st)
	}
	peer.sendPkt(s.LocalAddr(), reqHeader(NewRandomUUID(), 1), []byte("q"))
	if _, b, _ := expect(t, peer, TypeResponse); string(b) != "echo:q" {
		t.Fatalf("body %q", b)
	}
}

// Close while calls execute and requests keep arriving: the running
// handlers' contexts are cancelled, Close waits for them, and not one
// answer is written after Close returned.
func TestServerCloseDuringCalls(t *testing.T) {
	n := newMemNet()
	sc := n.listen("server")
	peer := n.listen("peer")
	defer func() { _ = peer.Close() }()
	var started, finished atomic.Int32
	s := NewServer(sc, true, ServerOptions{Workers: 4})
	s.Register(testIface, 1, HandlerFunc(func(ctx context.Context, r *Request) ([]byte, error) {
		started.Add(1)
		<-ctx.Done() // ends when Close cancels it
		finished.Add(1)
		return nil, ctx.Err()
	}))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			peer.sendPkt(s.LocalAddr(), reqHeader(NewRandomUUID(), 1), nil)
			time.Sleep(time.Millisecond)
		}
	}()
	waitFor(t, "handlers", func() bool { return started.Load() >= 2 })
	leakcheck.Together(4, func(int) { _ = s.Close() })
	close(stop)
	wg.Wait()
	if started.Load() != finished.Load() {
		t.Fatalf("Close returned with handlers running: %d started, %d finished", started.Load(), finished.Load())
	}
	// Whatever was written before Close returned may still sit in the
	// queue; after it, nothing more arrives.
	for {
		select {
		case <-peer.in:
		default:
			noPacket(t, peer)
			return
		}
	}
}
