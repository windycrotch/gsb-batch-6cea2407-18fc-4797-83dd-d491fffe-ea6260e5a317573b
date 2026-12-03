package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joyparty/gokit"
	"github.com/joyparty/nodehub/cluster"
	"github.com/joyparty/nodehub/component/rpc"
	"github.com/joyparty/nodehub/event"
	"github.com/joyparty/nodehub/internal/metrics"
	"github.com/joyparty/nodehub/logger"
	"github.com/joyparty/nodehub/proto/nh"
	"github.com/oklog/ulid/v2"
	"github.com/panjf2000/ants/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// WriteTimeout 网络连接写超时时间
var WriteTimeout = 5 * time.Second

// StateCleanupDelay 会话断开之后，延迟清理状态路由的默认时间
//
// 在延迟期间如果同一个账号重新连接，清理任务会被放弃。
const DefaultStateCleanupDelay = 5 * time.Minute

// Session 连接会话
type Session interface {
	Type() string
	ID() string
	SetID(string)
	SetMetadata(metadata.MD)
	MetadataCopy() metadata.MD
	Recv(*nh.Request) error
	Send(*nh.Reply) error
	LocalAddr() string
	RemoteAddr() string
	LastRWTime() time.Time
	Close() error
	LogValue() slog.Value
}

// Proxy 客户端会话运行环境
type Proxy struct {
	nodeID       string
	opts         *Options
	sessions     *SessionHub
	sessionCount *atomic.Int32
	stateTable   *stateTable
	cleanJobs    *gokit.MapOf[string, *stateCleanJob]
	done         chan struct{}

	// connectMu 串行化会话登记、注销与延迟清理任务
	//
	// 同一个账号的"关闭旧会话 -> 登记新会话"必须是一个原子过程，否则旧会话的
	// 清理流程可能在新会话登记之后才执行，把新会话从会话集合里删掉；反过来，
	// 也可能出现旧会话尚未关闭、新会话已经可以收发消息的窗口。
	//
	// 延迟清理任务也需要持有这把锁才能检查会话是否已经重连，保证"检查"与
	// "清理"之间不会被新的连接插入。
	connectMu sync.Mutex

	// connectedAt 记录当前会话的登记时间
	//
	// 只在持有 connectMu 时读写。用于判断收到的跨网关 UserConnected 事件是否
	// 早于本地当前会话，避免事件总线延迟或乱序时，把用户在本地刚建立的新连接
	// 及其状态路由误删。
	connectedAt map[string]time.Time

	// sendMu 保护下行消息与会话替换之间的互斥
	//
	// 发送下行消息时持有读锁，替换会话时持有写锁。这样可以保证在新会话登记
	// 完成之前，旧会话已经没有正在发送中的下行消息；同理，旧会话被替换之后
	// 也不可能再成功发送。
	sendMu sync.RWMutex
}

// stateCleanJob 状态路由延迟清理任务
//
// timer使用time.AfterFunc创建，它的C字段为nil，因此不能通过读取C等待任务结束，
// 取消任务必须依赖任务对象的身份判断。
type stateCleanJob struct {
	userID string
	timer  *time.Timer
}

// stop 停止定时器
//
// 定时器可能已经触发，回调函数会持有connectMu之后检查任务是否仍然是当前任务，
// 因此这里不需要等待回调结束。
func (job *stateCleanJob) stop() {
	if job.timer != nil {
		job.timer.Stop()
	}
}

// NewProxy 构造函数
func NewProxy(nodeID ulid.ULID, opt ...Option) (*Proxy, error) {
	p := newProxy(nodeID, opt...)

	if err := p.opts.Validate(); err != nil {
		return nil, err
	}

	return p, nil
}

// newProxy 构造Proxy，但不做完整配置检查
//
// 会话生命周期逻辑只依赖初始化逻辑与事件总线，测试时可以在缺少网络传输层
// 与主动消息总线的情况下直接驱动 onConnect/onDisconnect。
func newProxy(nodeID ulid.ULID, opt ...Option) *Proxy {
	p := &Proxy{
		nodeID:       nodeID.String(),
		opts:         newOptions(),
		sessions:     newSessionHub(),
		sessionCount: &atomic.Int32{},
		stateTable:   newStateTable(),
		cleanJobs:    gokit.NewMapOf[string, *stateCleanJob](),
		done:         make(chan struct{}),
		connectedAt:  map[string]time.Time{},
	}

	for _, fn := range opt {
		fn(p.opts)
	}

	// 路由表写入之前确认会话仍然在线，避免已经断开或被跨网关事件清理掉的
	// 会话，在清理之后又通过并发执行的请求把路由写回路由表
	p.stateTable.isSessionAlive = func(sessID string) bool {
		_, ok := p.sessions.Load(sessID)
		return ok
	}

	return p
}

// Name 服务名称
func (p *Proxy) Name() string {
	return "proxy"
}

// CompleteNodeEntry 补全节点信息
func (p *Proxy) CompleteNodeEntry(entry *cluster.NodeEntry) {
	p.opts.Transporter.CompleteNodeEntry(entry)
}

// Start 启动服务
func (p *Proxy) Start(ctx context.Context) error {
	p.init(ctx)

	sc, err := p.opts.Transporter.Serve(ctx)
	if err != nil {
		return fmt.Errorf("start transporter, %w", err)
	}

	go func() {
		for {
			select {
			case <-p.done:
				return
			case sess, ok := <-sc:
				if !ok {
					return
				}

				if !p.submitTask(
					func() { p.handleSession(ctx, sess) },
					"handle session", "session", sess,
				) {
					_ = sess.Close()
				}
			}
		}
	}()

	return nil
}

// Stop 停止服务
func (p *Proxy) Stop(ctx context.Context) {
	close(p.done)
	p.sessions.Close()

	if err := p.opts.Transporter.Shutdown(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
		logger.Error("shutdown gateway transporter", "error", err)
	}
}

// NewGRPCService 网关管理服务
func (p *Proxy) NewGRPCService() nh.GatewayServer {
	return &gwService{
		proxy:        p,
		sessionCount: p.sessionCount,
		sessionHub:   p.sessions,
		stateTable:   p.stateTable,
	}
}

// SessionCount 当前会话数量
func (p *Proxy) SessionCount() int {
	return int(p.sessionCount.Load())
}

// SessionHub 会话集合
func (p *Proxy) SessionHub() *SessionHub {
	return p.sessions
}

// listenUserConnected 订阅用户连接事件
//
// 其它网关上有同一账号连接时，关闭本网关上的旧会话并清理其状态路由。
func (p *Proxy) listenUserConnected(ctx context.Context) {
	p.opts.EventBus.Subscribe(ctx, func(ev event.UserConnected, t time.Time) {
		if ev.GatewayID != p.nodeID {
			p.closeSessionForRemoteConnect(ev, t)
		}
	})
}

// listenNodeDeleted 订阅节点删除事件
//
// 节点下线之后，清除所有指向它的状态路由，避免请求被路由到已经下线的节点。
func (p *Proxy) listenNodeDeleted(ctx context.Context) {
	p.opts.Registry.SubscribeDelete(ctx, func(entry cluster.NodeEntry) {
		p.stateTable.CleanNode(entry.ID)
	})
}

func (p *Proxy) init(ctx context.Context) {
	p.listenUserConnected(ctx)

	// 处理主动下行消息
	wgPool := gokit.NewPoolOf(func() *sync.WaitGroup {
		return &sync.WaitGroup{}
	})

	p.opts.Multicast.Subscribe(ctx, func(msg *nh.Multicast) {
		wg := wgPool.Get()
		defer wgPool.Put(wg)

		submit := ants.Submit
		if p := p.opts.GoPool; p != nil {
			submit = p.Submit
		}

		send := func(sess Session, msg *nh.Multicast) {
			logger.Debug("send multicast",
				"receiver", sess.ID(),
				"service", msg.GetContent().GetServiceCode(),
				"code", msg.GetContent().GetCode(),
				"time", msg.GetTime().AsTime().Format(time.RFC3339),
			)

			wg.Add(1)
			if err := submit(func() {
				defer wg.Done()

				p.sendReply(sess, msg.GetContent())
			}); err != nil {
				wg.Done()

				logger.Error("submit multicast task", "error", err)
			}
		}

		if len(msg.GetReceiver()) > 0 {
			for _, sessID := range msg.GetReceiver() {
				if sess, ok := p.sessions.Load(sessID); ok {
					send(sess, msg)
				}
			}
		} else if msg.GetToEveryone() {
			p.sessions.Range(func(sess Session) bool {
				send(sess, msg)
				return true
			})
		}

		// 一定要确保消息处理完毕以后才结束，否则会导致multicast stream特性不正常
		wg.Wait()
	})

	if p.opts.Registry != nil {
		p.listenNodeDeleted(ctx)
	}

	go p.removeZombie()
}

// Handle 处理客户端连接
func (p *Proxy) handleSession(ctx context.Context, sess Session) {
	defer sess.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	logger.Info("handle connection", "addr", sess.RemoteAddr())
	if err := p.onConnect(ctx, sess); err != nil {
		if !errors.Is(err, io.EOF) {
			logger.Error("initialize connect", "error", err, "addr", sess.RemoteAddr())
		}
		return
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		p.onDisconnect(ctx, sess)
	}()

	p.sessionCount.Add(1)
	defer p.sessionCount.Add(-1)

	metrics.IncrGatewaySession(sess.Type())
	defer metrics.DecrGatewaySession(sess.Type())

	reqC := make(chan *nh.Request)
	defer close(reqC)
	go p.handleRequestStream(ctx, sess, reqC)

	logger.Info("session connected", "session", sess, "gateway", p.nodeID)
	defer logger.Info("session disconnected", "session", sess, "gateway", p.nodeID)

	for {
		select {
		case <-p.done:
			return
		default:
		}

		req := &nh.Request{}

		if err := sess.Recv(req); err != nil {
			if !errors.Is(err, io.EOF) {
				logger.Error("recv request", "error", err, "session", sess)
			}
			return
		}

		if req.GetStream() == "" {
			// 没有指定stream的消息，直接并发处理
			p.submitTask(
				func() { p.handleRequest(ctx, sess, req) },
				"submit request task", "session", sess, "req", req,
			)
		} else {
			select {
			case <-p.done:
				return
			case reqC <- req:
			}
		}
	}
}

func (p *Proxy) handleRequest(ctx context.Context, sess Session, req *nh.Request) {
	var err error

	defer func() {
		if err == nil {
			return
		}

		// 以status.Error()构造的错误，都会被下行通知到客户端
		if s, ok := status.FromError(err); ok {
			if s.Code() == codes.Unknown {
				// unknown错误，不下行详细的错误描述，避免泄露信息到客户端
				s = status.New(codes.Unknown, "unknown error")
			}

			reply, _ := nh.NewReply(int32(nh.ReplyCode_RPC_ERROR), nh.RPCError_builder{
				RequestService: req.GetServiceCode(),
				RequestMethod:  req.GetMethod(),
				Status:         s.Proto(),
			}.Build())
			reply.SetRequestId(req.GetId())
			p.sendReply(sess, reply)
		}
	}()

	var (
		conn   *grpc.ClientConn
		desc   cluster.GRPCServiceDesc
		method string
	)

	logRequest := p.logRequest(sess, req)
	defer func() { logRequest(ctx, conn, desc, method, err) }()

	pass, err := p.opts.RequestInterceptor(ctx, sess, req)
	if err != nil {
		err = fmt.Errorf("request interceptor, %w", err)
		return
	} else if !pass {
		err = errors.New("request interceptor denied")
		return
	}

	desc, ok := p.opts.Registry.GetGRPCDesc(req.GetServiceCode())
	if !ok {
		err = status.Errorf(codes.Unimplemented, "unknown service %d", req.GetServiceCode())
		return
	} else if !desc.Public {
		err = status.Errorf(codes.PermissionDenied, "request private service")
		return
	}

	conn, err = p.getUpstream(sess, req, desc)
	if err != nil {
		return
	}

	md := sess.MetadataCopy()
	md.Set(rpc.MDTransactionID, ulid.Make().String())
	md.Set(rpc.MDSessID, sess.ID())
	md.Set(rpc.MDGateway, p.nodeID)
	ctx = metadata.NewOutgoingContext(ctx, md)

	var cancel context.CancelFunc
	if timemout := p.opts.RequstTimeout; timemout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timemout)
		defer cancel()
	}

	input, err := newEmptyMessage(req.GetData())
	if err != nil {
		err = fmt.Errorf("unmarshal request data, %w", err)
		return
	}

	output := &nh.Reply{}
	method = path.Join(desc.Path, req.GetMethod())
	if err = conn.Invoke(ctx, method, input, output); err != nil {
		// 这里不要用fmt.Errorf()包装，否则fmt.Errorf()会污染status.Status.Message()，导致日志记录不必要的重复内容
		return
	}

	if req.GetNoReply() {
		return
	}

	output.SetRequestId(req.GetId())
	output.SetServiceCode(req.GetServiceCode())

	p.sendReply(sess, output)
}

func (p *Proxy) handleRequestStream(ctx context.Context, sess Session, reqC <-chan *nh.Request) {
	type worker struct {
		C      chan *nh.Request
		Active time.Time
	}

	workers := map[string]*worker{}
	defer func() {
		for _, w := range workers {
			close(w.C)
		}
	}()

	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			for stream, w := range workers {
				if time.Since(w.Active) > 1*time.Minute {
					close(w.C)
					delete(workers, stream)
				}
			}
		case req, ok := <-reqC:
			if !ok {
				return
			}

			w, ok := workers[req.GetStream()]
			if !ok {
				w = &worker{
					C: make(chan *nh.Request, 10),
				}
				workers[req.GetStream()] = w

				go func() {
					for req := range w.C {
						p.handleRequest(ctx, sess, req)
					}
				}()
			}

			select {
			case <-ctx.Done():
				return
			case w.C <- req:
				w.Active = time.Now()
			}
		}
	}
}

func (p *Proxy) onConnect(ctx context.Context, sess Session) error {
	userID, md, err := p.opts.Initializer(ctx, sess)
	if err != nil {
		return fmt.Errorf("deny by initializer, %w", err)
	} else if userID == "" {
		return errors.New("empty userID")
	} else if md == nil {
		md = metadata.MD{}
	}

	sess.SetID(userID)
	sess.SetMetadata(md)

	if err := p.opts.ConnectInterceptor(ctx, sess); err != nil {
		return err
	}

	// 会话登记是一个原子过程：
	//  1. 作废这个账号之前断线时创建的清理任务
	//  2. 先登记新会话，再关闭旧会话
	//
	// 先登记新会话再关闭旧会话的原因：
	//  - 会话关闭会触发旧连接的onDisconnect，旧连接可能在新会话登记之后才执行
	//    注销；注销使用"比较并删除"语义，只会删掉它自己，不会误删新会话。
	//  - 在新会话登记之前，旧会话仍然占用会话集合中的位置，任何时刻同一个账号
	//    最多只有一条记录，不存在两条会话同时在集合里的窗口。
	//  - 关闭旧会话时持有connectMu，旧连接的注销流程也需要这把锁，所以旧会话
	//    必须等新会话登记完成后才能继续清理，不会把新会话从集合里删掉。
	p.connectMu.Lock()

	// 放弃之前断线创建的清理任务
	if job, ok := p.cleanJobs.LoadAndDelete(sess.ID()); ok {
		job.stop()
	}
	// 事件总线的时间戳精度是微秒，这里按同样的精度截断后再比较，
	// 避免同一微秒内发生的事件被误判为早于本地连接建立时间
	p.connectedAt[sess.ID()] = time.Now().Truncate(time.Microsecond)

	// 替换会话时持有sendMu写锁：任何正在发送中的下行消息要么在替换之前完成，
	// 要么在替换之后因为会话身份不匹配而失败。因此不会出现旧会话与新会话同时
	// 可以成功发送下行消息的窗口。
	p.sendMu.Lock()
	prev, hasPrev := p.sessions.Load(sess.ID())
	p.sessions.Store(sess)
	p.sendMu.Unlock()

	p.connectMu.Unlock()

	if hasPrev {
		logger.Warn("close duplicate session", "session", prev)
		_ = prev.Close()
	}

	if err := p.opts.EventBus.Publish(ctx, event.UserConnected{
		UserID:     sess.ID(),
		GatewayID:  p.nodeID,
		RemoteAddr: sess.RemoteAddr(),
		Metadata:   md,
	}); err != nil {
		// 事件发布失败不会影响本网关的会话有效性，跨网关的旧连接会在其自身的
		// 心跳超时之后被移除，因此这里只记录日志，不中断连接。
		logger.Error("publish user connected event", "error", err, "session", sess)
	}

	return nil
}

func (p *Proxy) onDisconnect(ctx context.Context, sess Session) {
	p.opts.DisconnectInterceptor(ctx, sess)

	p.connectMu.Lock()
	// 只有当前登记的就是这个会话时才注销，避免旧连接的注销流程把重连后的
	// 新会话删掉。会话已经不是当前登记对象，说明它已经被重连流程替换，
	// 此时不应再安排清理任务（新连接或者替换流程已经负责后续状态）。
	if !p.sessions.deleteIfCurrent(sess) {
		p.connectMu.Unlock()
		return
	}
	delete(p.connectedAt, sess.ID())

	// 安排延迟清理任务。如果这个账号已经重连，新的连接会作废旧任务；
	// 清理任务执行时还会再次确认会话不存在，防止定时器与重连并发时误删。
	job := &stateCleanJob{userID: sess.ID()}
	job.timer = time.AfterFunc(p.opts.StateCleanupDelay, func() {
		p.runStateCleanJob(job)
	})

	if stale, ok := p.cleanJobs.Swap(sess.ID(), job); ok {
		stale.stop()
	}
	p.connectMu.Unlock()

	// 即使出错也不中断断开流程
	_ = p.opts.EventBus.Publish(ctx, event.UserDisconnected{
		UserID:     sess.ID(),
		GatewayID:  p.nodeID,
		RemoteAddr: sess.RemoteAddr(),
	})
}

// runStateCleanJob 执行状态路由延迟清理
func (p *Proxy) runStateCleanJob(job *stateCleanJob) {
	p.connectMu.Lock()
	defer p.connectMu.Unlock()

	// 任务已经不是当前任务，说明期间发生了重连并创建了新任务，直接放弃
	if cur, ok := p.cleanJobs.Load(job.userID); !ok || cur != job {
		return
	}
	p.cleanJobs.Delete(job.userID)

	// 会话已经重新建立，清理必须放弃
	if _, ok := p.sessions.Load(job.userID); ok {
		return
	}

	p.stateTable.CleanSession(job.userID)
}

// closeSessionForRemoteConnect 处理其它网关发来的用户连接事件
func (p *Proxy) closeSessionForRemoteConnect(ev event.UserConnected, eventTime time.Time) {
	p.connectMu.Lock()

	// 事件时间早于本地当前会话的建立时间，说明这是一个陈旧事件：
	// 用户是在这个事件之后才连接到本地网关的，不应该因为这条旧事件关闭新连接
	if connectedAt, ok := p.connectedAt[ev.UserID]; ok && !eventTime.IsZero() && eventTime.Before(connectedAt) {
		p.connectMu.Unlock()
		return
	}

	sess, hasSession := p.sessions.Load(ev.UserID)
	if hasSession {
		logger.Warn("close duplicate session, user connect to other gateway", "session", sess)
	}

	// 先注销本地会话，再清理状态路由。
	//
	// 注销之后，任何并发执行的请求都无法再通过 isSessionAlive 检查把路由写回
	// 路由表；注销与会话关闭在同一个临界区内完成，与下行发送互斥，不会在关闭
	// 之后还有消息发送成功。
	delete(p.connectedAt, ev.UserID)

	p.sendMu.Lock()
	if hasSession {
		p.sessions.Delete(sess)
	}
	p.stateTable.CleanSession(ev.UserID)
	p.sendMu.Unlock()

	p.connectMu.Unlock()

	// 关闭操作放在锁外执行：关闭会触发该会话自己的注销流程，不能在持有锁时
	// 等待它完成
	if hasSession {
		_ = sess.Close()
	}
}

func (p *Proxy) getUpstream(sess Session, req *nh.Request, desc cluster.GRPCServiceDesc) (conn *grpc.ClientConn, err error) {
	var nodeID ulid.ULID
	// 无状态服务，根据负载均衡策略选择一个节点发送
	if !desc.Stateful {
		nodeID, err = p.opts.Registry.AllocGRPCNode(req.GetServiceCode(), sess)
		if err != nil {
			err = status.Errorf(codes.Aborted, "pick grpc node, %v", err)
			return
		}

		goto FINISH
	}

	if desc.Allocation == cluster.ClientAllocate {
		// 每次客户端指定了节点，记录下来，后续使用
		if v := req.GetNodeId(); v != "" {
			nodeID, err = ulid.Parse(v)
			if err != nil {
				err = status.Errorf(codes.InvalidArgument, "invalid request.NodeId, %s", v)
				return
			}

			defer func() {
				if err == nil {
					p.stateTable.Store(sess.ID(), req.GetServiceCode(), nodeID)
				}
			}()
			goto FINISH
		}
	}

	// 从状态路由表查询节点ID
	if v, ok := p.stateTable.Find(sess.ID(), req.GetServiceCode()); ok {
		nodeID = v
		goto FINISH
	}

	// 非自动分配策略，没有找到节点就中断请求
	if desc.Allocation != cluster.AutoAllocate && nodeID.Time() == 0 {
		err = status.Error(codes.Aborted, "no node allocated")
		return
	}

	// 自动分配策略，根据负载均衡策略选择一个节点发送
	nodeID, err = p.opts.Registry.AllocGRPCNode(req.GetServiceCode(), sess)
	if err != nil {
		err = status.Errorf(codes.Aborted, "pick grpc node, %v", err)
		return
	}
	defer func() {
		if err == nil {
			p.stateTable.Store(sess.ID(), req.GetServiceCode(), nodeID)
		}
	}()

FINISH:
	conn, err = p.opts.Registry.GetGRPCConn(nodeID)
	if err != nil {
		err = status.Errorf(codes.Aborted, "get grpc conn, %v", err)
	}
	return
}

func (p *Proxy) logRequest(sess Session, req *nh.Request) func(context.Context, *grpc.ClientConn, cluster.GRPCServiceDesc, string, error) {
	start := time.Now()

	return func(ctx context.Context, upstream *grpc.ClientConn, desc cluster.GRPCServiceDesc, method string, err error) {
		// 如果method为空，说明还没有到达请求阶段
		if method != "" {
			metrics.IncrGRPCRequests(method, err, start)
		}

		if err == nil && p.opts.RequestLogger == nil {
			return
		}

		logValues := []any{
			"gateway", p.nodeID,
			"session", sess,
			"req", req,
			"duration", time.Since(start).String(),
		}

		if name := desc.Name; name != "" {
			logValues = append(logValues, "service", name)
		}

		if upstream != nil {
			logValues = append(logValues, "upstream", upstream.Target())
		}

		if md, ok := metadata.FromOutgoingContext(ctx); ok {
			if v := md.Get(rpc.MDTransactionID); len(v) > 0 {
				logValues = append(logValues, "transID", v[0])
			}
		}

		if err == nil {
			p.opts.RequestLogger.Info("handle request", logValues...)
		} else {
			if s, ok := status.FromError(err); ok {
				logValues = append(logValues, "error", s.Message(), "grpcCode", s.Code().String())
			} else {
				logValues = append(logValues, "error", err)
			}

			if p.opts.RequestLogger == nil {
				logger.Error("handle request", logValues...)
			} else {
				p.opts.RequestLogger.Error("handle request", logValues...)
			}
		}
	}
}

func (p *Proxy) submitTask(task func(), logMsg string, logArgs ...any) bool {
	var submit func(func()) error
	if pool := p.opts.GoPool; pool != nil {
		submit = pool.Submit
	} else {
		submit = ants.Submit
	}

	if err := submit(task); err != nil {
		logArgs = append(logArgs, "error", err)
		logger.Error(logMsg, logArgs...)
		return false
	}
	return true
}

func (p *Proxy) sendReply(sess Session, reply *nh.Reply) {
	if err := p.sendToSession(sess, reply); err != nil && !errors.Is(err, errSessionReplaced) {
		logger.Error("send reply",
			"error", err,
			"session", sess,
			"reply", reply,
		)
	}
}

var errSessionReplaced = errors.New("session replaced")

// SendReply 向指定会话发送下行消息
//
// 这是网关gRPC管理接口的下行入口，同样要经过会话有效性检查，避免向已经
// 被替换掉的旧会话发送消息。
func (p *Proxy) SendReply(ctx context.Context, req *nh.SendReplyRequest) (*nh.SendReplyResponse, error) {
	sess, ok := p.sessions.Load(req.GetSessionId())
	if !ok {
		return &nh.SendReplyResponse{}, nil
	}

	if req.GetReply().GetServiceCode() == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid reply, from_service is empty")
	} else if req.GetReply().GetCode() == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid reply, message_type is empty")
	}

	if err := p.sendToSession(sess, req.GetReply()); err != nil {
		if errors.Is(err, errSessionReplaced) {
			return &nh.SendReplyResponse{}, nil
		}
		return nil, err
	}
	return nh.SendReplyResponse_builder{
		Success: true,
	}.Build(), nil
}

// sendToSession 向会话发送下行消息
//
// 发送过程持有sendMu读锁，并确认目标会话仍然是该账号当前登记的会话。
// 替换或关闭旧会话时持有写锁，因此旧会话被替换之后不可能再有任何下行消息
// 发送成功，保证同一账号在任一时刻至多只有一条会话可以发送。
func (p *Proxy) sendToSession(sess Session, reply *nh.Reply) error {
	p.sendMu.RLock()
	defer p.sendMu.RUnlock()

	if cur, ok := p.sessions.Load(sess.ID()); !ok || cur != sess {
		return errSessionReplaced
	}

	return sess.Send(reply)
}

// 定时移除心跳超时的连接
func (p *Proxy) removeZombie() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.sessions.Range(func(s Session) bool {
				if time.Since(s.LastRWTime()) > p.opts.KeepaliveInterval {
					logger.Info("remove heartbeat timeout session", "session", s)
					_ = s.Close()
				}
				return true
			})
		}
	}
}

var emptyMessage = &emptypb.Empty{}

func newEmptyMessage(data []byte) (*emptypb.Empty, error) {
	if len(data) == 0 {
		return emptyMessage, nil
	}

	msg := &emptypb.Empty{}
	err := proto.Unmarshal(data, msg)
	return msg, err
}

// SessionHub 会话集合
type SessionHub struct {
	sessions *gokit.MapOf[string, Session]
	closed   *atomic.Bool
}

func newSessionHub() *SessionHub {
	hub := &SessionHub{
		sessions: gokit.NewMapOf[string, Session](),
		closed:   &atomic.Bool{},
	}

	return hub
}

// Store 存储会话
func (h *SessionHub) Store(sess Session) {
	h.sessions.Store(sess.ID(), sess)
}

// Load 根据ID加载会话
func (h *SessionHub) Load(id string) (Session, bool) {
	return h.sessions.Load(id)
}

// Delete 删除会话
//
// 只有当会话集合中保存的仍然是 sess 本身时才会删除，避免旧会话的注销流程
// 把已经替换上的新会话删掉。
func (h *SessionHub) Delete(sess Session) {
	h.deleteIfCurrent(sess)
}

// deleteIfCurrent 删除当前登记的会话，返回值表示是否真的删除了
func (h *SessionHub) deleteIfCurrent(sess Session) bool {
	return h.sessions.CompareAndDelete(sess.ID(), sess)
}

// Range 遍历会话
func (h *SessionHub) Range(f func(s Session) bool) {
	h.sessions.Range(func(_ string, value Session) bool {
		return f(value)
	})
}

// Close 清除所有会话
func (h *SessionHub) Close() {
	if h.closed.CompareAndSwap(false, true) {
		h.sessions.Range(func(id string, sess Session) bool {
			_ = sess.Close()
			h.sessions.Delete(id)
			return true
		})
	}
}
