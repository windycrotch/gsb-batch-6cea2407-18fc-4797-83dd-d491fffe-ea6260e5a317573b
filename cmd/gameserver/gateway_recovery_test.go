package main

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hs-server/internal/game"
	"hs-server/internal/mobileproto"
	"hs-server/internal/session"
)

// sgwRecorder 是包 main 测试用的角色绑定事件收集器。
type sgwRecorder struct {
	mu     sync.Mutex
	events []game.BindingEvent
}

func (r *sgwRecorder) listener() game.BindingListener {
	return func(ev game.BindingEvent) {
		r.mu.Lock()
		r.events = append(r.events, ev)
		r.mu.Unlock()
	}
}

func (r *sgwRecorder) snapshot() []game.BindingEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]game.BindingEvent(nil), r.events...)
}

func (r *sgwRecorder) waitEvent(t *testing.T, pred func(game.BindingEvent) bool, timeout time.Duration) game.BindingEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		for _, ev := range r.events {
			if pred(ev) {
				r.mu.Unlock()
				return ev
			}
		}
		r.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待角色绑定事件超时")
	return game.BindingEvent{}
}

func (r *sgwRecorder) unbindCountFor(connID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.events {
		if ev.Kind == game.BindingEventUnbind && ev.ConnID == connID {
			n++
		}
	}
	return n
}

// sgwGateClient 是驱动 serveWithTimeouts 的最小协议客户端：
// session_key 前明文，之后双向 RC4（与服务端 gate 的连续流状态对齐）；
// 密钥交换完成后启动后台读循环持续排空，避免服务端时钟推送因无人读取而写阻塞。
type sgwGateClient struct {
	c         net.Conn
	enc, dec  *rc4
	cryptoOn  atomic.Bool
	mu        sync.Mutex
	rbuf      []byte
	queue     []mobileproto.Frame
	bgStarted bool
}

func sgwNewGateClient(c net.Conn) *sgwGateClient { return &sgwGateClient{c: c} }

func (cl *sgwGateClient) send(t *testing.T, f mobileproto.Frame) {
	t.Helper()
	wire, err := mobileproto.Encode(f, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if cl.enc != nil {
		enc := make([]byte, len(wire))
		cl.enc.xor(enc, wire)
		wire = enc
	}
	_ = cl.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := cl.c.Write(wire); err != nil {
		t.Fatalf("客户端发送命令 %d 失败: %v", f.Command, err)
	}
}

// enableCrypto 在 session_key 明文帧发出后、读取 session_key_ok 前启用，
// 与服务端“处理 session_key 时初始化双向 RC4”的时序对齐（net.Pipe  rendezvous
// 保证 OK 帧在客户端开始读取后才会写出）。
func (cl *sgwGateClient) enableCrypto(key []byte) {
	cl.enc = newRC4(key)
	cl.dec = newRC4(key)
	cl.cryptoOn.Store(true)
}

func (cl *sgwGateClient) pump() error {
	_ = cl.c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, 32*1024)
	n, err := cl.c.Read(buf)
	if n > 0 {
		chunk := buf[:n]
		if cl.cryptoOn.Load() && cl.dec != nil {
			dec := make([]byte, n)
			cl.dec.xor(dec, chunk)
			chunk = dec
		}
		cl.mu.Lock()
		cl.rbuf = append(cl.rbuf, chunk...)
		for len(cl.rbuf) > 0 {
			f, used, complete, decErr := mobileproto.Decode(cl.rbuf, 1<<20)
			if decErr != nil {
				cl.mu.Unlock()
				return decErr
			}
			if !complete {
				break
			}
			cl.rbuf = cl.rbuf[used:]
			cl.queue = append(cl.queue, f)
		}
		cl.mu.Unlock()
	}
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil
		}
		return err
	}
	return nil
}

func (cl *sgwGateClient) startBackgroundReader() {
	cl.bgStarted = true
	go func() {
		for {
			if err := cl.pump(); err != nil {
				return
			}
		}
	}()
}

// expect 等待指定命令号的帧；后台读循环运行时只轮询队列，否则同步 pump。
func (cl *sgwGateClient) expect(t *testing.T, cmd uint16, timeout time.Duration) mobileproto.Frame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cl.bgStarted {
			cl.mu.Lock()
			for i, f := range cl.queue {
				if f.Command == cmd {
					cl.queue = append(cl.queue[:i], cl.queue[i+1:]...)
					cl.mu.Unlock()
					return f
				}
			}
			cl.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if err := cl.pump(); err != nil {
			t.Fatalf("pump 读取失败: %v", err)
		}
		cl.mu.Lock()
		for i, f := range cl.queue {
			if f.Command == cmd {
				cl.queue = append(cl.queue[:i], cl.queue[i+1:]...)
				cl.mu.Unlock()
				return f
			}
		}
		cl.mu.Unlock()
	}
	t.Fatalf("等待帧命令 %d 超时", cmd)
	return mobileproto.Frame{}
}

// expectPushMethod 等待一个指定方法名的 S→C entity_message 推送，
// 跳过登录批次中其余推送（login_result/时间同步/时钟推送等）。
func (cl *sgwGateClient) expectPushMethod(t *testing.T, method string, timeout time.Duration) mobileproto.Frame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cl.mu.Lock()
		q := cl.queue
		cl.queue = nil
		cl.mu.Unlock()
		for _, f := range q {
			if f.Command != mobileproto.CmdPushEntity {
				continue
			}
			msg, err := mobileproto.DecodeEntityMessage(f.Payload)
			if err == nil && msg.MethodName() == method {
				return f
			}
		}
		if cl.bgStarted {
			time.Sleep(10 * time.Millisecond)
		} else if err := cl.pump(); err != nil {
			t.Fatalf("pump 推送失败: %v", err)
		}
	}
	t.Fatalf("等待推送方法 %q 超时", method)
	return mobileproto.Frame{}
}

func sgwEntityType(t *testing.T, f mobileproto.Frame) string {
	t.Helper()
	fields, err := mobileproto.Fields(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	typeField, ok := mobileproto.First(fields, 2)
	if !ok {
		return ""
	}
	sub, err := mobileproto.Fields(typeField.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	name, ok := mobileproto.First(sub, 1)
	if !ok {
		return ""
	}
	return string(name.Bytes)
}

func sgwEntityID(t *testing.T, f mobileproto.Frame) []byte {
	t.Helper()
	fields, err := mobileproto.Fields(f.Payload)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := mobileproto.First(fields, 3)
	if !ok {
		t.Fatal("create_entity 缺少字段3 id")
	}
	return append([]byte(nil), id.Bytes...)
}

// sgwSendEntityRPC 发送一条 entity_message；paramMap 是客户端参数序号字典，
// 例如 map[string]any{"_0": token}（与真实客户端 bin2='_0' 一致）。
func sgwSendEntityRPC(t *testing.T, cl *sgwGateClient, targetID []byte, method string, paramMap map[string]any) {
	t.Helper()
	params := mobileproto.EncodeMsgpackMap(paramMap)
	cl.send(t, mobileproto.Frame{
		Command: mobileproto.CmdEntityMessage,
		Payload: mobileproto.EncodeEntityMessage(targetID, method, params, true),
	})
}

// sgwStartE2EServe 在 net.Pipe 上启动一条带短超时的真实 serve，返回协议客户端与退出信号。
func sgwStartE2EServe(t *testing.T, mgr *session.Manager, svc *game.Service) (*sgwGateClient, <-chan struct{}) {
	t.Helper()
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		serveWithTimeouts(server, mgr, svc, nil, 1<<20, 15*time.Second, 3*time.Second)
		close(done)
	}()
	cl := sgwNewGateClient(client)
	t.Cleanup(func() { _ = client.Close() })
	return cl, done
}

// sgwFullLoginDev1 走完 seed → session_key → connect_server → quick_login 全链，
// 返回绑定的 Avatar OID。与 TestGateHandshakeAndLogin 的夹具/序列一致。
func sgwFullLoginDev1(t *testing.T, cl *sgwGateClient) []byte {
	t.Helper()
	const key = "0123456789abcdefghij"

	cl.send(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
	cl.expect(t, mobileproto.CmdSeedReply, 2*time.Second)

	sk := mobileproto.AppendField(nil, 2, mobileproto.WireBytes, []byte(key))
	encStr := mobileproto.AppendField(nil, 1, mobileproto.WireBytes, sk)
	cl.send(t, mobileproto.Frame{Command: mobileproto.CmdSessionKey, Payload: encStr})
	cl.enableCrypto([]byte(key))
	cl.expect(t, mobileproto.CmdSessionKeyOK, 2*time.Second)
	cl.startBackgroundReader()

	cl.send(t, mobileproto.Frame{
		Command: mobileproto.CmdConnectServer,
		Payload: mobileproto.AppendVarintField(nil, 2, 0),
	})
	cr := cl.expect(t, mobileproto.CmdConnectReply, 3*time.Second)
	crFields, err := mobileproto.Fields(cr.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if typ, ok := mobileproto.First(crFields, 2); !ok || typ.Varint != 1 {
		t.Fatalf("connect_reply 类型不是 CONNECTED(1): %+v", crFields)
	}
	accountEntity := cl.expect(t, mobileproto.CmdCreateEntity, 3*time.Second)
	if name := sgwEntityType(t, accountEntity); name != "Account" {
		t.Fatalf("首个 create_entity 应为 Account，实际 %q", name)
	}
	accountID := sgwEntityID(t, accountEntity)

	clientInfo := map[string]any{
		"hostnum":        int64(1),
		"account":        "dev1",
		"password":       "pw1",
		"hotfix_index":   int64(0),
		"need_guide_ids": []any{},
		"conn_type":      int64(0),
	}
	params := mobileproto.EncodeMsgpackMap(map[string]any{"_0": clientInfo})
	cl.send(t, mobileproto.Frame{
		Command: mobileproto.CmdEntityMessage,
		Payload: mobileproto.EncodeEntityMessage(accountID, "quick_login", params, true),
	})

	avatarEntity := cl.expect(t, mobileproto.CmdCreateEntity, 5*time.Second)
	if name := sgwEntityType(t, avatarEntity); name != "Avatar" {
		t.Fatalf("登录后 create_entity 应为 Avatar，实际 %q", name)
	}
	return sgwEntityID(t, avatarEntity)
}

// sgwReconnectSameRole 驱动 seed→key→connect_server(type=1) 重连，
// 等待 connect_reply(type=2) 表示接管成功。
func sgwReconnectSameRole(t *testing.T, cl *sgwGateClient, avatarOID []byte, token string) {
	t.Helper()
	const key = "0123456789abcdefghij"
	cl.send(t, mobileproto.Frame{Command: mobileproto.CmdSeedRequest})
	cl.expect(t, mobileproto.CmdSeedReply, 2*time.Second)

	sk := mobileproto.AppendField(nil, 2, mobileproto.WireBytes, []byte(key))
	encStr := mobileproto.AppendField(nil, 1, mobileproto.WireBytes, sk)
	cl.send(t, mobileproto.Frame{Command: mobileproto.CmdSessionKey, Payload: encStr})
	cl.enableCrypto([]byte(key))
	cl.expect(t, mobileproto.CmdSessionKeyOK, 2*time.Second)
	cl.startBackgroundReader()

	payload := mobileproto.AppendVarintField(nil, 2, 1) // type=RE_CONNECTION
	payload = mobileproto.AppendField(payload, 4, mobileproto.WireBytes, avatarOID)
	payload = mobileproto.AppendField(payload, 5, mobileproto.WireBytes, []byte(token))
	cl.send(t, mobileproto.Frame{Command: mobileproto.CmdConnectServer, Payload: payload})

	cr := cl.expect(t, mobileproto.CmdConnectReply, 5*time.Second)
	fields, err := mobileproto.Fields(cr.Payload)
	if err != nil {
		t.Fatal(err)
	}
	typ, ok := mobileproto.First(fields, 2)
	if !ok || typ.Varint != 2 {
		t.Fatalf("重连 connect_reply 应为 type=2，实际 %+v（重连被拒绝）", fields)
	}
}

// TestGatewayEndToEndLoginUnbindExactlyOnce 覆盖 A5 的真实传输链路：
// 完整 quick_login 后关闭连接，业务层恰好收到一次解绑通知，
// 会话计数归零、角色绑定回到未绑定，且绑定 ConnID 与名额 ID 可对齐观察。
func TestGatewayEndToEndLoginUnbindExactlyOnce(t *testing.T) {
	svc := testService(t)
	rec := &sgwRecorder{}
	unsub := svc.AddBindingListener(rec.listener())
	defer unsub()

	mgr := session.NewManager(4)
	cl, done := sgwStartE2EServe(t, mgr, svc)
	avatarOID := sgwFullLoginDev1(t, cl)
	roleKey := game.RoleKeyOfOID(avatarOID)

	bindEv := rec.waitEvent(t, func(e game.BindingEvent) bool {
		return e.Kind == game.BindingEventBind
	}, 3*time.Second)
	sessions := mgr.Sessions()
	if len(sessions) != 1 || bindEv.ConnID != sessions[0].ID {
		t.Fatalf("角色绑定 ConnID 与会话名额记录不对齐: bind=%+v sessions=%+v", bindEv, sessions)
	}
	cur, ok := svc.CurrentRoleBinding(roleKey)
	if !ok || cur.ConnID != bindEv.ConnID || cur.Generation != 1 {
		t.Fatalf("登录后角色绑定结果异常: cur=%+v ok=%v", cur, ok)
	}
	if mgr.Len() != 1 {
		t.Fatalf("登录后在线会话数=%d，期望1", mgr.Len())
	}

	// 客户端主动关闭：serve 经 Read EOF/错误退出并执行 defer 清理。
	_ = cl.c.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("客户端关闭后 serve 未退出")
	}

	unbindEv := rec.waitEvent(t, func(e game.BindingEvent) bool {
		return e.Kind == game.BindingEventUnbind && e.ConnID == bindEv.ConnID
	}, 3*time.Second)
	if unbindEv.Superseded || unbindEv.RoleStillBound || unbindEv.Generation != 1 {
		t.Fatalf("唯一连接的解绑事件语义错误: %+v", unbindEv)
	}
	if n := rec.unbindCountFor(bindEv.ConnID); n != 1 {
		t.Fatalf("业务层收到解绑通知 %d 次，期望恰好 1 次", n)
	}
	if _, ok := svc.CurrentRoleBinding(roleKey); ok {
		t.Fatal("连接关闭后角色状态应回到未绑定")
	}
	if mgr.Len() != 0 {
		t.Fatalf("连接关闭后名额未归还: Len=%d", mgr.Len())
	}
	if st := mgr.Stats(); st.Acquired != 1 || st.Released != 1 || st.Rejected != 0 {
		t.Fatalf("会话计数账目异常: %+v", st)
	}
}

// TestGatewayReconnectTakeoverLateCleanupEndToEnd 覆盖 A6 的真实时序：
// A 登录并提交重连凭证；B 用同一角色重连接管（世代+1）；随后 A 的清理才发生。
// A 的迟到解绑不得解除 B 的绑定，B 的业务（心跳）全程可用；B 最终断开时
// 两条连接各产生且仅产生一次解绑通知。
func TestGatewayReconnectTakeoverLateCleanupEndToEnd(t *testing.T) {
	svc := testService(t)
	rec := &sgwRecorder{}
	unsub := svc.AddBindingListener(rec.listener())
	defer unsub()

	mgr := session.NewManager(4)
	clA, doneA := sgwStartE2EServe(t, mgr, svc)
	avatarOID := sgwFullLoginDev1(t, clA)
	roleKey := game.RoleKeyOfOID(avatarOID)
	bindA := rec.waitEvent(t, func(e game.BindingEvent) bool {
		return e.Kind == game.BindingEventBind
	}, 3*time.Second)

	// A 提交重连凭证，等待 on_refresh_login 确认凭证已落库。
	sgwSendEntityRPC(t, clA, avatarOID, "set_reconnect_auth_msg", map[string]any{"_0": "e2e-token"})
	refresh := clA.expectPushMethod(t, "on_refresh_login", 5*time.Second)
	if msg, err := mobileproto.DecodeEntityMessage(refresh.Payload); err != nil || msg.MethodName() != "on_refresh_login" {
		t.Fatalf("重连凭证收尾回包错误: %v %v", msg, err)
	}

	// B 从新连接重连同一角色。
	clB, doneB := sgwStartE2EServe(t, mgr, svc)
	sgwReconnectSameRole(t, clB, avatarOID, "e2e-token")
	bindB := rec.waitEvent(t, func(e game.BindingEvent) bool {
		return e.Kind == game.BindingEventBind && e.ConnID != bindA.ConnID
	}, 3*time.Second)

	if sessions := mgr.Sessions(); len(sessions) != 2 {
		t.Fatalf("重连后应有 2 条会话名额，实际 %d", len(sessions))
	}
	cur, ok := svc.CurrentRoleBinding(roleKey)
	if !ok || cur.ConnID != bindB.ConnID || cur.Generation != 2 || !cur.TakenOver {
		t.Fatalf("新连接未有效接管角色: cur=%+v ok=%v bindB=%+v", cur, ok, bindB)
	}
	if bindB.Generation != 2 || !bindB.TakenOver {
		t.Fatalf("B 的绑定事件未标记接管/世代错误: %+v", bindB)
	}

	// B 接管后立即心跳，业务必须正常应答。
	sgwSendEntityRPC(t, clB, avatarOID, "heart_beat", map[string]any{"_0": 1700000001.25})
	hb := clB.expectPushMethod(t, "heart_beat", 5*time.Second)
	if msg, err := mobileproto.DecodeEntityMessage(hb.Payload); err != nil || msg.MethodName() != "heart_beat" {
		t.Fatalf("接管后 B 心跳失败: %v %v", msg, err)
	}

	// 旧连接 A 此刻才断开（迟到清理晚于 B 绑定）。
	_ = clA.c.Close()
	select {
	case <-doneA:
	case <-time.After(3 * time.Second):
		t.Fatal("旧连接 A serve 未退出")
	}

	aUnbind := rec.waitEvent(t, func(e game.BindingEvent) bool {
		return e.Kind == game.BindingEventUnbind && e.ConnID == bindA.ConnID
	}, 3*time.Second)
	if !aUnbind.Superseded || !aUnbind.RoleStillBound || aUnbind.Generation != bindA.Generation {
		t.Fatalf("A 的迟到解绑事件语义错误: %+v（A 绑定 %+v）", aUnbind, bindA)
	}
	if n := rec.unbindCountFor(bindA.ConnID); n != 1 {
		t.Fatalf("A 的解绑通知次数=%d，期望恰好 1", n)
	}

	// 关键不变量：A 的迟到清理不影响 B 的角色状态与名额。
	cur, ok = svc.CurrentRoleBinding(roleKey)
	if !ok || cur.ConnID != bindB.ConnID || cur.Generation != 2 {
		t.Fatalf("旧连接迟到清理破坏了新连接绑定: cur=%+v ok=%v", cur, ok)
	}
	if mgr.Len() != 1 {
		t.Fatalf("A 清理后在线名额=%d，期望 1（B）", mgr.Len())
	}
	sgwSendEntityRPC(t, clB, avatarOID, "heart_beat", map[string]any{"_0": 1700000002.5})
	hb2 := clB.expectPushMethod(t, "heart_beat", 5*time.Second)
	if msg, err := mobileproto.DecodeEntityMessage(hb2.Payload); err != nil || msg.MethodName() != "heart_beat" {
		t.Fatalf("A 清理后 B 心跳失败: %v %v", msg, err)
	}

	// B 最终断开：角色回到未绑定，B 的解绑恰好一次。
	_ = clB.c.Close()
	select {
	case <-doneB:
	case <-time.After(3 * time.Second):
		t.Fatal("新连接 B serve 未退出")
	}
	bUnbind := rec.waitEvent(t, func(e game.BindingEvent) bool {
		return e.Kind == game.BindingEventUnbind && e.ConnID == bindB.ConnID
	}, 3*time.Second)
	if bUnbind.Superseded || bUnbind.RoleStillBound || bUnbind.Generation != 2 {
		t.Fatalf("B 的最终解绑事件错误: %+v", bUnbind)
	}
	if n := rec.unbindCountFor(bindB.ConnID); n != 1 {
		t.Fatalf("B 的解绑通知次数=%d，期望恰好 1", n)
	}
	if _, ok := svc.CurrentRoleBinding(roleKey); ok {
		t.Fatal("B 断开后角色应回到未绑定")
	}
	if mgr.Len() != 0 {
		t.Fatalf("全部断开后名额未归零: Len=%d", mgr.Len())
	}
	var totalUnbinds int
	for _, ev := range rec.snapshot() {
		if ev.Kind == game.BindingEventUnbind {
			totalUnbinds++
		}
	}
	if totalUnbinds != 2 {
		t.Fatalf("两条连接应共产生 2 次解绑通知，实际 %d: %+v", totalUnbinds, rec.snapshot())
	}
	if st := svc.BindingStats(); st.Binds != 2 || st.Unbinds != 2 || st.Takeovers != 1 || st.Active != 0 {
		t.Fatalf("角色绑定统计异常: %+v", st)
	}
}
