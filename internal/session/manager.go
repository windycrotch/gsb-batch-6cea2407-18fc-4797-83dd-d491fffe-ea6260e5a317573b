// Package session 维护游戏网关的 TCP 会话名额。
//
// 名额语义：每条 TCP 连接在进入握手前 Acquire 一个名额，连接结束时 Release；
// 同一时刻 map 中的记录数就是在线会话数，Acquire 在同一把锁内完成
// “计数判断 + 插入”，因此并发登录不会超卖。
//
// 归还语义：名额记录以随机 ID 标识，Lease 是按连接身份持有的所有权句柄；
// Release/Remove 幂等，重复归还不会让计数变负，也不会删除其他连接的记录。
// ExpireIdle 只回收 LastActive 早于截止时间的记录，调用方应保证活跃连接
// 会通过 Touch 续期（传输层在每个完整帧到达时 Touch）。
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

var ErrCapacity = errors.New("session capacity reached")

// Session 是一个已占用的网关名额记录。
type Session struct {
	ID         string
	Created    time.Time
	Touched    time.Time // 最近一次活动时间（历史字段，等同 LastActive）
	LastActive time.Time // 最近一次完整帧/显式活动时间
	ClientIP   string
	// Generation 是该记录在 Manager 内的单调世代，配合 Lease 做身份校验，
	// 避免任何极端情况下按 ID 误删新一代记录。
	Generation uint64
}

// Stats 是名额管理器的可观察计数快照。
type Stats struct {
	Active   int   `json:"active"`   // 当前在线会话数（map 长度）
	Capacity int   `json:"capacity"` // 配置上限
	Acquired int64 `json:"acquired"` // 累计成功申请次数
	Released int64 `json:"released"` // 累计实际归还次数（重复归还不计）
	Rejected int64 `json:"rejected"` // 累计因满额被拒绝次数
	Expired  int64 `json:"expired"`  // 累计空闲回收次数
}

// Lease 是一次名额申请的所有权句柄。调用方（通常是单条连接的 serve 生命周期）
// 持有它并在连接结束时 Release；Release 可被 defer 与显式清理重复调用，
// 只有第一次会真正归还名额。
type Lease struct {
	mgr        *Manager
	id         string
	generation uint64
	release    atomic.Bool
}

// ID 返回名额记录 ID（同时用作连接日志与角色绑定的连接身份）。
func (l *Lease) ID() string { return l.id }

// Generation 返回名额世代。
func (l *Lease) Generation() uint64 { return l.generation }

// Session 返回当前名额记录的快照；记录已被回收时返回零值与 false。
func (l *Lease) Session() (Session, bool) {
	return l.mgr.Get(l.id)
}

// Release 幂等归还本句柄持有的名额。返回 true 表示本次调用实际释放了记录。
// 重复 Release、或记录已被空闲回收/被 Remove 时返回 false，计数不会减少为负。
func (l *Lease) Release() bool {
	if l == nil || !l.release.CompareAndSwap(false, true) {
		return false
	}
	return l.mgr.removeIdentity(l.id, l.generation)
}

// Manager 是并发安全的会话名额表。
type Manager struct {
	mu       sync.RWMutex
	max      int
	sessions map[string]Session
	nextGen  uint64

	acquired atomic.Int64
	released atomic.Int64
	rejected atomic.Int64
	expired  atomic.Int64

	// OnExpire 在 ExpireIdle/Reaper 实际回收记录后、锁外调用；
	// 可用于日志或联动关闭。回调内不得反向调用 Manager 的加锁方法以外的阻塞操作。
	OnExpire func(Session)
}

// NewManager 创建上限为 max 的名额管理器；max<1 时按 1 处理。
func NewManager(max int) *Manager {
	if max < 1 {
		max = 1
	}
	return &Manager{max: max, sessions: make(map[string]Session, max)}
}

// New 保留历史 API：申请一个名额并返回记录。满额时返回 ErrCapacity。
// 新代码建议使用 Acquire 拿到可幂等释放的 Lease。
func (m *Manager) New(clientIP string) (Session, error) {
	lease, err := m.Acquire(clientIP)
	if err != nil {
		return Session{}, err
	}
	s, _ := m.Get(lease.ID())
	// 历史调用方只持有 Session.ID 并自行 defer Remove；这里不持有 Lease，
	// 由 Remove(id) 完成等价归还。
	return s, nil
}

// Acquire 在容量未满时原子占用一个名额并返回所有权句柄。
// 满额时增加 Rejected 计数并返回 ErrCapacity，不写入任何记录。
func (m *Manager) Acquire(clientIP string) (*Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessions) >= m.max {
		m.rejected.Add(1)
		return nil, ErrCapacity
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	m.nextGen++
	now := time.Now().UTC()
	id := hex.EncodeToString(raw[:])
	s := Session{
		ID:         id,
		Created:    now,
		Touched:    now,
		LastActive: now,
		ClientIP:   clientIP,
		Generation: m.nextGen,
	}
	m.sessions[id] = s
	m.acquired.Add(1)
	return &Lease{mgr: m, id: id, generation: s.Generation}, nil
}

// Touch 刷新会话最近活动时间（完整帧到达时调用）。记录不存在返回 false。
func (m *Manager) Touch(id string) bool {
	return m.TouchAt(id, time.Now().UTC())
}

// TouchAt 以指定时间刷新活动时间，主要供测试与时钟注入使用。
func (m *Manager) TouchAt(id string, at time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	s.Touched = at
	s.LastActive = at
	m.sessions[id] = s
	return true
}

// Remove 按记录 ID 幂等归还名额（历史 API）。
// 仅当记录存在时删除并增加 Released；对同一 ID 的重复调用返回 false，
// 绝不会影响其他 ID 的记录，也不会让计数变负。
func (m *Manager) Remove(id string) bool {
	return m.removeIdentity(id, 0)
}

// Release 是 Remove 的语义别名：按连接身份 ID 幂等归还名额。
func (m *Manager) Release(id string) bool { return m.Remove(id) }

// Count 返回当前在线会话数（Len 的语义别名，便于指标读取）。
func (m *Manager) Count() int { return m.Len() }

// Metrics 返回计数快照（Stats 的语义别名）。
func (m *Manager) Metrics() Stats { return m.Stats() }

// removeIdentity 是所有归还路径的唯一落地点。gen!=0 时还要求世代匹配，
// 防止句柄过期后误删同一 ID 上的新一代记录（ID 为随机 128 位，正常不会复用）。
func (m *Manager) removeIdentity(id string, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	if gen != 0 && s.Generation != gen {
		return false
	}
	delete(m.sessions, id)
	m.released.Add(1)
	return true
}

// Get 返回会话记录快照。
func (m *Manager) Get(id string) (Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	return s, ok
}

// Len 返回当前在线会话数。
func (m *Manager) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// Capacity 返回配置上限。
func (m *Manager) Capacity() int { return m.max }

// Stats 返回计数快照。
func (m *Manager) Stats() Stats {
	m.mu.RLock()
	active := len(m.sessions)
	capacity := m.max
	m.mu.RUnlock()
	return Stats{
		Active:   active,
		Capacity: capacity,
		Acquired: m.acquired.Load(),
		Released: m.released.Load(),
		Rejected: m.rejected.Load(),
		Expired:  m.expired.Load(),
	}
}

// Sessions 返回当前全部会话记录的快照（按 ID 排序），供可观察接口使用。
func (m *Manager) Sessions() []Session {
	m.mu.RLock()
	out := make([]Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	m.mu.RUnlock()
	// 排序放在锁外，避免在临界区内做多余工作。
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ExpireIdle 回收 LastActive（兼容 Touched）早于 before 的会话，返回回收数量。
// 活跃会话因 Touch 刷新而不会被回收；被回收记录的 OnExpire 回调在锁外触发。
// 注意：本方法只清理名额记录；TCP 连接的权威空闲回收由传输层读截止时间负责，
// 二者配合保证“确实过期才回收、活跃读写不受影响”。
func (m *Manager) ExpireIdle(before time.Time) int {
	m.mu.Lock()
	var removed []Session
	for id, s := range m.sessions {
		last := s.LastActive
		if last.IsZero() {
			last = s.Touched
		}
		if last.Before(before) {
			delete(m.sessions, id)
			removed = append(removed, s)
		}
	}
	m.mu.Unlock()
	if n := len(removed); n > 0 {
		m.expired.Add(int64(n))
		if m.OnExpire != nil {
			for _, s := range removed {
				m.OnExpire(s)
			}
		}
	}
	return len(removed)
}

// ExpireIdleDuration 回收最近 idle 时长内没有活动的会话。
func (m *Manager) ExpireIdleDuration(idle time.Duration) int {
	return m.ExpireIdle(time.Now().UTC().Add(-idle))
}

// StartReaper 启动周期空闲回收，直到 ctx 取消。interval 为扫描周期，
// idle 为过期阈值。典型用法：阈值与传输层空闲期限一致或略大，作为
// 异常残留记录的兜底；正常连接在结束时已主动 Release。
func (m *Manager) StartReaper(ctx context.Context, interval, idle time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.ExpireIdleDuration(idle)
			}
		}
	}()
}
