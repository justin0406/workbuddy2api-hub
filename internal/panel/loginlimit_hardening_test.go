package panel

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// 限速桶取 XFF **末段**（代理追加的真实对端）：客户端自填的首段不能再换桶。
func TestRemoteIPUsesLastForwardedHop(t *testing.T) {
	mk := func(remoteAddr, xff string) string {
		req := httptest.NewRequest("GET", "/panel/api/overview", nil)
		req.RemoteAddr = remoteAddr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		return remoteIP(req)
	}
	// 客户端伪造首段、Caddy 追加真实对端：必须取末段。
	if got := mk("127.0.0.1:5000", "1.1.1.1, 203.0.113.7"); got != "203.0.113.7" {
		t.Fatalf("应取 XFF 末段（代理追加的真实对端），got %q", got)
	}
	// 每请求换一个假首段，桶键不变（限速绕不过去）。
	a := mk("127.0.0.1:5000", "9.9.9.1, 203.0.113.7")
	b := mk("127.0.0.1:5000", "9.9.9.2, 203.0.113.7")
	if a != b {
		t.Fatalf("伪造首段不应换桶: %q vs %q", a, b)
	}
	// 单段 XFF（无代理追加）行为不变。
	if got := mk("192.168.65.1:54321", "2409:8a34::1"); got != "2409:8a34::1" {
		t.Fatalf("单段 XFF 应原样取用, got %q", got)
	}
	// 末段不是合法 IP → 当作没有，回落对端（不让垃圾串当桶键）。
	if got := mk("127.0.0.1:5000", "1.1.1.1, not-an-ip"); got != "127.0.0.1" {
		t.Fatalf("非法末段应回落对端, got %q", got)
	}
}

// 全局失败闸：每个 IP 都凑不满 5 次，但总数到点就整体封禁。
func TestLoginLimiterGlobalCap(t *testing.T) {
	l, _ := newTestLimiter()
	if l.globalMaxFails <= 0 {
		t.Fatal("全局闸缺省应开启")
	}
	// 100 个不同 IP、每个 4 次失败：单桶都不封，全局到点封。
	for i := 0; i < l.globalMaxFails; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i%250)
		l.recordFailure(ip)
	}
	if ok, wait := l.allow("203.0.113.99"); ok || wait <= 0 {
		t.Fatalf("全局失败到点后任何 IP 都应被拦（wait=%v）", wait)
	}
	// 成功登录不影响已生效的全局封禁，但会清零计数（下一轮重新计）。
	l.recordSuccess("203.0.113.99")
	if ok, _ := l.allow("203.0.113.99"); ok {
		t.Fatal("全局封禁期内成功记录不应解封")
	}
}

// 分桶表硬上限：伪造百万级 IP 不能把表撑成无界内存。
func TestLoginLimiterEntriesHardCap(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }
	for i := 0; i < loginMaxEntries*2; i++ {
		l.recordFailure(fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255))
	}
	if got := l.size(); got > loginMaxEntries {
		t.Fatalf("分桶表必须被硬上限封住（%d），实际 %d", loginMaxEntries, got)
	}
}

// trimLocked：一次排序完成淘汰（原 O(n²)），且语义不变——
// 未封禁的最久未交互先删；全在封禁中才动封禁中最旧的；封禁中的桶优先保留。
func TestLoginLimiterTrimEvictsOldestUnblockedFirst(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	target := loginMaxEntries * 7 / 8
	mk := func() *loginLimiter {
		l := newLoginLimiter()
		l.now = func() time.Time { return now }
		return l
	}

	// 1) 混合表：最旧的 500 条在封禁中，其余未封禁；应只淘汰未封禁中最旧的一批。
	l := mk()
	total := loginMaxEntries + 10
	for i := 0; i < total; i++ {
		e := &loginFail{lastSeen: now.Add(-time.Duration(i) * time.Second), windowStart: now, blockDur: loginBaseBlock}
		if i < 500 {
			e.blockedUntil = now.Add(time.Hour)
		}
		l.entries[fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255)] = e
	}
	l.trimLocked(now)
	if got := len(l.entries); got != target {
		t.Fatalf("trim 后应留 %d 条，实际 %d", target, got)
	}
	for i := 0; i < 500; i++ {
		if _, ok := l.entries[fmt.Sprintf("10.%d.%d.%d", 0, (i>>8)&255, i&255)]; !ok {
			t.Fatalf("封禁中的桶 #%d 被误删（应优先淘汰未封禁桶）", i)
		}
	}
	// 未封禁中还有比被封禁桶更旧的被删掉；剩下的未封禁条目的 lastSeen 必须都不早于已删条目。
	var minKept, maxEvicted time.Time
	for _, e := range l.entries {
		if now.Before(e.blockedUntil) {
			continue
		}
		if minKept.IsZero() || e.lastSeen.Before(minKept) {
			minKept = e.lastSeen
		}
	}
	for i := 0; i < total; i++ {
		ip := fmt.Sprintf("10.%d.%d.%d", (i>>16)&255, (i>>8)&255, i&255)
		if _, ok := l.entries[ip]; ok {
			continue
		}
		ls := now.Add(-time.Duration(i) * time.Second)
		if maxEvicted.IsZero() || ls.After(maxEvicted) {
			maxEvicted = ls
		}
	}
	if !maxEvicted.Before(minKept) {
		t.Fatalf("淘汰顺序应严格按 lastSeen 从旧到新（maxEvicted=%v minKept=%v）", maxEvicted, minKept)
	}

	// 2) 全封禁表：只能淘汰封禁中最旧的，保留最新 target 条。
	l2 := mk()
	for i := 0; i < total; i++ {
		l2.entries[fmt.Sprintf("10.1.%d.%d", (i>>8)&255, i&255)] = &loginFail{
			lastSeen: now.Add(-time.Duration(i) * time.Second), windowStart: now,
			blockDur: loginBaseBlock, blockedUntil: now.Add(time.Hour),
		}
	}
	l2.trimLocked(now)
	if got := len(l2.entries); got != target {
		t.Fatalf("全封禁 trim 后应留 %d 条，实际 %d", target, got)
	}
	if _, ok := l2.entries["10.1.0.0"]; !ok {
		t.Fatal("最新的封禁桶不应被淘汰")
	}
	if _, ok := l2.entries[fmt.Sprintf("10.1.%d.%d", ((total-1)>>8)&255, (total-1)&255)]; ok {
		t.Fatal("最旧的封禁桶应被淘汰")
	}
}
