package pool

import (
	"path/filepath"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

func setupGlobalRulesTest(t *testing.T) {
	t.Helper()
	withNoPickGap(t)
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })
}

func mustAssignRule(t *testing.T, p *Pool, uid, mode string, models []string) ModelRule {
	t.Helper()
	r, err := p.UpsertRule(ModelRule{Name: "r-" + mode, Mode: mode, Models: models})
	if err != nil {
		t.Fatalf("新建规则失败: %v", err)
	}
	if _, err := p.AssignRules(uid, []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}
	return r
}

func assertGlobalRuleView(t *testing.T, p *Pool, uid string, blockAlpha, blockBeta bool) {
	t.Helper()
	if got := p.RuleBlocked(uid, "alpha"); got != blockAlpha {
		t.Fatalf("RuleBlocked(alpha)=%v want %v", got, blockAlpha)
	}
	if got := p.RuleBlocked(uid, "beta"); got != blockBeta {
		t.Fatalf("RuleBlocked(beta)=%v want %v", got, blockBeta)
	}
	ba, ea := p.RulesBlockedForRealm("alpha", "global")
	if wantB := btoi(blockAlpha); ba != wantB || ea != 1 {
		t.Fatalf("RulesBlockedForRealm(alpha,global)=(%d,%d) want (%d,1)", ba, ea, wantB)
	}
	bb, eb := p.RulesBlockedForRealm("beta", "global")
	if wantB := btoi(blockBeta); bb != wantB || eb != 1 {
		t.Fatalf("RulesBlockedForRealm(beta,global)=(%d,%d) want (%d,1)", bb, eb, wantB)
	}
	// 选号链路（healthyForModel → blockedByRules）与缓存断言一致。
	if got := p.PickByUIDForModel(uid, "alpha") != nil; got == blockAlpha {
		t.Fatalf("PickByUIDForModel(alpha) 可选=%v，与规则拦截=%v 不一致", got, blockAlpha)
	}
	if got := p.PickByUIDForModel(uid, "beta") != nil; got == blockBeta {
		t.Fatalf("PickByUIDForModel(beta) 可选=%v，与规则拦截=%v 不一致", got, blockBeta)
	}
	if (p.PickExcludingForRealm(nil, "alpha", "global") != nil) != !blockAlpha {
		t.Fatalf("PickExcludingForRealm(alpha,global) 与规则拦截不一致")
	}
	if (p.PickExcludingForRealm(nil, "beta", "global") != nil) != !blockBeta {
		t.Fatalf("PickExcludingForRealm(beta,global) 与规则拦截不一致")
	}
	// 规则拦截不走 6004 模型冷却，ModelBlockedForRealm（冷却口径）不应误报。
	if st := p.ModelBlockedForRealm("beta", "global"); st.Blocked {
		t.Fatalf("规则拦截不应触发 ModelBlockedForRealm 冷却阻塞: %+v", st)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// issue #451：state.json 恢复用 placeholder（Realm()=cn）先展开规则，随后 SyncToDir
// 换入真实 global 凭证；upsertLocked 若不重算规则，global 号会一直沿用 cn 展开结果。
func TestModelRulesRestartSyncToDirGlobalRealm(t *testing.T) {
	setupGlobalRulesTest(t)

	t.Run("allow", func(t *testing.T) {
		fp := filepath.Join(t.TempDir(), "state.json")
		gAuth := &auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"}
		p := New(fp)
		p.Add(gAuth)
		mustAssignRule(t, p, "g1", RuleModeAllow, []string{"cn:alpha", "global:beta"})
		assertGlobalRuleView(t, p, "g1", true, false)
		p.Close()

		// 连续两轮重启 + SyncToDir。
		for cycle := 1; cycle <= 2; cycle++ {
			p = New(fp)
			// 未 SyncToDir 前 placeholder 是 cn，这里正是 bug 触发点：换凭证后必须重算。
			p.SyncToDir([]*auth.Auth{gAuth})
			assertGlobalRuleView(t, p, "g1", true, false)
			p.Close()
		}
	})

	t.Run("deny", func(t *testing.T) {
		fp := filepath.Join(t.TempDir(), "state.json")
		gAuth := &auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"}
		p := New(fp)
		p.Add(gAuth)
		mustAssignRule(t, p, "g1", RuleModeDeny, []string{"cn:alpha", "global:beta"})
		assertGlobalRuleView(t, p, "g1", false, true)
		p.Close()

		for cycle := 1; cycle <= 2; cycle++ {
			p = New(fp)
			p.SyncToDir([]*auth.Auth{gAuth})
			assertGlobalRuleView(t, p, "g1", false, true)
			p.Close()
		}
	})
}

// parked 复活：内存暂存复活、跨重启后从 state.json 的 parked 恢复占位再复活，都要按 global 展开。
func TestModelRulesParkedReviveRealm(t *testing.T) {
	setupGlobalRulesTest(t)
	fp := filepath.Join(t.TempDir(), "state.json")
	gAuth := &auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"}

	p := New(fp)
	p.Add(gAuth)
	mustAssignRule(t, p, "g1", RuleModeAllow, []string{"cn:alpha", "global:beta"})
	assertGlobalRuleView(t, p, "g1", true, false)

	// 1) 纯内存 parked → SyncToDir 复活。
	if got := p.ParkMany([]string{"g1"}); len(got) != 1 {
		t.Fatalf("ParkMany=%v", got)
	}
	p.SyncToDir([]*auth.Auth{gAuth})
	assertGlobalRuleView(t, p, "g1", true, false)

	// 2) parked 状态落盘后重启（p.parked 里是 placeholder CN 凭证展开的缓存）→ Add 复活。
	p.ParkMany([]string{"g1"})
	p.Close()
	p = New(fp)
	t.Cleanup(p.Close)
	if len(p.parked) != 1 {
		t.Fatalf("重启后 parked 应恢复 1 个条目，实际 %d", len(p.parked))
	}
	p.Add(gAuth)
	assertGlobalRuleView(t, p, "g1", true, false)

	// 3) parked → SyncToDir 复活。
	p.ParkMany([]string{"g1"})
	p.SyncToDir([]*auth.Auth{gAuth})
	assertGlobalRuleView(t, p, "g1", true, false)
}

// 换域：已存在 entry 通过 Add 换凭证、或 Reconcile 换域重登，规则缓存都切到新 realm。
func TestModelRulesRealmSwitch(t *testing.T) {
	setupGlobalRulesTest(t)

	p := New("")
	cnAuth := &auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "at1", ExpiresAt: 1000}
	p.Add(cnAuth)
	mustAssignRule(t, p, "u1", RuleModeAllow, []string{"cn:alpha", "global:beta"})
	// cn 域下：allow 只命中 cn:alpha → alpha 放行、beta 拦截。
	if !p.RuleBlocked("u1", "beta") || p.RuleBlocked("u1", "alpha") {
		t.Fatal("CN 凭证下应放行 alpha、拦截 beta")
	}

	// Add 换成 global 凭证。
	p.Add(&auth.Auth{UID: "u1", Domain: "www.workbuddy.ai"})
	assertGlobalRuleView(t, p, "u1", true, false)

	// 再经 Add 换回 CN，然后走 Reconcile（AdoptNewer 原地改 Domain/realm）切到 global。
	p.Add(&auth.Auth{UID: "u1", Domain: "www.codebuddy.cn", AccessToken: "at2", ExpiresAt: 2000})
	if !p.RuleBlocked("u1", "beta") || p.RuleBlocked("u1", "alpha") {
		t.Fatal("换回 CN 凭证后应恢复 cn 展开（放行 alpha、拦截 beta）")
	}
	if got := p.Reconcile(&auth.Auth{UID: "u1", Domain: "www.workbuddy.ai", AccessToken: "at3", ExpiresAt: 3000}); got != ReconcileUpdated {
		t.Fatalf("Reconcile=%v want ReconcileUpdated", got)
	}
	assertGlobalRuleView(t, p, "u1", true, false)
}
