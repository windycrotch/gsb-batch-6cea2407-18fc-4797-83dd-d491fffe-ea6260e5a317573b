package game

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"
)

// sgwBindingRecorder 收集绑定事件，供“恰好一次”断言。
type sgwBindingRecorder struct {
	mu     sync.Mutex
	events []BindingEvent
}

func (r *sgwBindingRecorder) listener() BindingListener {
	return func(ev BindingEvent) {
		r.mu.Lock()
		r.events = append(r.events, ev)
		r.mu.Unlock()
	}
}

func (r *sgwBindingRecorder) snapshot() []BindingEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]BindingEvent(nil), r.events...)
}

func (r *sgwBindingRecorder) countKind(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// sgwLoginBound 走与网关一致的 quick_login → BecomePlayer 序列，
// 返回已绑定角色的连接与角色键。
func sgwLoginBound(t *testing.T, s *Service, sessionID, device string) (*Connection, string) {
	t.Helper()
	ctx := context.Background()
	c := NewConnection()
	c.SetSessionID(sessionID)
	c.SetDeviceID(device)
	if _, err := s.Handle(ctx, c, "quick_login", rawArgs(ClientInfo{
		Hostnum: 10001, Account: "local", Password: "pw",
		HotfixIndex: 0, ConnType: 0,
	})); err != nil {
		t.Fatalf("quick_login 失败: %v", err)
	}
	if _, err := s.BecomePlayer(c); err != nil {
		t.Fatalf("BecomePlayer 失败: %v", err)
	}
	av, ok := c.SelectedAvatar()
	if !ok || len(av.OID) != 12 {
		t.Fatal("登录后未选出有效角色")
	}
	return c, RoleKeyOfOID(av.OID)
}

// TestRoleBindingUnbindExactlyOnceOnDetach 覆盖 A5：
// 登录绑定的连接断开时，业务层恰好收到一次 unbind，角色当前状态回到未绑定；
// 重复 Detach（模拟 defer 与显式清理叠加）不再产生通知。
func TestRoleBindingUnbindExactlyOnceOnDetach(t *testing.T) {
	s := fixture(t)
	rec := &sgwBindingRecorder{}
	unsub := s.AddBindingListener(rec.listener())
	defer unsub()

	c, roleKey := sgwLoginBound(t, s, "sess-A", "设备甲")

	view, ok := s.CurrentRoleBinding(roleKey)
	if !ok {
		t.Fatal("登录后角色绑定不可观察")
	}
	if view.ConnID != "sess-A" || view.Generation != 1 {
		t.Fatalf("初始绑定身份/世代错误: %+v", view)
	}
	if rec.countKind(BindingEventBind) != 1 {
		t.Fatalf("应恰好 1 次 bind 事件，实际 %d: %+v", rec.countKind(BindingEventBind), rec.snapshot())
	}

	// 连接结束：Detach 是网关 defer 的唯一清理入口。
	s.Detach(c)

	events := rec.snapshot()
	var unbinds []BindingEvent
	for _, ev := range events {
		if ev.Kind == BindingEventUnbind {
			unbinds = append(unbinds, ev)
		}
	}
	if len(unbinds) != 1 {
		t.Fatalf("解绑通知必须恰好一次，实际 %d: %+v", len(unbinds), events)
	}
	u := unbinds[0]
	if u.RoleKey != roleKey || u.ConnID != "sess-A" || u.Generation != 1 {
		t.Fatalf("解绑事件身份不匹配: %+v", u)
	}
	if u.Superseded || u.RoleStillBound {
		t.Fatalf("唯一连接解绑不应标记接管/仍绑定: %+v", u)
	}
	if _, ok := s.CurrentRoleBinding(roleKey); ok {
		t.Fatal("解绑后角色状态应回到未绑定")
	}
	if got := s.RoleBindings(); len(got) != 0 {
		t.Fatalf("绑定表应为空，实际 %+v", got)
	}
	if st := s.BindingStats(); st.Unbinds != 1 || st.Active != 0 {
		t.Fatalf("绑定计数异常: %+v", st)
	}
	if c.Phase() != Closed {
		t.Fatalf("Detach 后连接阶段应为 Closed，实际 %s", c.Phase())
	}

	// 重复清理（例如未来代码路径再次调用 Detach）必须幂等。
	s.Detach(c)
	s.Detach(c)
	if rec.countKind(BindingEventUnbind) != 1 {
		t.Fatalf("重复 Detach 产生了重复解绑通知: %+v", rec.snapshot())
	}
}

// TestRoleReconnectTakeoverLateDetach 覆盖 A6：
// 旧连接 A 已登录；同角色从新连接 B 重连并接管（世代+1）；
// 此后 A 的迟到 Detach 只能发出 A 自己的 superseded 解绑事件，
// 不得清除 B 的当前绑定，也不得把 B 从在线集合移除；B 业务仍正常。
func TestRoleReconnectTakeoverLateDetach(t *testing.T) {
	ctx := context.Background()
	s := fixture(t)
	rec := &sgwBindingRecorder{}
	unsub := s.AddBindingListener(rec.listener())
	defer unsub()

	cA, roleKey := sgwLoginBound(t, s, "sess-A", "设备甲")
	av, _ := cA.SelectedAvatar()
	oid := append([]byte(nil), av.OID...)

	// 客户端收尾提交重连凭证（与 gate 的 set_reconnect_auth_msg 一致）。
	if _, err := s.Handle(ctx, cA, "set_reconnect_auth_msg", rawArgs("takeover-token")); err != nil {
		t.Fatalf("保存重连凭证失败: %v", err)
	}

	// 新连接 B 用同一角色、同一设备、同一凭证重连。
	cB := NewConnection()
	cB.SetSessionID("sess-B")
	got, replay, err := s.Resume(ctx, cB, oid, "设备甲", []byte("takeover-token"))
	if err != nil {
		t.Fatalf("新连接重连失败: %v", err)
	}
	if !sgwEqualBytes(got.OID, oid) || cB.Phase() != Playing {
		t.Fatalf("重连未恢复角色/阶段: oid=%x phase=%s", got.OID, cB.Phase())
	}
	if len(replay) != 0 {
		t.Fatalf("无战斗会话不应有重放: %d 帧", len(replay))
	}

	// B 接管：当前绑定指向 B、世代 2、标记 takeover。
	view, ok := s.CurrentRoleBinding(roleKey)
	if !ok {
		t.Fatal("接管后角色绑定缺失")
	}
	if view.ConnID != "sess-B" || view.Generation != 2 || !view.TakenOver {
		t.Fatalf("新连接未有效接管: %+v", view)
	}
	// 在线集合中 A、B 两条连接都在（同角色多连接集合语义不变）。
	s.onlineMu.Lock()
	onlineSet := s.online[roleKey]
	hasA, hasB := onlineSet[cA], onlineSet[cB]
	setLen := len(onlineSet)
	s.onlineMu.Unlock()
	if !hasA || !hasB || setLen != 2 {
		t.Fatalf("重连后在线集合应为 {A,B}，len=%d hasA=%v hasB=%v", setLen, hasA, hasB)
	}
	if rec.countKind(BindingEventBind) != 2 {
		t.Fatalf("应有 A、B 两次绑定事件: %+v", rec.snapshot())
	}
	var takeoverEv *BindingEvent
	for i := range rec.events {
		if rec.events[i].Kind == BindingEventBind && rec.events[i].ConnID == "sess-B" {
			takeoverEv = &rec.events[i]
		}
	}
	if takeoverEv == nil || !takeoverEv.TakenOver || takeoverEv.Generation != 2 {
		t.Fatalf("B 的接管绑定事件错误: %+v", takeoverEv)
	}

	// B 的业务在旧连接清理前正常（心跳）。
	if _, err := s.Handle(ctx, cB, "heart_beat", rawArgs(1.5)); err != nil {
		t.Fatalf("接管后新连接业务失败: %v", err)
	}

	// 旧连接 A 的迟到清理终于发生。
	s.Detach(cA)

	// 关键不变量：新连接 B 的角色绑定保持有效。
	view, ok = s.CurrentRoleBinding(roleKey)
	if !ok {
		t.Fatal("旧连接迟到清理误删了新连接的角色绑定")
	}
	if view.ConnID != "sess-B" || view.Generation != 2 {
		t.Fatalf("旧清理改变了新绑定: %+v", view)
	}
	if cB.Phase() != Playing {
		t.Fatalf("新连接阶段被旧清理影响: %s", cB.Phase())
	}
	s.onlineMu.Lock()
	onlineSet = s.online[roleKey]
	_, aStill := onlineSet[cA]
	bStill := onlineSet[cB]
	setLen = len(onlineSet)
	s.onlineMu.Unlock()
	if aStill {
		t.Fatal("旧连接 A 未从在线集合移除")
	}
	if !bStill || setLen != 1 {
		t.Fatalf("旧清理误删新连接记录: setLen=%d bStill=%v", setLen, bStill)
	}
	// A 的解绑通知恰好一次，且语义为“被新世代接管的旧连接解绑”。
	var aUnbinds []BindingEvent
	for _, ev := range rec.snapshot() {
		if ev.Kind == BindingEventUnbind && ev.ConnID == "sess-A" {
			aUnbinds = append(aUnbinds, ev)
		}
	}
	if len(aUnbinds) != 1 {
		t.Fatalf("旧连接 A 应恰好一次解绑通知，实际 %d: %+v", len(aUnbinds), rec.snapshot())
	}
	if !aUnbinds[0].Superseded || !aUnbinds[0].RoleStillBound || aUnbinds[0].Generation != 1 {
		t.Fatalf("A 的迟到解绑事件语义错误: %+v", aUnbinds[0])
	}
	// 重复迟到清理不产生第二条通知。
	s.Detach(cA)
	aUnbindCount := 0
	for _, ev := range rec.snapshot() {
		if ev.Kind == BindingEventUnbind && ev.ConnID == "sess-A" {
			aUnbindCount++
		}
	}
	if aUnbindCount != 1 {
		t.Fatalf("A 重复 Detach 产生重复解绑，计数=%d", aUnbindCount)
	}
	// B 业务在 A 清理后仍正常。
	if _, err := s.Handle(ctx, cB, "heart_beat", rawArgs(2.5)); err != nil {
		t.Fatalf("旧清理后新连接心跳失败: %v", err)
	}

	// 新连接最终断开：此时角色才真正回到未绑定，B 的解绑通知恰好一次。
	s.Detach(cB)
	if _, ok := s.CurrentRoleBinding(roleKey); ok {
		t.Fatal("B 断开后角色应回到未绑定")
	}
	var allUnbinds []BindingEvent
	for _, ev := range rec.snapshot() {
		if ev.Kind == BindingEventUnbind {
			allUnbinds = append(allUnbinds, ev)
		}
	}
	if len(allUnbinds) != 2 {
		t.Fatalf("两条连接各一次解绑，期望共 2 条，实际 %d: %+v", len(allUnbinds), allUnbinds)
	}
	bUnbind := allUnbinds[1]
	if bUnbind.ConnID != "sess-B" || bUnbind.Superseded || bUnbind.RoleStillBound {
		t.Fatalf("B 的最终解绑事件错误: %+v", bUnbind)
	}
	if st := s.BindingStats(); st.Binds != 2 || st.Unbinds != 2 || st.Takeovers != 1 || st.Active != 0 {
		t.Fatalf("绑定统计异常: %+v", st)
	}
}

// TestDetachUnboundConnectionEmitsNoBindingEvent 覆盖未完成登录的连接：
// 断开只做传输/在线清理，不产生角色解绑通知，也不 panic。
func TestDetachUnboundConnectionEmitsNoBindingEvent(t *testing.T) {
	s := fixture(t)
	rec := &sgwBindingRecorder{}
	unsub := s.AddBindingListener(rec.listener())
	defer unsub()
	c := NewConnection() // phase=Connected，从未 quick_login/BecomePlayer
	s.Detach(c)
	s.Detach(c)
	if rec.countKind(BindingEventBind) != 0 || rec.countKind(BindingEventUnbind) != 0 {
		t.Fatalf("未绑定连接不应产生绑定事件: %+v", rec.snapshot())
	}
	if c.Phase() != Closed {
		t.Fatalf("未绑定连接 Detach 后应为 Closed: %s", c.Phase())
	}
}

// TestBindingRegistryConcurrentTakeover 对注册表本身做并发接管/解绑压力测试
// （配合 -race），验证世代匹配与当前绑定不变量。
func TestBindingRegistryConcurrentTakeover(t *testing.T) {
	r := NewBindingRegistry()
	now := time.Now()
	const roles = 8
	var wg sync.WaitGroup
	for role := 0; role < roles; role++ {
		roleKey := RoleKeyOfOID([]byte{byte(role + 1), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
		for conn := 0; conn < 16; conn++ {
			wg.Add(1)
			go func(roleKey string, conn int) {
				defer wg.Done()
				connID := "c-" + roleKey + "-" + strconv.Itoa(conn)
				v := r.Bind(roleKey, []byte(roleKey), connID, "dev", now, BindingReasonLogin)
				// 每个连接稍后以自己的世代解绑；若已被接管则事件标记 superseded。
				ev, cleared := r.UnbindConnection(roleKey, connID, v.Generation, now.Add(time.Second), BindingReasonDisconnect)
				if ev.ConnID != connID || ev.Generation != v.Generation {
					t.Errorf("事件身份错配: %+v vs view %+v", ev, v)
				}
				_ = cleared
			}(roleKey, conn)
		}
	}
	wg.Wait()
	st := r.Stats()
	if st.Binds != int64(roles*16) || st.Unbinds != int64(roles*16) {
		t.Fatalf("事件计数不符: %+v", st)
	}
	// 所有连接都已解绑自己的世代；最终每个角色要么无绑定，要么停在最后绑定者
	// 被其自身解绑清除（最后一个 Unbind 与最后一个 Bind 同世代，必清除）。
	if len(r.Snapshot()) != 0 {
		t.Fatalf("并发结束后应无当前绑定，实际 %+v", r.Snapshot())
	}
}

func sgwEqualBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
