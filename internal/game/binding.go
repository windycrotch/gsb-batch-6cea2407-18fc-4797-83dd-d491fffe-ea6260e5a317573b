package game

import (
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// 角色绑定注册表解决两类时序问题：
//  1. 登录成功后角色与某条连接绑定；连接断开时业务层必须收到且仅收到一次
//     解绑通知（Connection.detachOnce 保证 Detach 主体只执行一次）。
//  2. 同一角色在旧连接清理完成前从新连接重连时，新绑定递增世代并接管；
//     旧连接迟到的解绑按 (connID, generation) 身份匹配，只能发出它自己的
//     连接级解绑事件，绝不能删除/覆盖新连接的当前绑定。
//
// 注册表只保存“角色 -> 当前持有连接”的权威绑定与事件流；Service.online
// 的 map[oid]map[*Connection]bool 仍保留同角色多连接集合（好友在线投影等），
// 两者职责不同、互不替代。

const bindingEventRingCap = 4096

const (
	BindingEventBind   = "bind"
	BindingEventUnbind = "unbind"
)

// BindingReason 标记绑定/解绑的来源，便于可观察日志与验收断言。
const (
	BindingReasonLogin       = "login"
	BindingReasonReconnect   = "reconnect"
	BindingReasonDisconnect  = "connection_disconnect"
	BindingReasonIdleReclaim = "idle_reclaim"
)

// RoleBindingView 是角色当前绑定的不可变快照。
type RoleBindingView struct {
	RoleKey    string    `json:"role_key"`   // hex(role OID)
	RoleOID    []byte    `json:"role_oid"`   // 12 字节角色标识
	ConnID     string    `json:"conn_id"`    // 持有连接的会话名额 ID（连接身份）
	Generation uint64    `json:"generation"` // 该角色绑定世代，每次接管递增
	BoundAt    time.Time `json:"bound_at"`
	DeviceID   string    `json:"device_id,omitempty"`
	TakenOver  bool      `json:"taken_over,omitempty"` // 本次绑定是否从旧连接接管
}

// BindingEvent 是一次绑定/解绑的可观察事件，推送给业务层监听器并留存环形日志。
type BindingEvent struct {
	Kind           string    `json:"kind"` // bind | unbind
	RoleKey        string    `json:"role_key"`
	RoleOID        []byte    `json:"role_oid"`
	ConnID         string    `json:"conn_id"`
	Generation     uint64    `json:"generation"`
	At             time.Time `json:"at"`
	Reason         string    `json:"reason,omitempty"`
	TakenOver      bool      `json:"taken_over,omitempty"`       // bind：本次绑定从旧连接接管
	Superseded     bool      `json:"superseded,omitempty"`       // unbind：旧连接解绑时角色已被新世代接管
	RoleStillBound bool      `json:"role_still_bound,omitempty"` // unbind 后角色仍有当前绑定（被接管）
}

// BindingStats 是绑定注册表的计数快照。
type BindingStats struct {
	Binds      int64 `json:"binds"`
	Unbinds    int64 `json:"unbinds"`
	Takeovers  int64 `json:"takeovers"`
	Active     int   `json:"active_bindings"`
	UnbindLost int64 `json:"unbind_without_binding"` // 没有对应当前绑定的解绑（异常/重复路径观测）
}

// BindingListener 接收绑定事件；实现必须快速返回，注册表在锁外调用。
type BindingListener func(BindingEvent)

// BindingRegistry 是并发安全的角色绑定表。
type BindingRegistry struct {
	mu           sync.Mutex
	bindings     map[string]RoleBindingView
	generations  map[string]uint64
	events       []BindingEvent // 环形留存，最近 bindingEventRingCap 条
	listeners    map[uint64]BindingListener
	nextListener uint64

	bindCount     atomic.Int64
	unbindCount   atomic.Int64
	takeoverCount atomic.Int64
	lostUnbind    atomic.Int64
}

// NewBindingRegistry 创建空注册表。
func NewBindingRegistry() *BindingRegistry {
	return &BindingRegistry{
		bindings:    make(map[string]RoleBindingView),
		generations: make(map[string]uint64),
		listeners:   make(map[uint64]BindingListener),
	}
}

// RoleKeyOfOID 返回角色 OID 的注册表键。
func RoleKeyOfOID(oid []byte) string { return hex.EncodeToString(oid) }

// Bind 登记一次角色绑定。同一角色已存在不同 ConnID 的绑定时，新绑定递增
// 世代并标记 TakenOver（接管）；旧绑定不在这里被解绑——旧连接的生命周期
// 结束时会走 UnbindConnection，从而保证每条连接的解绑通知恰好一次。
func (r *BindingRegistry) Bind(roleKey string, oid []byte, connID, deviceID string, now time.Time, reason string) RoleBindingView {
	r.mu.Lock()
	prev, existed := r.bindings[roleKey]
	r.generations[roleKey]++
	gen := r.generations[roleKey]
	view := RoleBindingView{
		RoleKey:    roleKey,
		RoleOID:    append([]byte(nil), oid...),
		ConnID:     connID,
		Generation: gen,
		BoundAt:    now,
		DeviceID:   deviceID,
	}
	if existed && prev.ConnID != connID {
		view.TakenOver = true
	}
	r.bindings[roleKey] = view
	ev := BindingEvent{
		Kind:       BindingEventBind,
		RoleKey:    roleKey,
		RoleOID:    append([]byte(nil), oid...),
		ConnID:     connID,
		Generation: gen,
		At:         now,
		Reason:     reason,
		TakenOver:  view.TakenOver,
	}
	r.appendEventLocked(ev)
	listeners := r.snapshotListenersLocked()
	r.mu.Unlock()

	r.bindCount.Add(1)
	if view.TakenOver {
		r.takeoverCount.Add(1)
	}
	for _, l := range listeners {
		l(ev)
	}
	return view
}

// UnbindConnection 释放指定连接在指定世代持有的绑定。
//   - 若当前绑定正是 (connID, gen)：删除当前绑定，事件 RoleStillBound=false，
//     表示“角色回到未绑定”，业务层据此执行真正的下线处理。
//   - 若当前绑定已属于更新的连接/世代（重连接管后的迟到清理）：保留新绑定，
//     事件标记 Superseded=true、RoleStillBound=true；调用方（业务监听器）
//     只能做“该旧连接解绑”的连接级清理，不得按角色清除新状态。
//   - 若找不到任何绑定（例如从未绑定的连接误入）：记录 lost 计数并发事件，
//     不影响任何当前状态。
//
// 返回的 cleared=true 表示角色当前绑定被本次调用清除。
func (r *BindingRegistry) UnbindConnection(roleKey, connID string, generation uint64, now time.Time, reason string) (ev BindingEvent, cleared bool) {
	r.mu.Lock()
	current, ok := r.bindings[roleKey]
	superseded := ok && (current.ConnID != connID || current.Generation != generation)
	switch {
	case ok && !superseded:
		delete(r.bindings, roleKey)
		cleared = true
	case ok && superseded:
		// 新连接已接管：当前绑定保持不动。
	default:
		r.lostUnbind.Add(1)
	}
	ev = BindingEvent{
		Kind:           BindingEventUnbind,
		RoleKey:        roleKey,
		ConnID:         connID,
		Generation:     generation,
		At:             now,
		Reason:         reason,
		Superseded:     superseded,
		RoleStillBound: ok && !cleared,
	}
	if oid, gerr := hex.DecodeString(roleKey); gerr == nil {
		ev.RoleOID = oid
	}
	r.appendEventLocked(ev)
	listeners := r.snapshotListenersLocked()
	r.mu.Unlock()

	r.unbindCount.Add(1)
	for _, l := range listeners {
		l(ev)
	}
	return ev, cleared
}

// Current 返回角色当前绑定快照。
func (r *BindingRegistry) Current(roleKey string) (RoleBindingView, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.bindings[roleKey]
	if ok {
		v.RoleOID = append([]byte(nil), v.RoleOID...)
	}
	return v, ok
}

// Snapshot 返回全部当前绑定（按 RoleKey 排序由调用方或本方法保证）。
func (r *BindingRegistry) Snapshot() []RoleBindingView {
	r.mu.Lock()
	out := make([]RoleBindingView, 0, len(r.bindings))
	for _, v := range r.bindings {
		v.RoleOID = append([]byte(nil), v.RoleOID...)
		out = append(out, v)
	}
	r.mu.Unlock()
	sortBindingViews(out)
	return out
}

// Events 返回最近的绑定事件副本（时间顺序）。
func (r *BindingRegistry) Events() []BindingEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]BindingEvent, len(r.events))
	copy(out, r.events)
	return out
}

// Stats 返回计数与当前绑定数。
func (r *BindingRegistry) Stats() BindingStats {
	r.mu.Lock()
	active := len(r.bindings)
	r.mu.Unlock()
	return BindingStats{
		Binds:      r.bindCount.Load(),
		Unbinds:    r.unbindCount.Load(),
		Takeovers:  r.takeoverCount.Load(),
		Active:     active,
		UnbindLost: r.lostUnbind.Load(),
	}
}

// AddListener 注册业务层绑定事件监听器，返回取消函数。监听器在注册表锁外
// 同步调用；测试可用带 mutex 的 recorder 收集事件。
func (r *BindingRegistry) AddListener(l BindingListener) func() {
	if l == nil {
		return func() {}
	}
	r.mu.Lock()
	r.nextListener++
	id := r.nextListener
	r.listeners[id] = l
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.listeners, id)
			r.mu.Unlock()
		})
	}
}

func (r *BindingRegistry) snapshotListenersLocked() []BindingListener {
	out := make([]BindingListener, 0, len(r.listeners))
	for _, l := range r.listeners {
		out = append(out, l)
	}
	return out
}

func (r *BindingRegistry) appendEventLocked(ev BindingEvent) {
	r.events = append(r.events, ev)
	if len(r.events) > bindingEventRingCap {
		r.events = append([]BindingEvent(nil), r.events[len(r.events)-bindingEventRingCap:]...)
	}
}

func sortBindingViews(vs []RoleBindingView) {
	sort.Slice(vs, func(i, j int) bool { return vs[i].RoleKey < vs[j].RoleKey })
}

// localConnSeq 为未经传输层接入的 Connection（单元测试/调试演练）分配进程内
// 唯一身份；生产路径一律使用 session.Lease.ID。
var localConnSeq atomic.Uint64

func nextLocalConnID() string { return fmt.Sprintf("local-conn-%d", localConnSeq.Add(1)) }

// BindingRegistry 暴露 Service 持有的角色绑定注册表（供管理/调试接口与测试观察）。
func (s *Service) BindingRegistry() *BindingRegistry { return s.bindings }

// CurrentRoleBinding 返回某角色当前的连接绑定；未绑定返回 false。
func (s *Service) CurrentRoleBinding(roleKey string) (RoleBindingView, bool) {
	return s.bindings.Current(roleKey)
}

// RoleBindings 返回全部角色当前绑定快照。
func (s *Service) RoleBindings() []RoleBindingView { return s.bindings.Snapshot() }

// BindingEvents 返回最近的绑定/解绑事件（时间顺序副本）。
func (s *Service) BindingEvents() []BindingEvent { return s.bindings.Events() }

// BindingStats 返回绑定计数。
func (s *Service) BindingStats() BindingStats { return s.bindings.Stats() }

// AddBindingListener 订阅业务层角色绑定事件，返回取消函数。
// 每条绑定连接在断线时恰好产生一条 unbind 事件（由 Connection.detachOnce 保证）。
func (s *Service) AddBindingListener(l BindingListener) func() {
	return s.bindings.AddListener(l)
}

// bindConnectionRole 在登录成功（BecomePlayer）或重连恢复（Resume）后登记
// 角色↔连接绑定，并把注册表分配的世代回写到 Connection，供 Detach 做身份匹配。
// 调用方必须持有 c.mu（两个调用点本身都在连接锁内完成状态迁移）。
func (s *Service) bindConnectionRoleLocked(c *Connection, reason string) RoleBindingView {
	oid := append([]byte(nil), selectedOID(c)...)
	connID := c.sessionID
	if connID == "" {
		connID = c.localConnID
		if connID == "" {
			connID = nextLocalConnID()
			c.localConnID = connID
		}
		c.sessionID = connID
	}
	device := c.deviceID
	now := s.Now()

	view := s.bindings.Bind(RoleKeyOfOID(oid), oid, connID, device, now, reason)
	c.roleBound = true
	c.bindingGen = view.Generation
	return view
}
