package session

import (
	"sync/atomic"
	"testing"
	"time"
)

// 可用集合快照：TTL 内不重复向 pool 要列表（快路径每请求一次 → 每 TTL 一次）。
func TestAvailableSnapshotCachesWithinTTL(t *testing.T) {
	var calls atomic.Int32
	avail := []string{"a1", "a2"}
	r := New(Config{
		TTL:                  time.Minute,
		Store:                newCountingStore(),
		Available:            func() []string { calls.Add(1); return avail },
		AvailableSnapshotTTL: 200 * time.Millisecond,
	})
	for i := 0; i < 20; i++ {
		if _, ok := r.Resolve("c1"); !ok {
			t.Fatal("应分配成功")
		}
	}
	if n := calls.Load(); n > 3 {
		t.Fatalf("TTL 内应复用快照，实际向 pool 取了 %d 次", n)
	}

	// 超过 TTL 后重新取：可用集合变化能被看见。
	time.Sleep(250 * time.Millisecond)
	avail = []string{"a2"}
	if uid, ok := r.Resolve("c1"); !ok || uid != "a2" {
		t.Fatalf("快照过期后应看到新的可用集合, got %q ok=%v", uid, ok)
	}
}

// 未启用快照（TTL=0）时行为与引入前一致：每次现算。
func TestAvailableSnapshotDisabledByDefault(t *testing.T) {
	var calls atomic.Int32
	r := New(Config{
		TTL:       time.Minute,
		Store:     newCountingStore(),
		Available: func() []string { calls.Add(1); return []string{"a1"} },
	})
	for i := 0; i < 5; i++ {
		r.Resolve("c1")
	}
	if n := calls.Load(); n < 5 {
		t.Fatalf("未启用快照时每次都应现算, calls=%d", n)
	}
}

// leadCount 与 entries 必须一致：绑定/解绑/淘汰后「空闲账号」判定不能漂。
func TestLeadCountTracksEntries(t *testing.T) {
	st := newCountingStore()
	r := routerWith(st, []string{"a1", "a2", "a3"}, time.Minute)
	r.Bind("c1", "a1")
	r.Bind("c2", "a1")
	r.Bind("c3", "a2")
	r.mu.RLock()
	lc := map[string]int{}
	for k, v := range r.leadCount {
		lc[k] = v
	}
	n := len(r.entries)
	r.mu.RUnlock()
	if n != 3 || lc["a1"] != 2 || lc["a2"] != 1 || lc["a3"] != 0 {
		t.Fatalf("leadCount 与 entries 不一致: entries=%d leadCount=%v", n, lc)
	}
	r.Unbind("c1")
	r.Unbind("c2")
	r.Unbind("c3")
	r.mu.RLock()
	left := len(r.leadCount)
	r.mu.RUnlock()
	if left != 0 {
		t.Fatalf("全部解绑后 leadCount 应为空, got %d: %v", left, r.leadCount)
	}
}
