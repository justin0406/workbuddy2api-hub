package panel

import (
	"fmt"
	"testing"
	"time"
)

// TestLoginLimiterSweepsStaleBuckets 扫段爆破（每次换一个 IP）不能把分桶表撑成
// 无界内存：条目超阈值时必须清掉长期无交互的桶，但封禁中的桶要保留（否则
// 换个新 IP 打一次就能把封禁表洗掉）。
func TestLoginLimiterSweepsStaleBuckets(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }

	// 造一批「很久以前见过」的桶，外加一个仍在封禁中的桶。
	for i := 0; i < loginSweepThreshold+50; i++ {
		l.entries[fmt.Sprintf("198.51.100.%d", i)] = &loginFail{
			lastSeen:     now.Add(-48 * time.Hour),
			windowStart:  now.Add(-48 * time.Hour),
			blockDur:     loginBaseBlock,
			blockedUntil: time.Time{},
		}
	}
	l.entries["203.0.113.7"] = &loginFail{
		lastSeen:     now.Add(-48 * time.Hour),
		windowStart:  now.Add(-48 * time.Hour),
		blockDur:     loginBaseBlock,
		blockedUntil: now.Add(10 * time.Minute),
	}

	if ok, _ := l.allow("192.0.2.9"); !ok { // 触发清扫
		t.Fatal("首次登录应放行")
	}
	l.recordFailure("192.0.2.9") // 新桶由失败登记创建（allow 本身不建桶）

	if got := l.size(); got > 8 {
		t.Fatalf("陈旧桶没被清掉：剩余 %d 条（阈值 %d）", got, loginSweepThreshold)
	}
	if _, ok := l.entries["203.0.113.7"]; !ok {
		t.Fatal("封禁中的桶被清扫掉了（换 IP 即可洗白）")
	}
	if _, ok := l.entries["192.0.2.9"]; !ok {
		t.Fatal("本次请求的桶不应被清掉")
	}
}
