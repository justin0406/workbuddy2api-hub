package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// WB-08：批量记账与逐方法调用落账结果一致（同一次加锁完成全部字段）。
func TestApplyAttemptAccountingMatchesIndividualMethods(t *testing.T) {
	mk := func() *Pool {
		p := New("")
		p.SetModelQuotaSkipPercent(50)
		p.Add(&auth.Auth{UID: "u1", AccessToken: "a", ExpiresAt: 9999999999})
		p.mu.Lock()
		e := p.byUID["u1"]
		e.fails = 3
		e.retryCount = 2
		e.softStreak = 4
		e.modelCooldowns = map[string]modelCooldown{
			"m1": {Until: time.Now().Add(time.Hour), Reason: "11102 model not found"},
			"m3": {Until: time.Now().Add(time.Hour), Reason: "11102 other"},
		}
		e.credits = 10
		e.creditsExpiring = 10
		e.creditsEarliestRemaining = 10
		p.mu.Unlock()
		return p
	}
	p1, p2 := mk(), mk()
	now := time.Now()
	reset := now.Add(time.Hour)
	delta := TokenUsageDelta{
		Model: "m1", HasPromptTokens: true, PromptTokens: 10,
		HasCompletionTokens: true, CompletionTokens: 5, HasTotalTokens: true, TotalTokens: 15,
		HasLatencyMs: true, LatencyMs: 1200, HasTokensPerSecond: true, TokensPerSecond: 42,
	}

	// 逐方法
	p1.NoteSuccess("u1")
	p1.BlockModelClear("u1", "m1")
	p1.RecordTokenUsage("u1", delta)
	p1.NoteLatency("u1", 800)
	p1.NoteModelCost("u1", "m1", 1.5, 15)
	p1.NoteModelQuota("u1", "m2", 80, reset)

	// 批量（单次加锁）
	p2.ApplyAttemptAccounting("u1", AttemptAccounting{
		Success: true, ClearModel: "m1",
		RecordUsage: true, Delta: delta, TTFBMs: 800,
		CostModel: "m1", HasCredit: true, Credit: 1.5, Tokens: 15,
		QuotaModel: "m2", QuotaPercent: 80, QuotaReset: reset,
	})

	p1.mu.RLock()
	e1 := p1.byUID["u1"]
	p2.mu.RLock()
	e2 := p2.byUID["u1"]
	defer p1.mu.RUnlock()
	defer p2.mu.RUnlock()

	if e1.successCount != 1 || e2.successCount != 1 || e2.fails != 0 || e2.softStreak != 0 || e2.retryCount != 0 {
		t.Fatalf("成功计数不一致: e1(success=%d fails=%d) e2(success=%d fails=%d soft=%d retry=%d)",
			e1.successCount, e1.fails, e2.successCount, e2.fails, e2.softStreak, e2.retryCount)
	}
	if _, ok := e2.modelCooldowns["m1"]; ok {
		t.Fatal("11102 负缓存应被清除")
	}
	if _, ok := e2.modelCooldowns["m3"]; !ok {
		t.Fatal("其他模型负缓存不受影响")
	}
	if mc, ok := e2.modelCooldowns["m2"]; !ok || !mc.Until.Equal(reset) || mc.Reason == "" {
		t.Fatalf("quota 停车应按批写入: %+v ok=%v", mc, ok)
	}
	if e2.tokenUsage.RequestCount != e1.tokenUsage.RequestCount || e2.tokenUsage.TotalTokens != 15 ||
		e2.tokenUsage.LastLatencyMs != e1.tokenUsage.LastLatencyMs || e2.tokenUsage.LastModel != "m1" {
		t.Fatalf("tokenUsage 不一致: e1=%+v e2=%+v", e1.tokenUsage, e2.tokenUsage)
	}
	if e2.latencyEWMA != e1.latencyEWMA || !e2.hasLatency {
		t.Fatalf("latency EWMA 不一致: e1=%v e2=%v", e1.latencyEWMA, e2.latencyEWMA)
	}
	c1, c2 := e1.modelCost["m1"], e2.modelCost["m1"]
	if c2.Samples != c1.Samples || c2.CostPer1k != c1.CostPer1k || c2.WinTokens != c1.WinTokens {
		t.Fatalf("modelCost 不一致: e1=%+v e2=%+v", c1, c2)
	}
	if e1.credits != e2.credits || e1.creditsExpiring != e2.creditsExpiring {
		t.Fatalf("credits 不一致: e1(%d,%d) e2(%d,%d)", e1.credits, e1.creditsExpiring, e2.credits, e2.creditsExpiring)
	}
}

// 批量 API 全零字段不取锁/不改状态；账号不存在静默忽略；AcquireWithEstimate 超限不预扣。
func TestApplyAttemptAccountingEdgeAndAcquireEstimate(t *testing.T) {
	p := New("")
	p.SetMaxTPM(100)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "a", ExpiresAt: 9999999999})
	p.ApplyAttemptAccounting("u1", AttemptAccounting{})
	p.ApplyAttemptAccounting("missing", AttemptAccounting{Success: true})
	p.mu.RLock()
	e := p.byUID["u1"]
	if e.successCount != 0 || e.hasLatency {
		p.mu.RUnlock()
		t.Fatal("全零/不存在账号不应改状态")
	}
	p.mu.RUnlock()

	p.SetMaxInFlight(1)
	if !p.AcquireWithEstimate("u1", 60) {
		t.Fatal("首个在途名额应成功")
	}
	if p.AcquireWithEstimate("u1", 60) {
		t.Fatal("在途已满时 AcquireWithEstimate 应失败")
	}
	p.mu.RLock()
	c := p.tpm["u1"]
	p.mu.RUnlock()
	if c == nil {
		t.Fatal("第一次成功应完成 TPM 预扣（应有 tpm 计数记录）")
	}
	p.Release("u1")
	if !p.AcquireWithEstimate("u1", 0) {
		t.Fatal("estimate=0 应等价 Acquire 成功")
	}
}
