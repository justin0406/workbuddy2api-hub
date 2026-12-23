package session

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/redisstore"
)

// 会话键统一派生：内存 map 里只存定长派生键，客户端原值（长度/字符集不受控）不进表。
func TestKeysAreDerivedAndFixedLength(t *testing.T) {
	r := routerWith(newCountingStore(), []string{"a1"}, time.Minute)
	huge := strings.Repeat("x", 1<<20) // 1MB 的会话键：原值入表就是内存炸弹
	r.Bind(huge, "a1")
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(r.entries))
	}
	for k := range r.entries {
		if len(k) != 32 {
			t.Fatalf("表内键长 = %d，want 32（sha256 前 16 字节 hex）", len(k))
		}
		if k == huge {
			t.Fatal("客户端原值不得作为表键")
		}
	}
	if _, ok := r.entries[normalizeKey(huge)]; !ok {
		t.Fatal("派生键应在表内")
	}
	if StoreKey(huge) != normalizeKey(huge) {
		t.Fatal("StoreKey 与内部派生口径必须一致")
	}
}

// 条数硬上限：超限按 lastActive 淘汰最旧的绑定，总量永不越界。
func TestEntryCapEvictsOldest(t *testing.T) {
	r := New(Config{
		TTL:        time.Minute,
		Store:      redisstore.Noop{},
		Available:  func() []string { return []string{"a1"} },
		MaxEntries: 3,
	})
	if r.Cap() != 3 {
		t.Fatalf("Cap = %d, want 3", r.Cap())
	}
	for i := 0; i < 10; i++ {
		r.Bind(fmt.Sprintf("k%d", i), "a1")
		time.Sleep(time.Millisecond) // 让 lastActive 有先后
	}
	if got := r.Count(); got != 3 {
		t.Fatalf("Count = %d, want 3（硬上限）", got)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for i := 0; i < 7; i++ {
		if _, ok := r.entries[normalizeKey(fmt.Sprintf("k%d", i))]; ok {
			t.Fatalf("k%d 应已被淘汰（最旧优先）", i)
		}
	}
	for i := 7; i < 10; i++ {
		if _, ok := r.entries[normalizeKey(fmt.Sprintf("k%d", i))]; !ok {
			t.Fatalf("k%d 应仍在表内", i)
		}
	}
}

// 入口先 GC：过期绑定在 Resolve/Bind/Unbind 入口被清掉（按 GCInterval 节流，
// 条目数达上限时立即清），不靠后台 5m ticker 兜。
func TestEntryGCOnAccess(t *testing.T) {
	r := New(Config{
		TTL:        10 * time.Millisecond,
		GCInterval: time.Millisecond,
		Store:      redisstore.Noop{},
		Available:  func() []string { return []string{"a1"} },
	})
	r.Bind("old", "a1")
	time.Sleep(30 * time.Millisecond)
	// 入口 GC 之后表应为空（过期条目被清），新键照常分配。
	if _, ok := r.Resolve("fresh"); !ok {
		t.Fatal("新会话应能分配")
	}
	r.mu.RLock()
	_, stillOld := r.entries[normalizeKey("old")]
	r.mu.RUnlock()
	if stillOld {
		t.Fatal("过期绑定应在入口 GC 中被清掉")
	}
}
