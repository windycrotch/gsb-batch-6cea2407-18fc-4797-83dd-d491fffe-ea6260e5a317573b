package main

import (
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hs-server/internal/game"
	"hs-server/internal/mobileproto"
	"hs-server/internal/session"
)

// sgwWaitFor 轮询条件直到成立或超时。
func sgwWaitFor(t *testing.T, cond func() bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatal("等待条件超时")
	}
}

// ---- net.Pipe 直驱 serve 的轻量 harness ----

type sgwPipeHandle struct {
	client net.Conn
	done   chan struct{}
}

// sgwStartPipeServe 在一对 net.Pipe 上启动完整 serve 生命周期（短超时）。
func sgwStartPipeServe(t *testing.T, mgr *session.Manager, svc *game.Service, idle, writeTO time.Duration) *sgwPipeHandle {
	t.Helper()
	server, client := net.Pipe()
	h := &sgwPipeHandle{client: client, done: make(chan struct{})}
	go func() {
		serveWithTimeouts(server, mgr, svc, nil, 1<<20, idle, writeTO)
		close(h.done)
	}()
	t.Cleanup(func() { _ = client.Close() })
	return h
}

func (h *sgwPipeHandle) waitDone(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-h.done:
	case <-time.After(timeout):
		t.Fatal("serve 在预期时间内没有退出")
	}
}

// sgwFailWriteConn 让所有 Write 立即失败，确定性覆盖写失败清理路径。
type sgwFailWriteConn struct {
	net.Conn
}

var sgwErrSimWrite = errors.New("simulated write failure")

func (c *sgwFailWriteConn) Write([]byte) (int, error) { return 0, sgwErrSimWrite }

// sgwBlockingWriteConn 的 Write 阻塞到 serve 设置的写截止时间，
// 用于验证写阻塞期间名额仍占用、超时后必然释放。
type sgwBlockingWriteConn struct {
	net.Conn
	mu       sync.Mutex
	deadline time.Time
	started  chan struct{}
	once     sync.Once
}

func (c *sgwBlockingWriteConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *sgwBlockingWriteConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	c.mu.Lock()
	d := c.deadline
	c.mu.Unlock()
	timer := time.NewTimer(time.Until(d))
	defer timer.Stop()
	<-timer.C
	return 0, errors.New("simulated write deadline exceeded")
}

// ---- 真实 TCP 监听 harness（A1 并发拒绝 / A9 生产入口形态） ----

type sgwGateListener struct {
	ln      net.Listener
	mgr     *session.Manager
	svc     *game.Service
	idle    time.Duration
	writeTO time.Duration
	wg      sync.WaitGroup
}

func sgwStartGateListener(t *testing.T, mgr *session.Manager, svc *game.Service, idle, writeTO time.Duration) *sgwGateListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &sgwGateListener{ln: ln, mgr: mgr, svc: svc, idle: idle, writeTO: writeTO}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			h.wg.Add(1)
			go func(c net.Conn) {
				defer h.wg.Done()
				serveWithTimeouts(c, mgr, svc, nil, 1<<20, h.idle, h.writeTO)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		h.wg.Wait()
	})
	return h
}

func (h *sgwGateListener) addr() string { return h.ln.Addr().String() }

func sgwDialGate(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("拨号 %s 失败: %v", addr, err)
	}
	return c
}

// TestGatewayCapacityRejectsExcessWithoutHandshake 覆盖 A1：
// 并发建立超过上限的连接时，成功会话数恰为上限；超额连接被关闭且收不到
// seed_reply（名额申请先于握手，拒绝路径不读不写）。
func TestGatewayCapacityRejectsExcessWithoutHandshake(t *testing.T) {
	svc := testService(t)
	const capN = 3
	mgr := session.NewManager(capN)
	h := sgwStartGateListener(t, mgr, svc, 30*time.Second, 5*time.Second)

	holders := make([]net.Conn, capN)
	for i := range holders {
		holders[i] = sgwDialGate(t, h.addr())
	}
	sgwWaitFor(t, func() bool { return mgr.Len() == capN }, 2*time.Second)

	const extra = 6
	extraConns := make([]net.Conn, 0, extra)
	seedWire := frame(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
	for i := 0; i < extra; i++ {
		c := sgwDialGate(t, h.addr())
		extraConns = append(extraConns, c)
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		// 即使客户端主动发起握手，被拒服务端也不会读取或回复。
		_, _ = c.Write(seedWire)
	}
	sgwWaitFor(t, func() bool { return mgr.Stats().Rejected >= extra }, 2*time.Second)

	st := mgr.Stats()
	if st.Active != capN || st.Capacity != capN || st.Rejected != extra {
		t.Fatalf("拒绝后计数异常: %+v", st)
	}
	for i, c := range extraConns {
		buf := make([]byte, 128)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := c.Read(buf)
		if n > 0 {
			t.Fatalf("超额连接 %d 收到 %d 字节数据，说明进入了握手/业务", i, n)
		}
		if err == nil {
			t.Fatalf("超额连接 %d 未被关闭", i)
		}
		_ = c.Close()
	}

	for _, c := range holders {
		_ = c.Close()
	}
	sgwWaitFor(t, func() bool { return mgr.Len() == 0 }, 3*time.Second)
	st = mgr.Stats()
	if st.Acquired != capN || st.Released != capN || st.Rejected != extra {
		t.Fatalf("全部断开后账目异常: %+v", st)
	}
}

// TestGatewaySessionReleasedOnFourExitPaths 覆盖 A2：
// 读超时、写失败、解码错误、客户端主动关闭四种结束方式都必须归还名额，
// 计数回到 0 且账目守恒。
func TestGatewaySessionReleasedOnFourExitPaths(t *testing.T) {
	t.Run("read_timeout", func(t *testing.T) {
		mgr := session.NewManager(4)
		h := sgwStartPipeServe(t, mgr, testService(t), 150*time.Millisecond, time.Second)
		// 不发送任何字节：首个读截止时间到达即结束。
		h.waitDone(t, 2*time.Second)
		if mgr.Len() != 0 {
			t.Fatalf("读超时后名额未归还: Len=%d", mgr.Len())
		}
		if st := mgr.Stats(); st.Acquired != 1 || st.Released != 1 {
			t.Fatalf("账目异常: %+v", st)
		}
	})

	t.Run("client_active_close", func(t *testing.T) {
		mgr := session.NewManager(4)
		h := sgwStartPipeServe(t, mgr, testService(t), 5*time.Second, time.Second)
		if err := h.client.Close(); err != nil {
			t.Fatal(err)
		}
		h.waitDone(t, 2*time.Second)
		if mgr.Len() != 0 {
			t.Fatalf("客户端关闭后名额未归还: Len=%d", mgr.Len())
		}
	})

	t.Run("decode_error", func(t *testing.T) {
		mgr := session.NewManager(4)
		h := sgwStartPipeServe(t, mgr, testService(t), 5*time.Second, time.Second)
		// 4 字节长度=0（total<2）+ 2 字节命令，Decoders 立即判 ErrInvalidFrame。
		if _, err := h.client.Write([]byte{0, 0, 0, 0, 0, 0}); err != nil {
			t.Fatal(err)
		}
		h.waitDone(t, 2*time.Second)
		if mgr.Len() != 0 {
			t.Fatalf("解码错误后名额未归还: Len=%d", mgr.Len())
		}
	})

	t.Run("write_failure", func(t *testing.T) {
		mgr := session.NewManager(4)
		server, client := net.Pipe()
		done := make(chan struct{})
		fc := &sgwFailWriteConn{Conn: server}
		go func() {
			serveWithTimeouts(fc, mgr, testService(t), nil, 1<<20, 5*time.Second, time.Second)
			close(done)
		}()
		t.Cleanup(func() { _ = client.Close() })
		wire := frame(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
		if _, err := client.Write(wire); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("写失败后 serve 未退出")
		}
		if mgr.Len() != 0 {
			t.Fatalf("写失败后名额未归还: Len=%d", mgr.Len())
		}
		if st := mgr.Stats(); st.Released != 1 {
			t.Fatalf("写失败归还计数异常: %+v", st)
		}
	})
}

// TestGatewayIdleReapingKeepsActiveConnection 覆盖 A4 的端到端形态：
// 一条连接持续发送完整帧并应答（持续 Touch/续期），另一条静默超过空闲期限；
// 静默连接被回收且名额释放，活跃连接保留并继续服务。
func TestGatewayIdleReapingKeepsActiveConnection(t *testing.T) {
	mgr := session.NewManager(2)
	svc := testService(t)
	const idle = 250 * time.Millisecond

	activeServer, activeClient := net.Pipe()
	silentServer, silentClient := net.Pipe()
	activeDone := make(chan struct{})
	silentDone := make(chan struct{})
	go func() {
		serveWithTimeouts(activeServer, mgr, svc, nil, 1<<20, idle, time.Second)
		close(activeDone)
	}()
	go func() {
		serveWithTimeouts(silentServer, mgr, svc, nil, 1<<20, idle, time.Second)
		close(silentDone)
	}()
	defer activeClient.Close()
	defer silentClient.Close()

	seedWire := frame(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
	for i := 0; i < 4; i++ {
		if i > 0 {
			time.Sleep(120 * time.Millisecond)
		}
		_ = activeClient.SetDeadline(time.Now().Add(time.Second))
		if _, err := activeClient.Write(seedWire); err != nil {
			t.Fatalf("活跃连接第 %d 轮写入失败: %v", i, err)
		}
		buf := make([]byte, 128)
		if _, err := activeClient.Read(buf); err != nil {
			t.Fatalf("活跃连接第 %d 轮未收到应答: %v", i, err)
		}
	}

	select {
	case <-silentDone:
	case <-time.After(2 * time.Second):
		t.Fatal("静默连接未在空闲期限后被回收")
	}
	if mgr.Len() != 1 {
		t.Fatalf("静默回收后在线数=%d，期望 1（活跃连接必须保留）", mgr.Len())
	}

	// 活跃连接在静默连接回收后仍可正常握手往返。
	_ = activeClient.SetDeadline(time.Now().Add(time.Second))
	if _, err := activeClient.Write(seedWire); err != nil {
		t.Fatalf("活跃连接在同伴回收后写入失败: %v", err)
	}
	buf := make([]byte, 128)
	if _, err := activeClient.Read(buf); err != nil {
		t.Fatalf("活跃连接在同伴回收后无应答: %v", err)
	}
	_ = activeClient.Close()
	select {
	case <-activeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("活跃连接关闭后 serve 未退出")
	}
	sgwWaitFor(t, func() bool { return mgr.Len() == 0 }, time.Second)
}

// TestGatewayPartialFrameSlowTransferTimesOut 覆盖 A7：
// 发送不完整帧后停止（或慢速补发字节）不能延长连接；空闲期限后连接被关闭、
// 名额归还。
func TestGatewayPartialFrameSlowTransferTimesOut(t *testing.T) {
	cases := []struct {
		name    string
		partial []byte
		trickle bool
	}{
		{name: "short_header_trickle", partial: []byte{1, 2, 3}, trickle: true},
		{name: "declared_large_payload", partial: []byte{0x64, 0, 0, 0, 0, 0}, trickle: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := session.NewManager(2)
			server, client := net.Pipe()
			done := make(chan struct{})
			go func() {
				serveWithTimeouts(server, mgr, testService(t), nil, 1<<20, 250*time.Millisecond, time.Second)
				close(done)
			}()
			defer client.Close()

			if _, err := client.Write(tc.partial); err != nil {
				t.Fatal(err)
			}
			if tc.trickle {
				// 慢速补发两个字节（总计仍不足 6 字节帧头），不得重置空闲截止。
				for _, b := range []byte{4, 5} {
					time.Sleep(100 * time.Millisecond)
					_, _ = client.Write([]byte{b})
				}
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("半帧慢速传输未在空闲期限后关闭")
			}
			if mgr.Len() != 0 {
				t.Fatalf("半帧连接结束后名额未归还: Len=%d", mgr.Len())
			}
		})
	}
}

// TestGatewayWriteBlockHoldsSlotUntilWriteDeadline 覆盖写阻塞：
// 对端停止读取导致 Write 阻塞时，名额在阻塞期间保持占用（不泄漏也不误放），
// 写截止时间到达后 serve 退出并归还。
func TestGatewayWriteBlockHoldsSlotUntilWriteDeadline(t *testing.T) {
	mgr := session.NewManager(2)
	server, client := net.Pipe()
	bw := &sgwBlockingWriteConn{Conn: server, started: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		serveWithTimeouts(bw, mgr, testService(t), nil, 1<<20, 5*time.Second, 250*time.Millisecond)
		close(done)
	}()
	defer client.Close()

	wire := frame(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
	if _, err := client.Write(wire); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bw.started:
	case <-time.After(time.Second):
		t.Fatal("写阻塞未发生")
	}
	if mgr.Len() != 1 {
		t.Fatalf("写阻塞期间在线数=%d，期望 1（名额不得提前释放）", mgr.Len())
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("写超时后 serve 未退出")
	}
	if mgr.Len() != 0 {
		t.Fatalf("写超时后名额未归还: Len=%d", mgr.Len())
	}
}

// TestGatewayObservabilityEndpoints 验证调试处理器暴露的会话计数与角色绑定
// 观察端点可通过 HTTP 读取（仅回环）。
func TestGatewayObservabilityEndpoints(t *testing.T) {
	svc := testService(t)
	mgr := session.NewManager(2)
	lease, err := mgr.Acquire("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	h := game.DebugHandlerWithGateway(svc, mgr, 2)
	srv := httptest.NewServer(h)
	defer srv.Close()

	get := func(path string) string {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = "127.0.0.1:40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s 状态码=%d body=%s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	body := get("/debug/gateway/sessions")
	if !strings.Contains(body, `"active":1`) || !strings.Contains(body, `"capacity":2`) {
		t.Fatalf("会话计数端点内容不符: %s", body)
	}
	body = get("/debug/gateway/bindings")
	if !strings.Contains(body, `"bindings"`) || !strings.Contains(body, `"stats"`) {
		t.Fatalf("角色绑定端点内容不符: %s", body)
	}
	// 非回环地址必须被外层守卫拒绝。
	req := httptest.NewRequest("GET", "/debug/gateway/sessions", nil)
	req.RemoteAddr = "8.8.8.8:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("非回环访问应 403，实际 %d", rec.Code)
	}
}

// TestGatewayConnectDisconnectStressNoLeak 覆盖 A9 的生产形态：
// 以小上限启动真实 TCP 入口，多轮建立满额连接、完成握手首帧往返后全部断开，
// 并持续混入超额连接。压测后在线数归零、申请/归还账目守恒，拒绝计数可观察。
func TestGatewayConnectDisconnectStressNoLeak(t *testing.T) {
	const capN = 8
	const rounds = 20
	mgr := session.NewManager(capN)
	svc := testService(t)
	h := sgwStartGateListener(t, mgr, svc, 10*time.Second, 2*time.Second)
	seedWire := frame(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})

	for round := 0; round < rounds; round++ {
		conns := make([]net.Conn, capN)
		for i := range conns {
			conns[i] = sgwDialGate(t, h.addr())
		}
		sgwWaitFor(t, func() bool { return mgr.Len() == capN }, 2*time.Second)

		// 每个连接完成一次 seed 往返，验证压力下正常握手路径可用。
		var wg sync.WaitGroup
		for _, c := range conns {
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				if _, err := c.Write(seedWire); err != nil {
					return
				}
				buf := make([]byte, 128)
				_, _ = c.Read(buf)
			}(c)
		}
		wg.Wait()

		// 每轮再打入 4 个超额连接：应被直接关闭，不影响满额持有者。
		var rejectedWg sync.WaitGroup
		for i := 0; i < 4; i++ {
			rejectedWg.Add(1)
			go func() {
				defer rejectedWg.Done()
				c, err := net.DialTimeout("tcp", h.addr(), 2*time.Second)
				if err != nil {
					return
				}
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 64)
				_, _ = c.Read(buf)
			}()
		}
		rejectedWg.Wait()
		if st := mgr.Stats(); st.Active > capN {
			t.Fatalf("第 %d 轮在线数 %d 超过上限", round, st.Active)
		}

		for _, c := range conns {
			_ = c.Close()
		}
		sgwWaitFor(t, func() bool { return mgr.Len() == 0 }, 3*time.Second)
	}

	st := mgr.Stats()
	if st.Active != 0 {
		t.Fatalf("压测结束仍有在线会话: %+v", st)
	}
	if st.Acquired != int64(rounds*capN) {
		t.Fatalf("累计申请=%d，期望 %d", st.Acquired, rounds*capN)
	}
	if st.Released != st.Acquired {
		t.Fatalf("归还 %d 与申请 %d 不守恒（泄漏）", st.Released, st.Acquired)
	}
	if st.Rejected != int64(rounds*4) {
		t.Fatalf("累计拒绝=%d，期望 %d", st.Rejected, rounds*4)
	}
}
