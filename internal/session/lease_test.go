package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestLeaseReleaseIdempotentAndIdentityScoped 覆盖 A3：
// 同一句柄重复归还、对已移除 ID 再次 Remove，都不得让计数变负或删除兄弟记录。
func TestLeaseReleaseIdempotentAndIdentityScoped(t *testing.T) {
	m := NewManager(4)
	older, err := m.Acquire("10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := m.Acquire("10.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	if m.Len() != 2 {
		t.Fatalf("初始计数=%d，期望2", m.Len())
	}

	// 第一次归还生效；之后无论句柄 Release 还是按 ID Remove 都必须是 no-op。
	if !older.Release() {
		t.Fatal("首次 Lease.Release 应实际释放")
	}
	if older.Release() {
		t.Fatal("重复 Lease.Release 不应再次释放")
	}
	if m.Remove(older.ID()) {
		t.Fatal("已释放 ID 的 Remove 应返回 false")
	}
	if older.Release() {
		t.Fatal("第三次 Release 仍应是 no-op")
	}

	if m.Len() != 1 {
		t.Fatalf("重复归还后计数=%d，期望1（兄弟记录必须保留）", m.Len())
	}
	got, ok := m.Get(sibling.ID())
	if !ok || got.ClientIP != "10.0.0.2" {
		t.Fatalf("兄弟连接记录被误删或篡改: %+v ok=%v", got, ok)
	}
	st := m.Stats()
	if st.Active != 1 || st.Acquired != 2 || st.Released != 1 {
		t.Fatalf("计数快照异常: %+v", st)
	}
	// 再归还兄弟并重复，计数最终为 0 且不出现负数。
	if !sibling.Release() || sibling.Release() {
		t.Fatal("兄弟句柄首次/重复归还结果错误")
	}
	if m.Len() != 0 {
		t.Fatalf("全部归还后计数=%d，期望0", m.Len())
	}
	if st := m.Stats(); st.Released != 2 || st.Active != 0 {
		t.Fatalf("最终统计异常: %+v", st)
	}
}

// TestRemoveUnknownIDNeverNegative 直接验证 map 计数模型对任意重复删除安全。
func TestRemoveUnknownIDNeverNegative(t *testing.T) {
	m := NewManager(2)
	for i := 0; i < 100; i++ {
		if m.Remove(fmt.Sprintf("nonexistent-%d", i)) {
			t.Fatal("删除不存在记录应返回 false")
		}
	}
	if m.Len() != 0 {
		t.Fatal("空表删除后计数异常")
	}
	s, err := m.New("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		m.Remove(s.ID)
	}
	if m.Len() != 0 {
		t.Fatal("同一 ID 重复 Remove 后计数不为 0")
	}
}

// TestConcurrentAcquireNeverExceedsCapacity 覆盖 A1 的名额核心不变量：
// 高并发申请下任一时刻 Active 永不超过上限；全部释放后无泄漏，账目守恒。
func TestConcurrentAcquireNeverExceedsCapacity(t *testing.T) {
	const max = 16
	m := NewManager(max)
	const goroutines = 128
	var wg sync.WaitGroup
	var maxActive atomic.Int64
	var successes, rejects atomic.Int64
	barrier := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-barrier
			lease, err := m.Acquire("10.0.0.x")
			if errors.Is(err, ErrCapacity) {
				rejects.Add(1)
				return
			}
			if err != nil {
				t.Errorf("Acquire 意外错误: %v", err)
				return
			}
			successes.Add(1)
			cur := int64(m.Len())
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			// 模拟连接生命周期：短暂持有后幂等归还（含一次重复归还）。
			time.Sleep(time.Duration((i % 5)) * time.Millisecond)
			if !lease.Release() {
				t.Errorf("lease %s 首次释放失败", lease.ID())
			}
			lease.Release()
		}(i)
	}
	close(barrier)
	wg.Wait()

	if got := maxActive.Load(); got > max {
		t.Fatalf("并发峰值在线=%d 超过上限 %d（超卖）", got, max)
	}
	st := m.Stats()
	if st.Active != 0 || m.Len() != 0 {
		t.Fatalf("并发结束后名额泄漏: active=%d len=%d", st.Active, m.Len())
	}
	if st.Acquired != successes.Load() || st.Released != successes.Load() {
		t.Fatalf("账目不守恒 acquired=%d(report %d) released=%d(success %d)",
			st.Acquired, successes.Load(), st.Released, successes.Load())
	}
	if st.Rejected != rejects.Load() {
		t.Fatalf("拒绝计数 %d 与实际拒绝 %d 不符", st.Rejected, rejects.Load())
	}
	if st.Acquired+st.Rejected != goroutines {
		t.Fatalf("申请总数不守恒: acquired=%d rejected=%d goroutines=%d", st.Acquired, st.Rejected, goroutines)
	}
}

// TestCapacityHoldThenRejectAndRecycle 验证满额时并发申请全部被拒，
// 释放后名额立即可用（A1/A9 的名额循环）。
func TestCapacityHoldThenRejectAndRecycle(t *testing.T) {
	m := NewManager(3)
	leases := make([]*Lease, 0, 3)
	for i := 0; i < 3; i++ {
		l, err := m.Acquire("127.0.0.1")
		if err != nil {
			t.Fatalf("第 %d 个名额申请失败: %v", i+1, err)
		}
		leases = append(leases, l)
	}
	var wg sync.WaitGroup
	var rejected atomic.Int64
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.Acquire("127.0.0.1"); errors.Is(err, ErrCapacity) {
				rejected.Add(1)
			} else if err != nil {
				t.Errorf("意外错误: %v", err)
			} else {
				t.Error("满额时申请成功，发生超卖")
			}
		}()
	}
	wg.Wait()
	if rejected.Load() != 50 || m.Len() != 3 {
		t.Fatalf("满额拒绝异常 rejected=%d len=%d", rejected.Load(), m.Len())
	}
	for _, l := range leases {
		l.Release()
	}
	if m.Len() != 0 {
		t.Fatal("释放后计数未归零")
	}
	l, err := m.Acquire("127.0.0.1")
	if err != nil {
		t.Fatalf("回收后名额不可用: %v", err)
	}
	l.Release()
}

// TestExpireIdleActivityBoundary 覆盖 A4 的管理器侧判定：
// 持续 Touch 的活跃会话不被回收，静默超过截止时间的记录被回收且触发回调。
func TestExpireIdleActivityBoundary(t *testing.T) {
	var expiredMu sync.Mutex
	var expiredIDs []string
	m := NewManager(2)
	m.OnExpire = func(s Session) {
		expiredMu.Lock()
		expiredIDs = append(expiredIDs, s.ID)
		expiredMu.Unlock()
	}
	active, err := m.Acquire("10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	stale, err := m.Acquire("10.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// 活跃会话刚刚有完整帧活动；静默会话的 LastActive 被人为拨到 1 小时前。
	if !m.TouchAt(active.ID(), now) {
		t.Fatal("Touch active 失败")
	}
	m.mu.Lock()
	s := m.sessions[stale.ID()]
	s.LastActive = now.Add(-time.Hour)
	s.Touched = s.LastActive
	m.sessions[stale.ID()] = s
	m.mu.Unlock()

	removed := m.ExpireIdle(now.Add(-30 * time.Minute))
	if removed != 1 {
		t.Fatalf("应只回收 1 个过期会话，实际 %d", removed)
	}
	if m.Len() != 1 {
		t.Fatalf("活跃会话被误回收，len=%d", m.Len())
	}
	if _, ok := m.Get(active.ID()); !ok {
		t.Fatal("活跃会话记录丢失")
	}
	if _, ok := m.Get(stale.ID()); ok {
		t.Fatal("过期会话未被回收")
	}
	expiredMu.Lock()
	gotExpired := append([]string(nil), expiredIDs...)
	expiredMu.Unlock()
	if len(gotExpired) != 1 || gotExpired[0] != stale.ID() {
		t.Fatalf("OnExpire 回调记录错误: %v", gotExpired)
	}
	if st := m.Stats(); st.Expired != 1 {
		t.Fatalf("Expired 计数=%d，期望1", st.Expired)
	}
	active.Release()
}

// TestReaperRemovesOnlyStale 验证后台 Reaper 与 ExpireIdleDuration 接线。
func TestReaperRemovesOnlyStale(t *testing.T) {
	m := NewManager(2)
	fresh, err := m.Acquire("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	old, err := m.Acquire("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	s := m.sessions[old.ID()]
	s.LastActive = time.Now().UTC().Add(-time.Hour)
	m.sessions[old.ID()] = s
	m.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.StartReaper(ctx, 20*time.Millisecond, 30*time.Minute)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if m.Len() == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if m.Len() != 1 {
		t.Fatalf("Reaper 后应只剩活跃会话，len=%d", m.Len())
	}
	if _, ok := m.Get(fresh.ID()); !ok {
		t.Fatal("新鲜会话被 Reaper 误回收")
	}
	fresh.Release()
}

// TestSessionsSnapshotSorted 验证观察快照包含字段且按 ID 排序。
func TestSessionsSnapshotSorted(t *testing.T) {
	m := NewManager(8)
	var ids []string
	for i := 0; i < 5; i++ {
		l, err := m.Acquire("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, l.ID())
	}
	got := m.Sessions()
	if len(got) != 5 {
		t.Fatalf("快照长度=%d", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].ID > got[i].ID {
			t.Fatal("Sessions 未按 ID 排序")
		}
	}
	for _, id := range ids {
		m.Remove(id)
	}
}
