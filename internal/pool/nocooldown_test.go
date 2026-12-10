package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// no_cooldown 的边界：豁免软冷却、**不豁免**硬冷却、不动禁用。
//
// 变异判据：① 把 CooldownSoftRate 里的 `if e.noCooldown { return }` 删掉 →
// 「软冷却应被豁免」红；② 把 Cooldown 里改成无条件 return（连 CoolHard 也豁免）→
// 「硬冷却不该被豁免」红；③ 把 SetNoCooldown 里打开时的清理删掉 →
// 「打开时应顺手清掉已生效冷却」红。
func TestNoCooldownExemptsSoftOnly(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})

	exists, cleared := p.SetNoCooldown("u1", true)
	if !exists {
		t.Fatal("账号应存在")
	}
	if cleared {
		t.Error("本来没冷却时 cleared 应为 false")
	}
	if st, _ := p.Status("u1"); !st.NoCooldown {
		t.Fatal("Status 应回报 no_cooldown=true（面板据此画开关）")
	}

	// 软冷却：三个入口都不该写进去。
	p.CooldownSoftRate("u1", time.Minute, time.Time{}, "429 too many requests")
	p.CooldownSoftForModel("u1", time.Minute, time.Now().Add(time.Hour), "m-a", "6004 limit")
	p.CooldownModelBusy("u1", "m-b", "14003 model busy")
	p.Cooldown("u1", CoolSoft, time.Minute, "429 too many requests")

	st, _ := p.Status("u1")
	if st.Cooling || !st.Until.IsZero() {
		t.Errorf("软冷却应被豁免：until=%v cooling=%v", st.Until, st.Cooling)
	}
	if len(st.RateLimitedModels) != 0 {
		t.Errorf("模型级软冷却也应被豁免：%+v", st.RateLimitedModels)
	}

	// 硬冷却（积分耗尽）不豁免：那是确定性状态，不是时机判断。
	p.Cooldown("u1", CoolHard, 10*time.Minute, "no credits")
	if st, _ := p.Status("u1"); st.Until.IsZero() {
		t.Error("硬冷却不该被 no_cooldown 豁免——否则每个请求都撞 402")
	}

	// 关掉开关后软冷却照常生效。
	if _, _ = p.SetNoCooldown("u1", false); false {
		t.Fatal("unreachable")
	}
	p.CooldownSoftRate("u1", time.Minute, time.Time{}, "429 too many requests")
	if st, _ := p.Status("u1"); st.Until.IsZero() {
		t.Error("关掉开关后软冷却应恢复")
	}
}

// 打开开关时必须清掉已生效的软冷却，否则「开了还是要等」。
func TestNoCooldownClearsExistingOnEnable(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.CooldownSoftRate("u1", time.Minute, time.Time{}, "429 too many requests")
	p.CooldownSoftForModel("u1", time.Minute, time.Now().Add(time.Hour), "m-a", "6004 limit")

	exists, cleared := p.SetNoCooldown("u1", true)
	if !exists || !cleared {
		t.Fatalf("应回报 (true,true)，实际 (%v,%v)", exists, cleared)
	}
	st, _ := p.Status("u1")
	if !st.Until.IsZero() || len(st.RateLimitedModels) != 0 {
		t.Errorf("打开开关应顺手清掉已生效冷却：until=%v models=%+v", st.Until, st.RateLimitedModels)
	}

	// 幂等：再开一次不报错，cleared 为 false。
	if _, cleared2 := p.SetNoCooldown("u1", true); cleared2 {
		t.Error("重复打开应 cleared=false")
	}
	if exists, _ := p.SetNoCooldown("nope", true); exists {
		t.Error("不存在的 uid 应返回 exists=false")
	}
}

// 开关必须持久化：重启后不该悄悄恢复冷却。
func TestNoCooldownPersists(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/state.json"
	p := New(path)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetNoCooldown("u1", true)
	p.Flush()

	p2 := New(path)
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("重启后账号应被恢复")
	}
	if !st.NoCooldown {
		t.Fatal("no_cooldown 应跨重启保留——否则重启一次就悄悄恢复冷却")
	}
}
