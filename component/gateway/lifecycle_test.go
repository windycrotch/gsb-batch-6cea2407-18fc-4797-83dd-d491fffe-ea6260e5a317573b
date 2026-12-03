package gateway

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/joyparty/nodehub/event"
	"github.com/joyparty/nodehub/internal/mq"
	"github.com/joyparty/nodehub/proto/nh"
	"github.com/oklog/ulid/v2"
	"google.golang.org/grpc/metadata"
)

// memQueue 进程内事件队列，用于在测试中广播集群事件
type memQueue struct {
	mu     sync.Mutex
	topic  string
	subs   map[chan []byte]struct{}
	closed bool
}

func newMemQueue(topic string) *memQueue {
	return &memQueue{
		topic: topic,
		subs:  map[chan []byte]struct{}{},
	}
}

func (q *memQueue) Publish(_ context.Context, payload []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.closed {
		return errors.New("queue closed")
	}

	for ch := range q.subs {
		// 订阅端来不及消费时丢弃，避免发布因为通道满而阻塞
		select {
		case ch <- payload:
		default:
		}
	}
	return nil
}

func (q *memQueue) Subscribe(_ context.Context) (<-chan []byte, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.closed {
		return nil, errors.New("queue closed")
	}

	ch := make(chan []byte, 64)
	q.subs[ch] = struct{}{}
	return ch, nil
}

func (q *memQueue) Topic() string { return q.topic }

func (q *memQueue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.closed {
		return
	}
	q.closed = true
	for ch := range q.subs {
		close(ch)
		delete(q.subs, ch)
	}
}

var _ mq.Queue = (*memQueue)(nil)

// fakeSession 记录发送与关闭操作的测试会话
type fakeSession struct {
	id string

	mu       sync.Mutex
	closed   bool
	sent     []*nh.Reply
	remote   string
	lastRW   time.Time
	metadata metadata.MD

	// onClose 关闭回调，模拟真实传输层在连接关闭后触发 onDisconnect
	onClose func()
}

func newFakeSession(id string) *fakeSession {
	return &fakeSession{
		id:     id,
		remote: "127.0.0.1:1234",
		lastRW: time.Now(),
	}
}

func (s *fakeSession) Type() string { return "fake" }

func (s *fakeSession) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.id
}

func (s *fakeSession) SetID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.id = id
}

func (s *fakeSession) SetMetadata(md metadata.MD) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.metadata = md
}

func (s *fakeSession) MetadataCopy() metadata.MD {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.metadata.Copy()
}

func (s *fakeSession) Recv(*nh.Request) error { return nil }

func (s *fakeSession) Send(reply *nh.Reply) error {
	s.mu.Lock()

	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	s.sent = append(s.sent, reply)
	s.lastRW = time.Now()
	s.mu.Unlock()
	return nil
}

func (s *fakeSession) LocalAddr() string { return "127.0.0.1:9999" }

func (s *fakeSession) RemoteAddr() string { return s.remote }

func (s *fakeSession) LastRWTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.lastRW
}

func (s *fakeSession) Close() error {
	s.mu.Lock()
	alreadyClosed := s.closed
	s.closed = true
	onClose := s.onClose
	s.mu.Unlock()

	// 真实传输层的Recv会因为连接关闭返回io.EOF，进而触发onDisconnect。
	// 测试中通过回调模拟这一行为。
	if !alreadyClosed && onClose != nil {
		onClose()
	}
	return nil
}

func (s *fakeSession) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", s.ID()))
}

func (s *fakeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.closed
}

func (s *fakeSession) sentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.sent)
}

// lifecycleHarness 驱动一个Proxy的会话生命周期
type lifecycleHarness struct {
	t   *testing.T
	p   *Proxy
	bus *event.Bus
}

// newLifecycleHarness 构造测试用Proxy
//
// 只订阅用户连接事件，不启动网络传输层；onConnect/onDisconnect通过公开入口
// 由测试直接驱动。
func newLifecycleHarness(t *testing.T, options ...Option) *lifecycleHarness {
	t.Helper()

	bus := event.NewBus(newMemQueue("nodehub:events"))
	t.Cleanup(bus.Close)

	return newLifecycleHarnessWithBus(t, bus, options...)
}

func newLifecycleHarnessWithBus(t *testing.T, bus *event.Bus, options ...Option) *lifecycleHarness {
	t.Helper()

	h := &lifecycleHarness{t: t, bus: bus}

	opts := append([]Option{
		WithEventBus(bus),
		WithInitializer(func(ctx context.Context, sess Session) (string, metadata.MD, error) {
			// 会话ID就是账号ID，方便在同一个测试中构造不同账号
			return sess.ID(), metadata.MD{}, nil
		}),
		WithStateCleanupDelay(600 * time.Millisecond),
	}, options...)

	h.p = newProxy(ulid.Make(), opts...)
	h.p.listenUserConnected(context.Background())
	return h
}

// connect 模拟一次成功连接
func (h *lifecycleHarness) connect(userID string) *fakeSession {
	h.t.Helper()

	sess := newFakeSession(userID)
	if err := h.p.onConnect(context.Background(), sess); err != nil {
		h.t.Fatalf("onConnect(%s): %v", userID, err)
	}
	return sess
}

// disconnect 模拟连接断开
func (h *lifecycleHarness) disconnect(sess *fakeSession) {
	h.t.Helper()
	h.p.onDisconnect(context.Background(), sess)
}

// publishUserConnected 模拟其它网关发布用户连接事件
func (h *lifecycleHarness) publishUserConnected(gatewayID, userID string) {
	h.t.Helper()

	if err := h.bus.Publish(context.Background(), event.UserConnected{
		GatewayID: gatewayID,
		UserID:    userID,
	}); err != nil {
		h.t.Fatalf("publish user connected: %v", err)
	}
}

// send 通过网关公开的发送入口下发消息
func (h *lifecycleHarness) send(sess Session, code int32) error {
	return h.p.sendToSession(sess, nh.Reply_builder{ServiceCode: 1, Code: code}.Build())
}

// addRoute 直接写入一条状态路由，模拟有状态服务分配
func (h *lifecycleHarness) addRoute(sess Session, serviceCode int32, nodeID ulid.ULID) {
	h.p.stateTable.Store(sess.ID(), serviceCode, nodeID)
}

// waitFor 等待条件成立，超时则测试失败
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for: %s", msg)
}

func TestReconnectKeepsSingleSession(t *testing.T) {
	h := newLifecycleHarness(t)

	first := h.connect("alice")
	if sess, ok := h.p.sessions.Load("alice"); !ok || sess != first {
		t.Fatalf("first session not registered")
	}

	// 同账号第二次连接：旧会话必须被关闭，集合中只保留新会话
	second := h.connect("alice")
	if sess, ok := h.p.sessions.Load("alice"); !ok || sess != second {
		t.Fatalf("new session should replace old one in hub")
	}
	if !first.isClosed() {
		t.Fatalf("old session should be closed on reconnect")
	}

	// 旧会话不能再发送，新会话可以正常发送
	if err := h.send(first, 1); err == nil {
		t.Fatalf("old session should not send after replacement")
	}
	if err := h.send(second, 2); err != nil {
		t.Fatalf("new session should send: %v", err)
	}
	if second.sentCount() != 1 {
		t.Fatalf("new session sent %d messages, expect 1", second.sentCount())
	}

	// 旧连接断开触发的注销流程不能删掉新会话
	h.disconnect(first)
	if sess, ok := h.p.sessions.Load("alice"); !ok || sess != second {
		t.Fatalf("new session should survive old session's disconnect")
	}
	if err := h.send(second, 3); err != nil {
		t.Fatalf("new session should still send after old disconnect: %v", err)
	}
}

func TestDisconnectCleanupAbortsAfterReconnect(t *testing.T) {
	h := newLifecycleHarness(t)

	sess := h.connect("bob")
	nodeID := ulid.Make()
	h.addRoute(sess, 1, nodeID)
	if !h.p.stateTable.HasRouteTo(nodeID) {
		t.Fatalf("route should exist before disconnect")
	}

	h.disconnect(sess)

	// 在清理任务到期之前重连
	reconnected := h.connect("bob")
	if err := h.send(reconnected, 1); err != nil {
		t.Fatalf("reconnected session should send: %v", err)
	}

	// 等待超过清理延迟时间，重连使清理任务被放弃，路由必须保留
	time.Sleep(800 * time.Millisecond)
	if _, exists := h.p.cleanJobs.Load("bob"); exists {
		t.Fatalf("clean job should be cancelled after reconnect")
	}
	if !h.p.stateTable.HasRouteTo(nodeID) {
		t.Fatalf("route must be kept when account reconnected before cleanup deadline")
	}
	if _, ok := h.p.sessions.Load("bob"); !ok {
		t.Fatalf("reconnected session should still be registered")
	}
	if err := h.send(reconnected, 2); err != nil {
		t.Fatalf("reconnected session should send after cleanup deadline: %v", err)
	}
}

func TestDisconnectCleanupRemovesRoute(t *testing.T) {
	h := newLifecycleHarness(t)

	sess := h.connect("carol")
	nodeID := ulid.Make()
	h.addRoute(sess, 1, nodeID)
	h.addRoute(sess, 2, ulid.Make())

	h.disconnect(sess)
	if _, ok := h.p.sessions.Load("carol"); ok {
		t.Fatalf("session should be removed after disconnect")
	}

	// 没有重连，清理到期之后该账号的状态路由必须被移除
	waitFor(t, 3*time.Second, func() bool {
		return h.p.stateTable.RouteCount() == 0
	}, "state routes should be removed after cleanup deadline")

	if h.p.stateTable.HasRouteTo(nodeID) {
		t.Fatalf("route must be removed after cleanup deadline")
	}
}

func TestRemoteGatewayConnectClosesLocalSession(t *testing.T) {
	h := newLifecycleHarness(t)

	local := h.connect("dave")
	nodeID := ulid.Make()
	h.addRoute(local, 1, nodeID)

	// 其它网关发布同账号连接事件
	h.publishUserConnected("other-gateway", "dave")

	waitFor(t, 2*time.Second, func() bool {
		_, ok := h.p.sessions.Load("dave")
		return !ok
	}, "local session should be closed after remote connect event")

	if !local.isClosed() {
		t.Fatalf("local session should be closed")
	}
	if h.p.stateTable.HasRouteTo(nodeID) {
		t.Fatalf("local state route should be cleaned after remote connect event")
	}
	if err := h.send(local, 1); err == nil {
		t.Fatalf("closed local session should not send")
	}
}

func TestStaleRemoteEventDoesNotKillNewLocalSession(t *testing.T) {
	h := newLifecycleHarness(t)

	sess := h.connect("erin")

	// 事件时间早于本地会话建立时间，属于陈旧事件
	staleEventTime := time.Now().Add(-time.Second)
	h.p.closeSessionForRemoteConnect(event.UserConnected{
		GatewayID: "other-gateway",
		UserID:    "erin",
	}, staleEventTime)

	if sess.isClosed() {
		t.Fatalf("stale event should not close the newer local session")
	}
	if _, ok := h.p.sessions.Load("erin"); !ok {
		t.Fatalf("new local session should remain registered")
	}
	if err := h.send(sess, 1); err != nil {
		t.Fatalf("new local session should still send: %v", err)
	}
}

func TestRemoteConnectDoesNotDeleteNewGatewayRoute(t *testing.T) {
	// 两个网关共享同一条事件队列（各自持有独立的事件总线，等价于每个网关
	// 各自订阅消息队列）：用户在A网关重连之后，B网关的旧会话与旧路由会被清理，
	// 但A网关刚建立的新会话与新路由必须保留。
	queue := newMemQueue("nodehub:events")
	busA := event.NewBus(queue)
	busB := event.NewBus(queue)
	ctx := context.Background()
	t.Cleanup(busA.Close)
	t.Cleanup(busB.Close)

	initializer := func(ctx context.Context, sess Session) (string, metadata.MD, error) {
		return "frank", metadata.MD{}, nil
	}

	newGatewayA := newProxy(ulid.Make(),
		WithEventBus(busA),
		WithInitializer(initializer),
		WithStateCleanupDelay(600*time.Millisecond),
	)
	oldGatewayB := newProxy(ulid.Make(),
		WithEventBus(busB),
		WithInitializer(initializer),
		WithStateCleanupDelay(600*time.Millisecond),
	)
	newGatewayA.listenUserConnected(ctx)
	oldGatewayB.listenUserConnected(ctx)

	oldSession := newFakeSession("placeholder")
	if err := oldGatewayB.onConnect(ctx, oldSession); err != nil {
		t.Fatalf("B onConnect: %v", err)
	}
	bNode := ulid.Make()
	oldGatewayB.stateTable.Store("frank", 1, bNode)

	// 模拟真实网络切换的时间差：用户先连接到B，随后才连接到A。
	// 事件时间戳只有微秒精度，同一次测试内两次连接如果落在同一微秒，
	// 就无法判断先后关系，因此这里留出可分辨的间隔。
	time.Sleep(5 * time.Millisecond)

	newSession := newFakeSession("placeholder")
	if err := newGatewayA.onConnect(ctx, newSession); err != nil {
		t.Fatalf("A onConnect: %v", err)
	}
	aNode := ulid.Make()
	newGatewayA.stateTable.Store("frank", 2, aNode)

	// A网关发出的UserConnected事件被B网关收到后，只能清理B上的会话与路由
	waitFor(t, 2*time.Second, func() bool {
		_, ok := oldGatewayB.sessions.Load("frank")
		return !ok
	}, "B should close its session after A's connect event")

	if oldGatewayB.stateTable.HasRouteTo(bNode) {
		t.Fatalf("B state route should be cleaned")
	}
	if !newGatewayA.stateTable.HasRouteTo(aNode) {
		t.Fatalf("A's new state route must not be removed by B's cleanup")
	}
	if _, ok := newGatewayA.sessions.Load("frank"); !ok {
		t.Fatalf("A's new session must remain")
	}
}

func TestCleanNodeConcurrentWithSessionCleanup(t *testing.T) {
	// 节点删除与会话延迟清理并发时，不得留下指向已下线节点的路由
	h := newLifecycleHarness(t)

	sess := h.connect("grace")
	deadNode := ulid.Make()
	h.addRoute(sess, 1, deadNode)

	h.p.stateTable.CleanNode(deadNode)

	// 节点删除之后并发写入的路由不能再出现
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			h.p.stateTable.Store("grace", int32(2+i), deadNode)
		}(i)
	}
	wg.Wait()

	if h.p.stateTable.HasRouteTo(deadNode) {
		t.Fatalf("route to deleted node must not reappear after CleanNode")
	}

	// 会话清理任务到期后也不应让下线节点的路由重新出现
	h.disconnect(sess)
	waitFor(t, 3*time.Second, func() bool {
		return h.p.stateTable.RouteCount() == 0
	}, "state routes should be removed after cleanup")

	if h.p.stateTable.HasRouteTo(deadNode) {
		t.Fatalf("deleted node route must stay absent after cleanup")
	}
}

func TestSessionAliveRequiredForStateRoute(t *testing.T) {
	h := newLifecycleHarness(t)

	sess := h.connect("henry")
	nodeID := ulid.Make()

	h.addRoute(sess, 1, nodeID)
	if !h.p.stateTable.HasRouteTo(nodeID) {
		t.Fatalf("route should be stored while session alive")
	}

	// 注销之后不允许再把路由写回路由表（等待延迟清理完成之后验证，避免与
	// 仍在保留中的旧路由混淆）
	h.disconnect(sess)
	waitFor(t, 3*time.Second, func() bool {
		return h.p.stateTable.RouteCount() == 0
	}, "state routes should be removed after cleanup")

	offlineNode := ulid.Make()
	h.p.stateTable.Store("henry", 2, offlineNode)
	if h.p.stateTable.HasRouteTo(offlineNode) {
		t.Fatalf("no route should be written for an offline session")
	}
}

func TestConcurrentReconnectsKeepOneSession(t *testing.T) {
	h := newLifecycleHarness(t)

	// 多个同账号连接同时到达：只保留最后登记的那一条，其余全部关闭
	sessions := make([]*fakeSession, 8)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range sessions {
		sess := newFakeSession("ivy")
		sessions[i] = sess
		wg.Add(1)
		go func(sess *fakeSession) {
			defer wg.Done()
			<-start
			if err := h.p.onConnect(context.Background(), sess); err != nil {
				t.Errorf("onConnect: %v", err)
			}
		}(sess)
	}
	close(start)
	wg.Wait()

	if _, ok := h.p.sessions.Load("ivy"); !ok {
		t.Fatalf("session should exist after reconnect storm")
	}

	var active *fakeSession
	for i, sess := range sessions {
		if !sess.isClosed() {
			if active != nil {
				t.Fatalf("more than one session remained open after concurrent reconnects")
			}
			active = sess
			sessions[i] = sess
		}
	}
	if active == nil {
		t.Fatalf("no session remained open after concurrent reconnects")
	}

	// 集合中登记的会话必须是唯一仍然可发送的那一条
	if sess, _ := h.p.sessions.Load("ivy"); sess != Session(active) {
		t.Fatalf("registered session differs from the only open session")
	}
	if err := h.send(active, 1); err != nil {
		t.Fatalf("surviving session should send: %v", err)
	}

	for _, sess := range sessions {
		if sess != active {
			if err := h.send(sess, 2); err == nil {
				t.Fatalf("replaced session should not send")
			}
		}
	}
}

func TestOldDisconnectDoesNotRemoveNewSessionRoute(t *testing.T) {
	h := newLifecycleHarness(t)

	first := h.connect("jack")
	h.disconnect(first)

	second := h.connect("jack")
	nodeID := ulid.Make()
	h.addRoute(second, 1, nodeID)

	// 等待超过清理延迟，旧清理任务必须被放弃
	time.Sleep(800 * time.Millisecond)

	if !h.p.stateTable.HasRouteTo(nodeID) {
		t.Fatalf("new session's route must survive old cleanup job")
	}
	if _, ok := h.p.sessions.Load("jack"); !ok {
		t.Fatalf("new session must remain registered")
	}
	if err := h.send(second, 1); err != nil {
		t.Fatalf("new session should send: %v", err)
	}
}

func TestGRPCSendReplyOnlyReachesCurrentSession(t *testing.T) {
	// 通过网关 gRPC 管理接口的公开下行入口验证：同账号重连之后，下行消息
	// 只会送达当前登记的会话，不会落到已经被替换掉的旧会话上
	h := newLifecycleHarness(t)

	first := h.connect("kate")
	second := h.connect("kate")

	svc := h.p.NewGRPCService()

	// 被替换掉的旧会话直接发送会失败
	if err := h.send(first, 1); err == nil {
		t.Fatalf("send to replaced session should fail")
	}

	// 通过 gRPC 入口按账号发送，只会送达当前会话
	resp, err := svc.SendReply(context.Background(), nh.SendReplyRequest_builder{
		SessionId: "kate",
		Reply:     nh.Reply_builder{ServiceCode: 1, Code: 2}.Build(),
	}.Build())
	if err != nil {
		t.Fatalf("SendReply: %v", err)
	}
	if !resp.GetSuccess() {
		t.Fatalf("send to current session should succeed")
	}
	if second.sentCount() != 1 {
		t.Fatalf("current session should receive exactly one message, got %d", second.sentCount())
	}
	if first.sentCount() != 0 {
		t.Fatalf("replaced session should receive no message, got %d", first.sentCount())
	}
}

func TestSetServiceRouteRejectedForOfflineSession(t *testing.T) {
	// 通过 gRPC 管理接口写入路由时，已经断开的会话不能被写入路由
	h := newLifecycleHarness(t)

	sess := h.connect("liam")
	nodeID := ulid.Make()
	h.disconnect(sess)
	if _, ok := h.p.sessions.Load("liam"); ok {
		t.Fatalf("session should be removed after disconnect")
	}

	svc := h.p.NewGRPCService()
	if _, err := svc.SetServiceRoute(context.Background(), nh.SetServiceRouteRequest_builder{
		SessionId:   "liam",
		ServiceCode: 1,
		NodeId:      nodeID.String(),
	}.Build()); err != nil {
		t.Fatalf("SetServiceRoute: %v", err)
	}

	if h.p.stateTable.HasRouteTo(nodeID) {
		t.Fatalf("route should not be stored for an offline session")
	}
}
