package GoSNMPServer

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"github.com/stretchr/testify/require"
)

const shutdownTestTimeout = 5 * time.Second

func shutdownTestServer(t *testing.T, oid string, onGet func() (interface{}, error)) (*SNMPServer, *net.UDPAddr) {
	t.Helper()
	server := NewSNMPServer(MasterAgent{
		Logger: NewDiscardLogger(),
		SubAgents: []*SubAgent{{
			CommunityIDs: []string{"public"},
			OIDs: []*PDUValueControlItem{{
				OID: oid, Type: gosnmp.Integer, OnGet: onGet,
			}},
		}},
	})
	require.NoError(t, server.ListenUDP("udp4", "127.0.0.1:0"))
	return server, server.Address().(*net.UDPAddr)
}

func shutdownTestClient(t *testing.T, addr *net.UDPAddr) *net.UDPConn {
	t.Helper()
	client, err := net.DialUDP("udp4", nil, addr)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client
}

func sendShutdownTestGet(t *testing.T, client *net.UDPConn, oid string, id uint32) {
	t.Helper()
	request := gosnmp.SnmpPacket{
		Version: gosnmp.Version2c, Community: "public", PDUType: gosnmp.GetRequest,
		RequestID: id,
		Variables: []gosnmp.SnmpPDU{{Name: oid, Type: gosnmp.Null}},
	}
	packet, err := request.MarshalMsg()
	require.NoError(t, err)
	_, err = client.Write(packet)
	require.NoError(t, err)
}

func readShutdownTestResponse(t *testing.T, client *net.UDPConn) *gosnmp.SnmpPacket {
	t.Helper()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(shutdownTestTimeout)))
	var buf [1024]byte
	n, err := client.Read(buf[:])
	require.NoError(t, err)
	reply, err := new(gosnmp.GoSNMP).SnmpDecodePacket(buf[:n])
	require.NoError(t, err)
	return reply
}

// A5: a handler that triggers Shutdown must not wait for itself. The only
// safe way for an in-flight handler to shut the server down is to let
// Shutdown run on another goroutine; the handler then returns, its reply is
// written, and Shutdown completes afterwards.
func TestShutdownFromInsideHandlerDoesNotDeadlock(t *testing.T) {
	const oid = "1.2.3.4"
	handlerStarted := make(chan struct{})
	var server *SNMPServer
	server, addr := shutdownTestServer(t, oid, func() (interface{}, error) {
		close(handlerStarted)
		go server.Shutdown()
		return 42, nil
	})
	done := make(chan error, 1)
	go func() { done <- server.ServeForever() }()

	client := shutdownTestClient(t, addr)
	sendShutdownTestGet(t, client, oid, 1)
	select {
	case <-handlerStarted:
	case <-time.After(shutdownTestTimeout):
		t.Fatal("handler did not start")
	}
	reply := readShutdownTestResponse(t, client)
	require.Equal(t, gosnmp.GetResponse, reply.PDUType)
	require.Equal(t, 42, reply.Variables[0].Value)

	shutdownDone := make(chan struct{})
	go func() { server.Shutdown(); close(shutdownDone) }()
	select {
	case <-shutdownDone:
	case <-time.After(shutdownTestTimeout):
		t.Fatal("Shutdown deadlocked when initiated from a handler")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(shutdownTestTimeout):
		t.Fatal("ServeForever did not return")
	}
}

// A7: closing the listener while ServeForever is blocked in NextSnmp must end
// ServeForever with nil, not surface the underlying read error.
func TestBlockedReadReturnsNilOnListenerClose(t *testing.T) {
	for n := 0; n < 10; n++ {
		server, _ := shutdownTestServer(t, "1.2.3.4", func() (interface{}, error) { return 1, nil })
		const readers = 4
		done := make(chan error, readers)
		for i := 0; i < readers; i++ {
			go func() { done <- server.ServeForever() }()
		}
		// No readiness sleep: a reader may be anywhere between reads or parked
		// in the blocking read, and Shutdown must end both states cleanly.
		server.Shutdown()
		for i := 0; i < readers; i++ {
			select {
			case err := <-done:
				require.NoError(t, err, "reader %d returned an error instead of a clean exit", i)
			case <-time.After(shutdownTestTimeout):
				t.Fatalf("run %d: a blocked reader did not exit after Shutdown", n)
			}
		}
	}
}

// A3: repeated Shutdown calls return immediately, never block a second time
// and never close the drained channel twice.
func TestShutdownIsIdempotent(t *testing.T) {
	server, _ := shutdownTestServer(t, "1.2.3.4", func() (interface{}, error) { return 1, nil })
	go server.ServeForever()

	for i := 0; i < 10; i++ {
		returned := make(chan struct{})
		go func() { server.Shutdown(); close(returned) }()
		select {
		case <-returned:
		case <-time.After(shutdownTestTimeout):
			t.Fatalf("Shutdown call %d blocked", i+1)
		}
	}
	// A closed channel keeps receiving, so this must not hang either.
	select {
	case <-server.drained:
	default:
		t.Fatal("drained channel was not closed after Shutdown")
	}
}

// A6: once Shutdown has returned, the same address must be bindable again and
// the new listener must answer queries.
func TestListenAgainAfterShutdown(t *testing.T) {
	const oid = "1.2.3.4"
	first, addr := shutdownTestServer(t, oid, func() (interface{}, error) { return 7, nil })
	go first.ServeForever()
	first.Shutdown()

	replacement := NewSNMPServer(MasterAgent{
		Logger: NewDiscardLogger(),
		SubAgents: []*SubAgent{{
			CommunityIDs: []string{"public"},
			OIDs: []*PDUValueControlItem{{
				OID: oid, Type: gosnmp.Integer,
				OnGet: func() (interface{}, error) { return 7, nil },
			}},
		}},
	})
	require.NoError(t, replacement.ListenUDP("udp4", addr.String()))
	defer replacement.Shutdown()
	done := make(chan error, 1)
	go func() { done <- replacement.ServeForever() }()

	client := shutdownTestClient(t, replacement.Address().(*net.UDPAddr))
	sendShutdownTestGet(t, client, oid, 9)
	reply := readShutdownTestResponse(t, client)
	require.Equal(t, gosnmp.GetResponse, reply.PDUType)
	require.Equal(t, 7, reply.Variables[0].Value)

	replacement.Shutdown()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(shutdownTestTimeout):
		t.Fatal("replacement ServeForever did not return")
	}
}

// A2/A4: hammer admission and shutdown concurrently. Nothing admitted after
// the closing bit is set may run, the counter must never go negative, the
// drained channel closes exactly once and every goroutine unblocks.
func TestConcurrentRequestsAndShutdown(t *testing.T) {
	const oid = "1.2.3.4"
	const writers = 32
	const rounds = 200
	var handled int32
	release := make(chan struct{})
	server, addr := shutdownTestServer(t, oid, func() (interface{}, error) {
		atomic.AddInt32(&handled, 1)
		<-release
		return 1, nil
	})
	serveDone := make(chan error, writers)
	for i := 0; i < writers; i++ {
		go func() { serveDone <- server.ServeForever() }()
	}

	client := shutdownTestClient(t, addr)
	var stop sync.WaitGroup
	stop.Add(writers)
	for i := 0; i < writers; i++ {
		go func(worker int) {
			defer stop.Done()
			for r := 0; r < rounds; r++ {
				sendShutdownTestGet(t, client, oid, uint32(worker*rounds+r+1))
			}
		}(i)
	}

	shutdownReturned := make(chan struct{})
	go func() { server.Shutdown(); close(shutdownReturned) }()

	// Once admission is closed, no further handler may start.
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&server.requestState) < 0
	}, shutdownTestTimeout, time.Millisecond)
	admittedAtClose := atomic.LoadInt32(&handled)
	// Blocked handlers keep the socket open, so datagrams already queued can
	// still reach the reader: none of them may enter the handler.
	close(release)
	stop.Wait()

	select {
	case <-shutdownReturned:
	case <-time.After(30 * time.Second):
		t.Fatal("Shutdown never returned under concurrent load")
	}
	// Shutdown only returns after every admitted handler has finished. If the
	// admission gate had leaked a request after the closing flag was set, its
	// handler could only have started afterwards and would show up here.
	require.LessOrEqual(t, atomic.LoadInt32(&handled), admittedAtClose,
		"a request was handled after the closing flag was set")
	require.Equal(t, int32(requestsClosing), atomic.LoadInt32(&server.requestState),
		"request counter went negative or failed to drain")
	select {
	case <-server.drained:
	default:
		t.Fatal("drained channel not closed when Shutdown returned")
	}
	for i := 0; i < writers; i++ {
		select {
		case err := <-serveDone:
			require.NoError(t, err)
		case <-time.After(shutdownTestTimeout):
			t.Fatal("a ServeForever goroutine did not exit")
		}
	}
}
