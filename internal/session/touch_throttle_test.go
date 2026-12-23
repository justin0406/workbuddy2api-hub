package session

import (
	"testing"
	"time"
)

// 绑定值未变时，镜像按 touchMirrorInterval 节流：快路径每请求一次 SetBind 会把
// Redis 写放大到与 QPS 同阶（公网 TLS RTT 50~300ms）。
func TestTouchMirrorThrottled(t *testing.T) {
	st := newCountingStore()
	r := routerWith(st, []string{"a1", "a2"}, time.Minute)
	uid, ok := r.Resolve("c1")
	if !ok {
		t.Fatal("首次分配应成功")
	}
	st.mu.Lock()
	first := st.setBinds
	st.mu.Unlock()
	if first < 1 {
		t.Fatalf("首次分配应镜像一次, got %d", first)
	}
	// 快路径连打 20 次：绑定未变，30s 内不该再镜像。
	for i := 0; i < 20; i++ {
		if got, _ := r.Resolve("c1"); got != uid {
			t.Fatalf("快路径应稳定命中同一账号, got %q want %q", got, uid)
		}
	}
	// Bind 同值（粘性跟随最终成功号，每请求都会走）同样节流。
	r.Bind("c1", uid)
	st.mu.Lock()
	extra := st.setBinds - first
	st.mu.Unlock()
	if extra != 0 {
		t.Fatalf("30s 内绑定未变时不应重复镜像, extra SetBind=%d", extra)
	}

	// 超过节流窗口后恢复镜像（保证 Redis 侧 TTL 会被续上）。
	key := normalizeKey("c1")
	r.mu.Lock()
	e := r.entries[key]
	e.lastMirror = time.Now().Add(-touchMirrorInterval - time.Second)
	r.entries[key] = e
	r.mu.Unlock()
	r.touch(key, uid, time.Now(), "")
	st.mu.Lock()
	after := st.setBinds
	st.mu.Unlock()
	if after != first+1 {
		t.Fatalf("超过节流窗口后应恢复镜像, setBinds=%d want %d", after, first+1)
	}
}
