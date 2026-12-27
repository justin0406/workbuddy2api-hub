package session

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// WB-07：节流窗口内 ResolveForModel / BindForModel 不刷新 lastActive（热路径不取写锁）；
// 超过 touchThrottle 后恢复滚动，绑定/模型语义不变。
func TestTouchAndBindThrottledOnFastPath(t *testing.T) {
	r := New(Config{
		TTL:       time.Minute,
		Store:     newCountingStore(),
		Available: func() []string { return []string{"a1", "a2"} },
	})
	r.BindForModel("k", "a1", "m1")
	key := normalizeKey("k")

	old := time.Now().Add(-2 * time.Second)
	r.mu.Lock()
	e := r.entries[key]
	e.lastActive = old
	e.lastMirror = old
	r.entries[key] = e
	r.mu.Unlock()

	if uid, ok := r.ResolveForModel("k", "m1"); !ok || uid != "a1" {
		t.Fatalf("resolve=%q ok=%v", uid, ok)
	}
	r.mu.RLock()
	got := r.entries[key].lastActive
	r.mu.RUnlock()
	if !got.Equal(old) {
		t.Fatalf("节流窗口内 Resolve 不应刷新 lastActive: got %v want %v", got, old)
	}

	r.BindForModel("k", "a1", "m1")
	r.mu.RLock()
	got = r.entries[key].lastActive
	r.mu.RUnlock()
	if !got.Equal(old) {
		t.Fatalf("节流窗口内 Bind 不应刷新 lastActive: got %v want %v", got, old)
	}

	// 超过节流窗口：Resolve 恢复滚动 lastActive + model。
	stale := time.Now().Add(-touchThrottle - time.Second)
	r.mu.Lock()
	e = r.entries[key]
	e.lastActive = stale
	r.entries[key] = e
	r.mu.Unlock()
	if uid, ok := r.ResolveForModel("k", "m1"); !ok || uid != "a1" {
		t.Fatalf("resolve=%q ok=%v", uid, ok)
	}
	r.mu.RLock()
	afterTouch := r.entries[key].lastActive
	r.mu.RUnlock()
	if !afterTouch.After(stale) {
		t.Fatalf("超过节流窗口后 Resolve 应刷新 lastActive")
	}

	// 超过节流窗口：Bind 恢复滚动。
	r.mu.Lock()
	e = r.entries[key]
	e.lastActive = stale
	e.lastMirror = time.Now()
	r.entries[key] = e
	r.mu.Unlock()
	r.BindForModel("k", "a1", "m1")
	r.mu.RLock()
	afterBind := r.entries[key].lastActive
	r.mu.RUnlock()
	if !afterBind.After(stale) {
		t.Fatalf("超过节流窗口后 Bind 应刷新 lastActive")
	}

	// 换模型时即便窗口内也应刷新 model 标（否则下次按旧模型 TTL 判定）。
	r.mu.Lock()
	e = r.entries[key]
	e.lastActive = time.Now()
	e.lastMirror = time.Now()
	e.model = "m1"
	r.entries[key] = e
	r.mu.Unlock()
	r.BindForModel("k", "a1", "m2")
	r.mu.RLock()
	gotModel := r.entries[key].model
	r.mu.RUnlock()
	if gotModel != "m2" {
		t.Fatalf("换模型不应被节流跳过: model=%q", gotModel)
	}
}

// WB-07：可用集合快照按模型多槽缓存，多模型交替不再每请求重建；并发读安全。
func TestAvailableSnapshotMultiModel(t *testing.T) {
	var c1, c2 atomic.Int32
	r := New(Config{
		TTL:                  time.Minute,
		Store:                newCountingStore(),
		AvailableSnapshotTTL: 500 * time.Millisecond,
		AvailableForModel: func(model string) []string {
			switch model {
			case "m1":
				c1.Add(1)
				return []string{"a1", "a2"}
			case "m2":
				c2.Add(1)
				return []string{"a2", "a1"}
			}
			return nil
		},
	})
	for i := 0; i < 10; i++ {
		if uid, ok := r.ResolveForModel("k1", "m1"); !ok || uid == "" {
			t.Fatalf("m1 resolve failed: %q %v", uid, ok)
		}
		if uid, ok := r.ResolveForModel("k2", "m2"); !ok || uid == "" {
			t.Fatalf("m2 resolve failed: %q %v", uid, ok)
		}
	}
	if c1.Load() != 1 || c2.Load() != 1 {
		t.Fatalf("多模型快照应各自只重建一次: m1=%d m2=%d", c1.Load(), c2.Load())
	}

	// 并发交替访问（-race 验证不可变快照 map 读路径）。
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if g%2 == 0 {
					r.ResolveForModel("k1", "m1")
				} else {
					r.ResolveForModel("k2", "m2")
				}
			}
		}(g)
	}
	wg.Wait()
	if c1.Load() > 2 || c2.Load() > 2 {
		t.Fatalf("并发命中不应惊群重建: m1=%d m2=%d", c1.Load(), c2.Load())
	}
}
