package server

import (
	"strings"
	"testing"
	"time"
)

// M4：预算闸的 shadow（试运行）模式。
//
// 这套用例守的是两条独立的语义，任何一条错了调阈值就没有依据：
//  1. shadow 开 → 闸门照样判定、照样记「本应拒绝」，但**必须放行**；
//  2. shadow 开 → rejected（真拒绝）**绝不增长**，两套计数不能串。

func TestBudgetShadowDailyPassesButCounts(t *testing.T) {
	b := newDailyBudget(10).withShadow(true)
	// 打到超限：先记一笔 used，超过 limit 后每个请求都是「本应拒绝」。
	b.settle(nil, 50, true)

	before := b.shadowRejectedLocked()
	tk, ok, msg := b.admit()
	if !ok {
		t.Fatalf("shadow 模式下必须放行，却被拒：%q", msg)
	}
	if tk == nil {
		// 放行时仍要预留（否则 used+pending 的账就断了，shadow 的观测值全是假的）
		t.Fatal("shadow 放行也必须发 ticket 预留额度")
	}
	b.settle(tk, 0, false)
	if got := b.shadowRejectedLocked(); got != before+1 {
		t.Fatalf("本应拒绝计数应 +1，got %d want %d", got, before+1)
	}
	used, _, rejected, _ := b.snapshot()
	if rejected != 0 {
		t.Fatalf("shadow 模式下 rejected 不得增长，got %d", rejected)
	}
	if used < 50 {
		t.Fatalf("used 不应被 shadow 影响，got %v", used)
	}
	if _, _, last := b.shadowSnapshot(); last != "daily" {
		t.Fatalf("lastShadow 应为 daily，got %q", last)
	}
}

func TestBudgetShadowBurstAndCache(t *testing.T) {
	// 突发闸：窗口内累计超过限额即命中。
	b := newDailyBudget(0).withShadow(true)
	b.setGuards(5, 0)
	for i := 0; i < 3; i++ {
		tk, ok, _ := b.admit()
		if !ok {
			t.Fatalf("第 %d 次放行失败", i)
		}
		b.settle(tk, 4, true) // 累计 12 > 5
	}
	tk, ok, msg := b.admit()
	if !ok {
		t.Fatalf("shadow 下突发闸也必须放行，got %q", msg)
	}
	b.settle(tk, 0, false)
	if last := shadowLastOf(b); last != "burst" {
		t.Fatalf("lastShadow 应为 burst，got %q", last)
	}

	// 缓存率闸：连败 5 轮后冷却。
	c := newDailyBudget(0).withShadow(true)
	c.setGuards(0, 90)
	for i := 0; i < budgetCacheStreak; i++ {
		c.observeCache(0, 100, true)
	}
	c.mu.Lock()
	cooling := time.Now().Before(c.cacheCoolTill)
	c.mu.Unlock()
	if !cooling {
		t.Fatal("连败 5 轮后应进入缓存冷却，前置条件不成立")
	}
	tk2, ok2, msg2 := c.admit()
	if !ok2 {
		t.Fatalf("shadow 下缓存闸也必须放行，got %q", msg2)
	}
	c.settle(tk2, 0, false)
	if last := shadowLastOf(c); last != "cache" {
		t.Fatalf("lastShadow 应为 cache，got %q", last)
	}
}

func TestBudgetShadowOffStillRejects(t *testing.T) {
	// 对照组：同一组输入，关掉 shadow 就必须拒——否则上面的放行可能来自别的原因。
	b := newDailyBudget(10)
	b.settle(nil, 50, true)
	if _, ok, _ := b.admit(); ok {
		t.Fatal("非 shadow 模式下超限必须拒绝")
	}
	if _, hits, _ := b.shadowSnapshot(); hits != 0 {
		t.Fatalf("非 shadow 不得记 shadow 计数，got %d", hits)
	}
	if _, _, rejected, _ := b.snapshot(); rejected != 1 {
		t.Fatalf("rejected 应 +1，got %d", rejected)
	}
}

func TestSetBudgetShadowHotSwitch(t *testing.T) {
	h := &Handler{budget: newDailyBudget(10)}
	h.budget.settle(nil, 50, true)

	if _, ok, _ := h.budget.admit(); ok {
		t.Fatal("强制模式下超限应拒绝")
	}
	h.SetBudgetShadow(true)
	tk, ok, _ := h.budget.admit()
	if !ok {
		t.Fatal("切到 shadow 后应放行")
	}
	h.budget.settle(tk, 0, false)
	h.SetBudgetShadow(false)
	if _, ok, _ := h.budget.admit(); ok {
		t.Fatal("切回强制后应立刻恢复拦截")
	}
}

func TestBudgetShadowPromMetrics(t *testing.T) {
	b := newDailyBudget(10).withShadow(true)
	b.settle(nil, 50, true)
	for i := 0; i < 2; i++ {
		tk, _, _ := b.admit()
		b.settle(tk, 0, false)
	}
	on, hits, last := b.shadowSnapshot()
	out := writePromMetrics(MetricsSnapshot{}, nil, 0, 0, false, on, hits, last)
	for _, want := range []string{
		"wb2api_budget_shadow_active 1",
		`wb2api_budget_shadow_rejected_total{reason="daily"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("prom 输出缺少 %q：\n%s", want, out)
		}
	}
	// 关闭态必须是显式的 0，不能靠「没有这个指标」表达——抓不到=没开 与 抓到0=开了没命中
	// 在调阈值时是两回事。
	out2 := writePromMetrics(MetricsSnapshot{}, nil, 0, 0, false, false, 0, "")
	if !strings.Contains(out2, "wb2api_budget_shadow_active 0") {
		t.Fatal("shadow 关闭时应显式输出 0")
	}
	if !strings.Contains(out2, `reason="none"`) {
		t.Fatal("从未命中时 reason 应为 none")
	}
}

// ---- 测试辅助 ----

func (b *dailyBudget) shadowRejectedLocked() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.shadowRejected
}

func shadowLastOf(b *dailyBudget) string {
	_, _, last := b.shadowSnapshot()
	return last
}
