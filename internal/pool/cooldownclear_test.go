package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// 清账号级冷却必须把冷却域清干净，但**不许**动禁用/暂停/熔断/连败降权。
//
// 变异判据：把 ClearCooldown 里的 `e.softStreak = 0` 或 `e.modelCooldowns = nil` 删掉，
// 对应用例红；把 `if !e.disabled { e.reason = "" }` 改成无条件清空，禁用原因那条红。
func TestClearCooldownOnlyTouchesCooling(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	// 用 CooldownSoftRate 而不是 Cooldown：只有前者会推进 softStreak（指数退避的指数），
	// 这样才验证得到「清冷却要连 softStreak 一起清」——否则前置值恒 0，断言等于没写。
	// 两次调用之间必须让上一次的冷却过期，否则它走的是「兜底探测不翻倍」分支。
	p.CooldownSoftRate("u1", time.Millisecond, time.Time{}, "429 too many requests")
	time.Sleep(3 * time.Millisecond)
	p.CooldownSoftRate("u1", time.Millisecond, time.Time{}, "429 too many requests")
	p.Cooldown("u1", CoolSoft, 10*time.Minute, "429 too many requests") // 只拉长 until，不动 softStreak
	p.CooldownSoftForModel("u1", time.Minute, time.Now().Add(2*time.Hour), "hy4-preview", "6004 limit")
	p.Pause("u1") // 暂停是选号维度，清冷却不能顺带解除

	st0, _ := p.Status("u1")
	if !st0.Cooling || st0.Until.IsZero() {
		t.Fatalf("前置：应当处于冷却中：%+v", st0)
	}
	if st0.SoftStreak < 2 {
		t.Fatalf("前置：softStreak 应已累积到 2（否则下面「清零」的断言测不出东西）：%d", st0.SoftStreak)
	}

	exists, cleared := p.ClearCooldown("u1")
	if !exists {
		t.Fatal("账号应存在")
	}
	if !cleared {
		t.Fatal("确有冷却时 cleared 应为 true（面板据此回「已清除」）")
	}

	st, _ := p.Status("u1")
	if !st.Until.IsZero() || st.Cooling {
		t.Fatalf("清完不应再冷却：until=%v cooling=%v", st.Until, st.Cooling)
	}
	if st.SoftStreak != 0 {
		t.Errorf("softStreak 应清零（否则下次软冷却按已累积的指数退避，等于没清）：%d", st.SoftStreak)
	}
	if st.Reason != "" {
		t.Errorf("未禁用时 reason 是冷却原因，应清空：%q", st.Reason)
	}
	if len(st.RateLimitedModels) != 0 {
		t.Errorf("账号级冷却清掉后，模型级独立冷却应一并清（同一批误判来源）：%+v", st.RateLimitedModels)
	}
	if !st.Paused {
		t.Error("清冷却不该解除暂停——那是 resume 的职责")
	}

	// 幂等：再清一次不报错，且 cleared 变 false。
	if _, cleared2 := p.ClearCooldown("u1"); cleared2 {
		t.Error("没有冷却时 cleared 应为 false")
	}
	// uid 打错要能被调用方区分出来。
	if exists, _ := p.ClearCooldown("nope"); exists {
		t.Error("不存在的 uid 应返回 exists=false")
	}
}

// 已禁用的号清冷却时必须保留禁用原因，否则面板上那个号变成「已禁用但不知道为啥」。
func TestClearCooldownKeepsDisableReason(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Disable("u1", "12153 session dead")

	if exists, _ := p.ClearCooldown("u1"); !exists {
		t.Fatal("账号应存在")
	}
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatal("清冷却不该解除禁用")
	}
	if st.Reason != "12153 session dead" {
		t.Fatalf("禁用原因必须保留，实际 %q", st.Reason)
	}
}

// 只清模型级：账号级冷却与其它惩罚一概不动。
//
// 变异判据：把 ClearModelCooldowns 改成调 clearCoolingLocked（顺带清账号级），
// 「账号级冷却应保留」那条红。
func TestClearModelCooldownsIsNarrow(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Cooldown("u1", CoolSoft, 10*time.Minute, "429 too many requests")
	p.CooldownSoftForModel("u1", time.Minute, time.Now().Add(2*time.Hour), "m-a", "6004 limit")
	p.CooldownModelBusy("u1", "m-b", "14003 model busy")

	exists, n := p.ClearModelCooldowns("u1")
	if !exists {
		t.Fatal("账号应存在")
	}
	if n < 2 {
		t.Fatalf("应清掉至少 2 条模型级冷却，实际 %d", n)
	}
	st, _ := p.Status("u1")
	if len(st.RateLimitedModels) != 0 {
		t.Fatalf("模型级冷却应清空：%+v", st.RateLimitedModels)
	}
	if st.Until.IsZero() || !st.Cooling {
		t.Fatal("账号级冷却不该被清——那是 ClearCooldown 的职责，过度操作会误放行")
	}

	// 没有模型级冷却时返回 0 而不是报错。
	if exists, n2 := p.ClearModelCooldowns("u1"); !exists || n2 != 0 {
		t.Errorf("无模型级冷却时应返回 (true, 0)，实际 (%v, %d)", exists, n2)
	}
	if exists, _ := p.ClearModelCooldowns("nope"); exists {
		t.Error("不存在的 uid 应返回 exists=false")
	}
}
