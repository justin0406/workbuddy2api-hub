package server

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// admitOnce 测试帮助：过闸并立刻把预留退掉（不关心结算的用例用它）。
func admitOnce(b *dailyBudget) (bool, string) {
	t, ok, why := b.admit()
	if ok {
		b.settle(t, 0, false)
	}
	return ok, why
}

func TestDailyBudgetStopsAtLimit(t *testing.T) {
	b := newDailyBudget(1)
	b.add(0.4, true)
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("under limit should pass")
	}
	b.add(0.6, true)
	if ok, _ := admitOnce(b); ok {
		t.Fatal("used == limit should reject")
	}
	used, limit, rejected, _ := b.snapshot()
	if used != 1 || limit != 1 || rejected != 1 {
		t.Fatalf("snapshot used=%v limit=%v rejected=%d", used, limit, rejected)
	}
	b.add(-3, true)
	b.add(5, false)
	used, _, _, _ = b.snapshot()
	if used != 1 {
		t.Fatalf("negative and unobserved must not move used, got %v", used)
	}
}

// TestBudgetAdmitReservesConcurrently 缺陷 1 的护栏：并发请求不得同时穿过闸门。
//
// 旧行为（纯 check-then-use）：64 个 goroutine 看见的都是 used=0 < limit，全部放行，
// 各自结算时把上限打穿。现在 admit 在同一把锁里「判 used+pending+reserve」并把
// pending 加上去，硬上界是「放行数 × 预留额 ≤ limit」。
//
// 变异判据：删掉 admit 里的 `b.pending += t.amount`（或改成只判 used+pending>=limit），
// allowed 会变成 64、pending 归零后仍为 0，本用例在第一个断言处红。
func TestBudgetAdmitReservesConcurrently(t *testing.T) {
	const (
		limit = 100.0
		n     = 64
	)
	b := newDailyBudget(limit)
	reserve := b.reserveLocked() // 冷启动基线 limit/10
	if want := limit / budgetReserveDiv; reserve != want {
		t.Fatalf("冷启动 reserve=%v want %v", reserve, want)
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		tickets []*budgetTicket
	)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if tk, ok, _ := b.admit(); ok {
				mu.Lock()
				tickets = append(tickets, tk)
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	allowed := len(tickets)
	// 硬上界：放行数 × 预留额不超过上限（冷启动 10 → 最多 10 个在途）。
	if float64(allowed)*reserve > limit+1e-9 {
		t.Fatalf("并发击穿：放行 %d 个 × 预留 %v > limit %v", allowed, reserve, limit)
	}
	if allowed != 10 {
		t.Fatalf("放行数=%d want 10（limit/reserve）", allowed)
	}
	pending, _ := b.budgetInflight()
	if want := float64(allowed) * reserve; pending != want {
		t.Fatalf("pending=%v want %v（每张票一份预留）", pending, want)
	}
	used, _, _, _ := b.snapshot()
	if used != 0 {
		t.Fatalf("未结算时 used 必须为 0，got %v", used)
	}

	// 逐张结算：预留全部退回，真实 credit 落到 used。
	for _, tk := range tickets {
		b.settle(tk, 20, true)
	}
	pending, _ = b.budgetInflight()
	if pending != 0 {
		t.Fatalf("结算后 pending 必须归零，got %v", pending)
	}
	used, _, _, _ = b.snapshot()
	if want := float64(allowed) * 20; used != want {
		t.Fatalf("used=%v want %v", used, want)
	}
}

// TestBudgetTicketHoldsSlotUntilSettled ticket 不释放就一直占着额度，
// 释放后下一个请求才能进来——这条钉住「ticket 必须由调用方无条件释放」。
func TestBudgetTicketHoldsSlotUntilSettled(t *testing.T) {
	b := newDailyBudget(20) // 冷启动 reserve=2
	var held []*budgetTicket
	for i := 0; i < 10; i++ {
		tk, ok, _ := b.admit()
		if !ok {
			t.Fatalf("第 %d 个并发应放行（pending=%v）", i, float64(i)*2)
		}
		held = append(held, tk)
	}
	if _, ok, _ := b.admit(); ok {
		t.Fatal("pending 已占满 limit，第 11 个必须被拒")
	}
	for _, tk := range held {
		b.settle(tk, 0, false)
	}
	if pending, _ := b.budgetInflight(); pending != 0 {
		t.Fatalf("释放后 pending=%v want 0", pending)
	}
	if _, ok, _ := b.admit(); !ok {
		t.Fatal("预留释放后应重新放行")
	}
}

// TestBudgetTicketSettleOnce 同一张票重复 settle 只退一次预留、只记一次账。
//
// 调用方既有正常结算，又有 defer settle(t,0,false) 兜底；两次都退就会把
// pending 扣成负数，等于凭空放大后面的额度。
func TestBudgetTicketSettleOnce(t *testing.T) {
	b := newDailyBudget(100)
	tk, ok, _ := b.admit()
	if !ok {
		t.Fatal("首个请求应放行")
	}
	b.settle(tk, 7, true)
	b.settle(tk, 7, true) // 重复结算：整次忽略
	if pending, _ := b.budgetInflight(); pending != 0 {
		t.Fatalf("重复 settle 后 pending=%v want 0（不得负扣）", pending)
	}
	used, _, _, _ := b.snapshot()
	if used != 7 {
		t.Fatalf("used=%v want 7（重复结算不得二次记账）", used)
	}
	// 兜底路径那种 0/false 的二次结算同样只能是空操作。
	b.settle(tk, 0, false)
	b.settle(tk, 0, false)
	if pending, _ := b.budgetInflight(); pending != 0 {
		t.Fatalf("兜底 settle 后 pending=%v want 0", pending)
	}
}

// TestBudgetAddIsRecordOnly add 保留为兼容入口（logging.go 的 chatStat.done 在调），
// 只记账、不退预留。
func TestBudgetAddIsRecordOnly(t *testing.T) {
	b := newDailyBudget(100)
	tk, ok, _ := b.admit()
	if !ok {
		t.Fatal("应放行")
	}
	b.add(5, true)
	if pending, _ := b.budgetInflight(); pending != 10 {
		t.Fatalf("add 不应动 pending，got %v want 10", pending)
	}
	if used, _, _, _ := b.snapshot(); used != 5 {
		t.Fatalf("used=%v want 5", used)
	}
	b.settle(tk, 0, false)
	if pending, _ := b.budgetInflight(); pending != 0 {
		t.Fatalf("释放后 pending=%v want 0", pending)
	}
}

// TestBudgetReserveLearnsAndClamps reserve 自学习：EWMA 逼近实测 credit，
// 只吃 observed && credit > 0 的样本，并钳到 limit。
func TestBudgetReserveLearnsAndClamps(t *testing.T) {
	b := newDailyBudget(100)
	if got := b.reserveLocked(); got != 10 {
		t.Fatalf("冷启动 reserve=%v want 10", got)
	}
	// 0.8*10 + 0.2*20 = 12
	b.settle(nil, 20, true)
	if got := b.reserveLocked(); math.Abs(got-12) > 1e-9 {
		t.Fatalf("一次 20 分样本后 reserve=%v want 12", got)
	}
	// 未观测与负值不参与学习。
	b.settle(nil, 1000, false)
	b.settle(nil, -5, true)
	if got := b.reserveLocked(); math.Abs(got-12) > 1e-9 {
		t.Fatalf("未观测/负 credit 不得改 reserve，got %v", got)
	}
	// 异常大的扣费不得把 reserve 抬过 limit（否则之后每个请求必然被拒）。
	b.settle(nil, 1e6, true)
	if got := b.reserveLocked(); got != 100 {
		t.Fatalf("reserve 必须钳到 limit=100，got %v", got)
	}
	// 上限调小后旧 reserve 不能比 limit 还大。
	s := newDailyBudget(100)
	s.settle(nil, 1e6, true) // reserve = 100
	s.setLimit(8)
	if got := s.reserveLocked(); got != 8 {
		t.Fatalf("limit 调小后 reserve=%v want 8", got)
	}
}

// TestBudgetGateOffHasNoReservation limit<=0（闸关）时零预留，行为与旧版一致。
func TestBudgetGateOffHasNoReservation(t *testing.T) {
	b := newDailyBudget(0)
	b.settle(nil, 50, true) // 闸关不影响记账口径
	tk, ok, _ := b.admit()
	if !ok || tk != nil {
		t.Fatalf("闸关时不应发 ticket/占预留：ticket=%v ok=%v", tk, ok)
	}
	pending, reserve := b.budgetInflight()
	if pending != 0 || reserve != 0 {
		t.Fatalf("闸关时 pending=%v reserve=%v，want 0/0", pending, reserve)
	}
}

// TestDailyBudgetBurstGuard issue #229：5 分钟窗口内耗分达阈值就拒，窗口外的旧样本不再计入。
func TestDailyBudgetBurstGuard(t *testing.T) {
	b := newDailyBudget(0) // 日上限关闭，只有突发闸
	b.setGuards(30, 0)
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("空窗口应放行")
	}
	b.add(20, true)
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("20 < 30 应放行")
	}
	b.add(12, true)
	ok, why := admitOnce(b)
	if ok {
		t.Fatal("32 >= 30 应被拒")
	}
	if !strings.Contains(why, "burst") {
		t.Fatalf("拒因未标明突发闸: %q", why)
	}
	_, _, _, last := b.snapshot()
	if last != "burst" {
		t.Fatalf("lastReject=%q want burst", last)
	}
	// 样本移出窗口后自愈（不必等自然日重置）。
	b.mu.Lock()
	for i := range b.burst {
		b.burst[i].at = time.Now().Add(-budgetBurstWindow - time.Second)
	}
	b.mu.Unlock()
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("窗口外样本应失效并放行")
	}
}

// TestDailyBudgetCacheGuard issue #229：连续 5 轮低命中率触发 60s 冷却，恢复一轮即清零。
func TestDailyBudgetCacheGuard(t *testing.T) {
	b := newDailyBudget(0)
	b.setGuards(0, 10) // 命中率低于 10% 算低
	// 未观测样本（上游没给缓存字段）不参与判定。
	for i := 0; i < 10; i++ {
		b.observeCache(0, 100, false)
	}
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("未观测样本不应触发缓存闸")
	}
	for i := 0; i < 4; i++ {
		b.observeCache(1, 99, true) // 1%
	}
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("4 轮不应触发（阈值 5 轮）")
	}
	b.observeCache(1, 99, true)
	ok, why := admitOnce(b)
	if ok {
		t.Fatal("连续 5 轮低命中率应被拒")
	}
	if !strings.Contains(why, "cache") {
		t.Fatalf("拒因未标明缓存闸: %q", why)
	}
	// 冷却过期后放行（半开探测，避免永久锁死）。
	b.mu.Lock()
	b.cacheCoolTill = time.Now().Add(-time.Second)
	b.mu.Unlock()
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("冷却过期后应放行")
	}
	// 一轮好命中率把连败清零。
	b.observeCache(90, 10, true)
	b.mu.Lock()
	streak := b.cacheStreak
	b.mu.Unlock()
	if streak != 0 {
		t.Fatalf("好命中率应清零连败，streak=%d", streak)
	}
}

// TestDailyBudgetGuardsOffByDefault 两道闸缺省关闭，行为与旧版一致。
func TestDailyBudgetGuardsOffByDefault(t *testing.T) {
	b := newDailyBudget(0)
	b.add(1000, true)
	for i := 0; i < 10; i++ {
		b.observeCache(0, 1000, true)
	}
	if ok, _ := admitOnce(b); !ok {
		t.Fatal("闸默认关闭时不得拒绝")
	}
}

// TestChatCompletionsReleasesReservationOnEarlyReturn 早退路径也必须退还预留：
// defer settle 兜底之后，body 不合法这种「拿到 ticket 才失败」的请求不会把
// pending 永久占住（否则闸会自己锁死自己）。
func TestChatCompletionsReleasesReservationOnEarlyReturn(t *testing.T) {
	h := &Handler{budget: newDailyBudget(100)}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader("POST /v1/chat/completions HTTP/1.1")) // 入站不是 JSON
	w := httptest.NewRecorder()
	h.chatCompletions(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400（body 不是 JSON）", w.Code)
	}
	if pending, _ := h.budget.budgetInflight(); pending != 0 {
		t.Fatalf("早退后 pending=%v want 0（ticket 漏还）", pending)
	}
}

// TestChatCompletionsSkipsSecondReservation 上下文已 admitted（上游入口为托管出图
// 放过一次）时，对话一步不得再预留第二份：同一请求两份预留等于凭空吃掉一个并发坑位。
func TestChatCompletionsSkipsSecondReservation(t *testing.T) {
	b := newDailyBudget(10)
	b.add(10, true) // 当日已用满，任何新预留都该被拒
	h := &Handler{budget: b}
	body := strings.NewReader("not json")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)

	w := httptest.NewRecorder()
	h.chatCompletions(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("未 admitted 时 status=%d want 429（到顶）", w.Code)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("not json"))
	req2 = req2.WithContext(context.WithValue(req2.Context(), budgetAdmittedKey{}, true))
	w2 := httptest.NewRecorder()
	h.chatCompletions(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("已 admitted 时 status=%d want 400（跳过闸门，不再预留）", w2.Code)
	}
}
