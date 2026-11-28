package panel

import (
	"testing"
	"time"
)

func newTestLimiter() (*loginLimiter, *time.Time) {
	cur := time.Unix(1_800_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return cur }
	return l, &cur
}

func blowN(l *loginLimiter, n int) {
	for i := 0; i < n; i++ {
		l.recordFailure("1.2.3.4")
	}
}

func TestLoginLimiterBlocksAfterMaxFails(t *testing.T) {
	l, _ := newTestLimiter()
	for i := 0; i < loginMaxFails; i++ {
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatalf("attempt %d: blocked before threshold", i+1)
		}
		l.recordFailure("1.2.3.4")
	}
	ok, wait := l.allow("1.2.3.4")
	if ok {
		t.Fatal("block did not engage after max fails")
	}
	if wait <= 0 || wait > loginBaseBlock {
		t.Fatalf("retry-after out of range: %v", wait)
	}
	// 封禁期内时间推进，剩余时长单调递减。
	adv := 5 * time.Minute
	l.now = func() time.Time { return time.Unix(1_800_000_000, 0).Add(adv) }
	ok, wait2 := l.allow("1.2.3.4")
	if ok || wait2 >= wait {
		t.Fatalf("block should decay with time: %v -> %v", wait, wait2)
	}
}

func TestLoginLimiterEscalatesAndCaps(t *testing.T) {
	l, cur := newTestLimiter()
	blocks := []time.Duration{}
	for wave := 0; wave < 4; wave++ {
		// 推进到本轮封禁（若有）解除之后；不超过 GC 期，升级态应保留。
		*cur = cur.Add(loginMaxBlock + time.Minute)
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatalf("wave %d: should be unblocked before failing", wave)
		}
		blowN(l, loginMaxFails)
		ok, wait := l.allow("1.2.3.4")
		if ok {
			t.Fatalf("wave %d: should block", wave)
		}
		blocks = append(blocks, wait)
	}
	// 15min → 30min → 60min → 60min（封顶）。
	want := []time.Duration{loginBaseBlock, loginBaseBlock * 2, loginMaxBlock, loginMaxBlock}
	for i := range want {
		if blocks[i] != want[i] {
			t.Fatalf("wave %d block = %v, want %v (all: %v)", i, blocks[i], want[i], blocks)
		}
	}
}

func TestLoginLimiterIPsIndependent(t *testing.T) {
	l, _ := newTestLimiter()
	blowN(l, loginMaxFails)
	if ok, _ := l.allow("2.2.2.2"); !ok {
		t.Fatal("other IP should not be affected")
	}
}

func TestLoginLimiterSuccessClears(t *testing.T) {
	l, _ := newTestLimiter()
	blowN(l, loginMaxFails-1)
	l.recordSuccess("1.2.3.4")
	for i := 0; i < loginMaxFails-1; i++ {
		if ok, _ := l.allow("1.2.3.4"); !ok {
			t.Fatal("clean IP should pass")
		}
		l.recordFailure("1.2.3.4")
	}
	if ok, _ := l.allow("1.2.3.4"); !ok {
		t.Fatal("fresh count after success should not block yet")
	}
}

func TestLoginLimiterWindowExpiryResets(t *testing.T) {
	l, cur := newTestLimiter()
	blowN(l, loginMaxFails-1)
	*cur = cur.Add(loginWindow + time.Minute)
	blowN(l, loginMaxFails-1)
	if ok, _ := l.allow("1.2.3.4"); !ok {
		t.Fatal("old failures should have expired from the window")
	}
}

func TestLoginLimiterEscalationSurvivesQuietPeriod(t *testing.T) {
	// 升级态跨窗口保留：封禁解除后安静 20 分钟再爆满，时长应是升级值而非基础值。
	l, cur := newTestLimiter()
	blowN(l, loginMaxFails) // 第一轮：15m，升级态 30m
	*cur = cur.Add(loginBaseBlock + 20*time.Minute)
	if ok, _ := l.allow("1.2.3.4"); !ok {
		t.Fatal("should unblock after block expiry")
	}
	blowN(l, loginMaxFails)
	_, wait := l.allow("1.2.3.4")
	if wait != loginBaseBlock*2 {
		t.Fatalf("escalation lost across quiet period: block = %v, want %v", wait, loginBaseBlock*2)
	}
}

func TestLoginLimiterLazyGC(t *testing.T) {
	l, cur := newTestLimiter()
	blowN(l, loginMaxFails)
	*cur = cur.Add(loginGCAfter + time.Minute)
	if ok, _ := l.allow("1.2.3.4"); !ok {
		t.Fatal("entry should be pruned and IP allowed")
	}
	if got := l.size(); got != 0 {
		t.Fatalf("stale entry not pruned: %d entries", got)
	}
}
