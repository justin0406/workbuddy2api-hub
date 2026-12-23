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
