package gateway

import (
	"sync"

	"github.com/oklog/ulid/v2"
)

// 有状态路由表
//
// 所有读写操作都在同一把互斥锁内完成，保证会话清理、节点清理与请求过程中
// 新写入的路由之间是串行化的。节点删除时会先记录一条墓碑，之后写入指向该
// 节点的路由都会被拒绝，因此清理之后不会重新出现指向已下线节点的记录。
//
// 同理，写入路由之前会确认会话仍然在线，避免已经断开或被跨网关事件清理的
// 会话，在清理之后又通过并发执行的请求把路由写回路由表。
type stateTable struct {
	mu sync.Mutex

	// sessionID => serviceCode => nodeID
	routes map[string]map[int32]ulid.ULID

	// 已经被删除的节点
	//
	// 节点ID在每次启动时重新生成，同一个ID不会重新上线，因此可以记录下来，
	// 拒绝之后写入指向该节点的路由。
	removedNodes map[ulid.ULID]struct{}

	// 会话有效性检查，nil表示不检查
	isSessionAlive func(sessID string) bool
}

func newStateTable() *stateTable {
	return &stateTable{
		routes:       map[string]map[int32]ulid.ULID{},
		removedNodes: map[ulid.ULID]struct{}{},
	}
}

func (st *stateTable) Find(sessID string, serviceCode int32) (nodeID ulid.ULID, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()

	nodes, found := st.routes[sessID]
	if !found {
		return
	}

	nodeID, ok = nodes[serviceCode]
	return
}

// Store 保存路由
//
// 只有会话仍然在线、目标节点没有下线的路由才会被写入。
func (st *stateTable) Store(sessID string, serviceCode int32, nodeID ulid.ULID) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if _, removed := st.removedNodes[nodeID]; removed {
		return
	}
	if st.isSessionAlive != nil && !st.isSessionAlive(sessID) {
		return
	}

	nodes, found := st.routes[sessID]
	if !found {
		nodes = map[int32]ulid.ULID{}
		st.routes[sessID] = nodes
	}
	nodes[serviceCode] = nodeID
}

func (st *stateTable) Remove(sessID string, serviceCode int32) {
	st.mu.Lock()
	defer st.mu.Unlock()

	nodes, found := st.routes[sessID]
	if !found {
		return
	}

	delete(nodes, serviceCode)
	if len(nodes) == 0 {
		delete(st.routes, sessID)
	}
}

// CleanNode 清除所有指向指定节点的路由，并记录该节点已经下线
func (st *stateTable) CleanNode(nodeID ulid.ULID) {
	st.mu.Lock()
	defer st.mu.Unlock()

	// 先记录下线状态，之后即使有并发请求也无法再写入指向该节点的路由
	st.removedNodes[nodeID] = struct{}{}

	for sessID, nodes := range st.routes {
		for serviceCode, id := range nodes {
			if nodeID.Compare(id) == 0 {
				delete(nodes, serviceCode)
			}
		}

		if len(nodes) == 0 {
			delete(st.routes, sessID)
		}
	}
}

// ReplaceNode 替换节点
func (st *stateTable) ReplaceNode(oldID, newID ulid.ULID) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if _, removed := st.removedNodes[newID]; removed {
		return
	}

	for _, nodes := range st.routes {
		for serviceCode, nodeID := range nodes {
			if nodeID.Compare(oldID) == 0 {
				nodes[serviceCode] = newID
			}
		}
	}
}

func (st *stateTable) CleanSession(sessID string) {
	st.mu.Lock()
	defer st.mu.Unlock()

	delete(st.routes, sessID)
}

// HasRouteTo 是否存在指向指定节点的路由
//
// 仅用于验证路由表不变量。
func (st *stateTable) HasRouteTo(nodeID ulid.ULID) bool {
	st.mu.Lock()
	defer st.mu.Unlock()

	for _, nodes := range st.routes {
		for _, id := range nodes {
			if nodeID.Compare(id) == 0 {
				return true
			}
		}
	}

	return false
}

// RouteCount 当前路由条数
//
// 仅用于验证路由表不变量。
func (st *stateTable) RouteCount() int {
	st.mu.Lock()
	defer st.mu.Unlock()

	count := 0
	for _, nodes := range st.routes {
		count += len(nodes)
	}

	return count
}
