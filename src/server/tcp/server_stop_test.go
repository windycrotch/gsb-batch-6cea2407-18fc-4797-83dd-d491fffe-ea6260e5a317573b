package tcp

/**
 * server_stop_test.go - verifies the TCP server/scheduler stop contract:
 * after Stop, election requests get a definite ErrSchedulerStopped result
 * instead of hanging, and the listening socket no longer accepts.
 */

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/yyyar/gobetween/config"
	"github.com/yyyar/gobetween/metrics"
	"github.com/yyyar/gobetween/server/scheduler"
)

type lcTcpStopContext struct{}

func (lcTcpStopContext) String() string { return "tcp-stop-test" }
func (lcTcpStopContext) Ip() net.IP    { return net.IPv4(127, 0, 0, 1) }
func (lcTcpStopContext) Port() int     { return 5555 }
func (lcTcpStopContext) Sni() string   { return "" }

func lcIntPtr(v int) *int          { return &v }
func lcStringPtr(s string) *string { return &s }

func TestServerStopStopsElectionAndListener(t *testing.T) {
	metrics.Start(config.MetricsConfig{Enabled: false})

	// Reserve a free port, then release it for the server to bind.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bind := probe.Addr().String()
	probe.Close()

	cfg := config.Server{
		ConnectionOptions: config.ConnectionOptions{
			MaxConnections:           lcIntPtr(0),
			ClientIdleTimeout:        lcStringPtr("0"),
			BackendIdleTimeout:       lcStringPtr("0"),
			BackendConnectionTimeout: lcStringPtr("0"),
		},
		Bind:     bind,
		Protocol: "tcp",
		Balance:  "leastconn",
		Discovery: &config.DiscoveryConfig{
			Kind:     "static",
			Interval: "0",
			StaticDiscoveryConfig: &config.StaticDiscoveryConfig{
				StaticList: []string{"127.0.0.1:1"}, // unreachable; election does not dial
			},
		},
		Healthcheck: &config.HealthcheckConfig{
			Kind: "none", Interval: "0", Timeout: "0", Fails: 1, Passes: 1,
		},
	}

	srv, err := New("tcp-stop-contract", cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Before stop, elections must be accepted (static discovery lands fast).
	deadline := time.Now().Add(3 * time.Second)
	working := false
	for time.Now().Before(deadline) {
		if _, err := srv.scheduler.TakeBackend(lcTcpStopContext{}); err == nil {
			working = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !working {
		t.Fatal("scheduler did not accept election requests before Stop")
	}

	// Stop the server (idempotent).
	srv.Stop()
	srv.Stop()

	// Election after stop must return ErrSchedulerStopped promptly, never hang.
	deadline = time.Now().Add(5 * time.Second)
	gotStopped := false
	for time.Now().Before(deadline) {
		_, err := srv.scheduler.TakeBackend(lcTcpStopContext{})
		if errors.Is(err, scheduler.ErrSchedulerStopped) {
			gotStopped = true
			break
		}
		if err != nil {
			t.Fatalf("unexpected election error after Stop: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !gotStopped {
		t.Fatal("TakeBackend did not return ErrSchedulerStopped after Stop")
	}

	// The listener must be closed: new TCP connects are refused.
	deadline = time.Now().Add(5 * time.Second)
	refused := false
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", bind, time.Second)
		if err != nil {
			refused = true
			break
		}
		c.Close()
		time.Sleep(50 * time.Millisecond)
	}
	if !refused {
		t.Fatal("listener still accepts connections after Stop")
	}
}
