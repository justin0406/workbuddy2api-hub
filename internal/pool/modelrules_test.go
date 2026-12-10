package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// ---------------------------------------------------------------------------
// 模型规则：判定语义（deny / allow / deny 优先 / 按域隔离 / 裸名兼容）
// ---------------------------------------------------------------------------

func TestModelRuleSemantics(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "cn1"})
	p.Add(&auth.Auth{UID: "gl1", Domain: "x.workbuddy.ai"}) // .workbuddy.ai → global

	deny, err := p.UpsertRule(ModelRule{Name: "d", Mode: RuleModeDeny, Models: []string{"cn:hy4std"}})
	if err != nil {
		t.Fatalf("新建黑名单失败: %v", err)
	}
	allow, err := p.UpsertRule(ModelRule{Name: "a", Mode: RuleModeAllow, Models: []string{"deepseek-v4.1-flash"}})
	if err != nil {
		t.Fatalf("新建白名单失败: %v", err)
	}

	// 黑名单：规则里带的模型不可用；带不带前缀查询都应命中（选号链路传裸名）。
	if _, err := p.AssignRules("cn1", []string{deny.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}
	if !p.byUID["cn1"].blockedByRules("hy4std") || !p.byUID["cn1"].blockedByRules("cn:hy4std") {
		t.Error("黑名单应拦住裸名与前缀名")
	}
	if p.byUID["cn1"].blockedByRules("glm-5.3") {
		t.Error("不在黑名单里的模型不该被拦")
	}
	// 按域隔离：cn: 前缀的规则不影响 global 账号。
	if p.byUID["gl1"].blockedByRules("hy4std") {
		t.Error("cn: 前缀的规则不该影响 global 账号")
	}

	// 白名单：只放行列表内。
	if _, err := p.AssignRules("cn1", []string{allow.ID}); err != nil {
		t.Fatalf("挂白名单失败: %v", err)
	}
	if p.byUID["cn1"].blockedByRules("deepseek-v4.1-flash") {
		t.Error("白名单内的模型应放行")
	}
	if !p.byUID["cn1"].blockedByRules("glm-5.3") {
		t.Error("白名单外的模型应拦住")
	}

	// 黑白同时挂：deny 优先，allow 仍放行未被 deny 的模型。
	if _, err := p.AssignRules("cn1", []string{deny.ID, allow.ID}); err != nil {
		t.Fatalf("同时挂两条失败: %v", err)
	}
	if !p.byUID["cn1"].blockedByRules("hy4std") {
		t.Error("deny 应优先于 allow")
	}
	if p.byUID["cn1"].blockedByRules("deepseek-v4.1-flash") {
		t.Error("allow 仍应放行未 deny 的模型")
	}

	// 空模型名不做模型级判断（与 modelOffed 口径一致）。
	if p.byUID["cn1"].blockedByRules("") {
		t.Error("空模型名应放行")
	}
}

// ---------------------------------------------------------------------------
// 模型规则：批量挂/摘（规则卡片「应用」）、删规则摘引用
// ---------------------------------------------------------------------------

func TestModelRuleApply(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	r, err := p.UpsertRule(ModelRule{Name: "r", Mode: RuleModeDeny, Models: []string{"m1"}})
	if err != nil {
		t.Fatalf("新建规则失败: %v", err)
	}

	if n, err := p.ApplyRule(r.ID, []string{"u1", "u2"}, true); err != nil || n != 2 {
		t.Fatalf("首次 apply 应改 2 个账号，得到 %d, %v", n, err)
	}
	if n, _ := p.ApplyRule(r.ID, []string{"u1", "u2"}, true); n != 0 {
		t.Errorf("重复 apply 应无变化，得到 %d", n)
	}
	if n, _ := p.ApplyRule(r.ID, []string{"u1"}, false); n != 1 {
		t.Errorf("摘掉一个应改 1 个，得到 %d", n)
	}
	if got := p.RuleIDsOf("u1"); len(got) != 0 {
		t.Errorf("u1 应已摘空，得到 %v", got)
	}
	if !p.byUID["u2"].blockedByRules("m1") {
		t.Error("u2 仍应被拦")
	}

	// 删规则：所有账号上的引用一起摘掉。
	if !p.DeleteRule(r.ID) {
		t.Fatal("删除规则应成功")
	}
	if got := p.RuleIDsOf("u2"); len(got) != 0 {
		t.Errorf("删规则后引用应清空，得到 %v", got)
	}
	if p.byUID["u2"].blockedByRules("m1") {
		t.Error("删规则后不该再拦")
	}

	// 野 id 不能写进账号。
	if _, err := p.ApplyRule("nope", []string{"u2"}, true); err == nil {
		t.Error("不存在的规则 id 应报错")
	}
}

// ---------------------------------------------------------------------------
// 模型规则：落盘与重启恢复（先账号后规则，recompute 不能把引用清掉）
// ---------------------------------------------------------------------------

func TestModelRulePersist(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	r, err := p.UpsertRule(ModelRule{Name: "r", Mode: RuleModeDeny, Models: []string{"cn:hy4std"}})
	if err != nil {
		t.Fatalf("新建规则失败: %v", err)
	}
	if _, err := p.AssignRules("u1", []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}

	p.mu.RLock()
	sf := p.stateOverviewLocked()
	p.mu.RUnlock()
	if len(sf.ModelRules) != 1 || len(sf.Accounts) != 1 || len(sf.Accounts["u1"].ModelRules) != 1 {
		t.Fatalf("落盘结构不对：rules=%d accounts=%d", len(sf.ModelRules), len(sf.Accounts))
	}

	// 模拟重启：装载顺序是先账号（带着 id）后规则本体。
	p2 := New("")
	p2.Add(&auth.Auth{UID: "u1"})
	p2.mu.Lock()
	p2.applyAccountsLocked(sf.Accounts)
	p2.applyRulesLocked(sf.ModelRules)
	p2.mu.Unlock()

	if got := p2.RuleIDsOf("u1"); len(got) != 1 {
		t.Fatalf("重启后账号挂的规则丢失：%v", got)
	}
	if !p2.byUID["u1"].blockedByRules("hy4std") {
		t.Error("重启后应仍拦住 hy4std")
	}
}

// ---------------------------------------------------------------------------
// 回归：跨域白名单「一个模型都没命中」时不能把账号封死
// ---------------------------------------------------------------------------

// 典型误配：global 账号挂了纯 cn: 的白名单。早先实现先把 ruleHasAllow 置了真、
// 再按域过滤，于是 ruleAllow 为空 → 该号对所有模型都不可用，而面板上它只是
// 「挂了一条白名单」，完全看不出异常。现在：本域命中 0 个模型 = 这条规则没挂。
func TestModelRuleAllowCrossRealmIsNoop(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "gl1", Domain: "x.workbuddy.ai"})

	r, err := p.UpsertRule(ModelRule{Name: "cn-only", Mode: RuleModeAllow, Models: []string{"cn:hy4std", "cn:glm-5.3"}})
	if err != nil {
		t.Fatalf("新建白名单失败: %v", err)
	}
	if _, err := p.AssignRules("gl1", []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}
	e := p.byUID["gl1"]
	if e.ruleHasAllow {
		t.Error("跨域白名单一个模型都没命中，不该置 ruleHasAllow")
	}
	for _, m := range []string{"hy4std", "glm-5.3", "gpt-5.6-sol"} {
		if e.blockedByRules(m) {
			t.Errorf("跨域白名单不该拦住 %s", m)
		}
	}
	// 同一条规则挂到 cn 账号上仍是有效白名单。
	p.Add(&auth.Auth{UID: "cn1"})
	if _, err := p.AssignRules("cn1", []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}
	if !p.byUID["cn1"].ruleHasAllow || !p.byUID["cn1"].blockedByRules("gpt-5.6-sol") {
		t.Error("cn 账号上这条白名单应生效")
	}
}

// ---------------------------------------------------------------------------
// 回归：显式带未知 id 的保存要报错，而不是悄悄建一条新规则
// ---------------------------------------------------------------------------

func TestModelRuleUpsertUnknownID(t *testing.T) {
	p := New("")
	if _, err := p.UpsertRule(ModelRule{ID: "nope", Name: "x", Mode: RuleModeDeny, Models: []string{"hy4std"}}); err == nil {
		t.Fatal("未知 id 应报错")
	}
	if len(p.Rules()) != 0 {
		t.Fatalf("未知 id 不该建出规则，得到 %d 条", len(p.Rules()))
	}
	existing, err := p.UpsertRule(ModelRule{Name: "d", Mode: RuleModeDeny, Models: []string{"hy4std"}})
	if err != nil {
		t.Fatalf("新建失败: %v", err)
	}
	upd, err := p.UpsertRule(ModelRule{ID: existing.ID, Name: "d2", Mode: RuleModeDeny, Models: []string{"hy4std", "glm-5.3"}})
	if err != nil {
		t.Fatalf("改已有规则失败: %v", err)
	}
	if upd.Name != "d2" || len(upd.Models) != 2 {
		t.Fatalf("改已有规则没生效: %+v", upd)
	}
}

// ---------------------------------------------------------------------------
// 模型规则：单星号通配（'hy4*' 一次覆盖整个模型族）
//
// 运维要把 hy4-preview / hy4-preview-1 / hy4-preview-2 一起拉黑时，逐条列既长又
// 容易漏（新上一档 hy4-preview-3 就没人拦）。通配让一条规则随族自动扩，代价是
// 判定多一层匹配——所以「不含 '*' 的规则零行为变化」必须在测试里钉死。
// ---------------------------------------------------------------------------

// 黑名单里的 'cn:hy4*' 要一次覆盖整个族，并保持现有两条口径：
//   - 'hy4' 自己也算族的一员（'*' 匹配空串，否则通配会漏掉族名本身）；
//   - 前缀按域生效（cn: 的规则不影响 global 账号），与精确匹配同源。
func TestModelRuleGlobDenyFamily(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "cn1"})
	p.Add(&auth.Auth{UID: "gl1", Domain: "x.workbuddy.ai"}) // .workbuddy.ai → global

	r, err := p.UpsertRule(ModelRule{Name: "hy4 全族", Mode: RuleModeDeny, Models: []string{"cn:hy4*"}})
	if err != nil {
		t.Fatalf("新建通配黑名单失败: %v", err)
	}
	if _, err := p.AssignRules("cn1", []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}

	for _, m := range []string{"hy4", "hy4-preview", "hy4-preview-1", "hy4-preview-2"} {
		if !p.byUID["cn1"].blockedByRules(m) {
			t.Errorf("hy4* 应拦住 %s（族名自身也算一族）", m)
		}
	}
	// 含前缀的入参走同一条判定（ruleSetHas 的裸名回落），通配也要跟上。
	if !p.byUID["cn1"].blockedByRules("cn:hy4-preview-1") {
		t.Error("带 cn: 前缀的入参也应被 hy4* 拦住")
	}
	// 大小写：pool 两侧都做过 lower（写规则 normalizeRuleModel、判定入参 normalize），
	// 所以通配同样不区分大小写——精确匹配本来就这样，通配不许比它更严。
	if !p.byUID["cn1"].blockedByRules("HY4-PREVIEW-2") {
		t.Error("大写模型名也应被 hy4* 拦住（口径与精确匹配一致：不区分大小写）")
	}
	for _, m := range []string{"glm-5.3", "kimi-k3-pro", "hy5-preview"} {
		if p.byUID["cn1"].blockedByRules(m) {
			t.Errorf("%s 不在 hy4* 覆盖范围内，不该被拦", m)
		}
	}
	// 按域隔离：cn: 前缀的通配规则不影响 global 账号（与精确规则同一过滤点）。
	if p.byUID["gl1"].blockedByRules("hy4-preview-1") {
		t.Error("cn: 前缀的通配规则不该影响 global 账号")
	}
}

// 白名单里的通配：'deepseek-*' 放行整族，族外仍然全拦。
// 这条同时钉住「通配条目要进 ruleAllow，而不是只进 ruleDeny」——展开逻辑两条分支
// 各写了一遍，漏一边的表现是「白名单配通配等于把所有模型封死」，很难从面板上看出来。
func TestModelRuleGlobAllowFamily(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})

	r, err := p.UpsertRule(ModelRule{Name: "只放 deepseek 族", Mode: RuleModeAllow, Models: []string{"deepseek-*"}})
	if err != nil {
		t.Fatalf("新建通配白名单失败: %v", err)
	}
	if _, err := p.AssignRules("u1", []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}

	for _, m := range []string{"deepseek-v4.1-flash", "deepseek-v4-pro", "deepseek-"} {
		if p.byUID["u1"].blockedByRules(m) {
			t.Errorf("白名单 deepseek-* 内的 %s 应放行", m)
		}
	}
	for _, m := range []string{"glm-5.3", "deepseekpro"} {
		if !p.byUID["u1"].blockedByRules(m) {
			t.Errorf("白名单通配之外的 %s 应拦住", m)
		}
	}
}

// 零行为变化：不含 '*' 的规则串**必须**还走原来那条精确比较——不是前缀、不是通配、
// 不做任何额外解释。这条用例在加通配前后结果完全一样，它挡的正是
// 「顺手把精确匹配也接到 glob 上」这种看起来无害、实则改了老规则含义的改法。
func TestModelRuleGlobExactUnchanged(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})

	r, err := p.UpsertRule(ModelRule{Name: "精确", Mode: RuleModeDeny, Models: []string{"hy4"}})
	if err != nil {
		t.Fatalf("新建规则失败: %v", err)
	}
	if _, err := p.AssignRules("u1", []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}
	cases := map[string]bool{
		"hy4":         true,  // 精确命中
		"HY4":         true,  // 大小写不敏感（写规则与判定都 lower，改造前就是这样）
		"hy4-preview": false, // 无 '*' 就不是前缀匹配（关键：别被 glob 顺带扩成前缀）
		"hy4x":        false, // 同上
		"hy":          false,
		"glm-5.3":     false,
	}
	for m, want := range cases {
		if got := p.byUID["u1"].blockedByRules(m); got != want {
			t.Errorf("精确规则 hy4 判 %s：得到 %v，期望 %v（零行为变化）", m, got, want)
		}
	}

	// 同一批纯精确用例再跑一遍 RuleBlocked 入口（面板/排查链路，入参归一化路径不同）。
	for m, want := range cases {
		if got := p.RuleBlocked("u1", m); got != want {
			t.Errorf("RuleBlocked(u1, %s)：得到 %v，期望 %v", m, got, want)
		}
	}
}

// 通配与积分线叠加：线本身也可能是通配条目，且多条线取**最高**——每条线都要求
// 「低于它才拦」，只有取高线才是这些规则的并集（取低线会让 overlapping 的那条失效）。
func TestModelRuleGlobMinCredits(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "poor"})
	p.Add(&auth.Auth{UID: "mid"})
	p.Add(&auth.Auth{UID: "rich"})
	p.SetCreditsDetailed("poor", 400, 400, 0, time.Time{}, 0)
	p.SetCreditsDetailed("mid", 1500, 1500, 0, time.Time{}, 0)
	p.SetCreditsDetailed("rich", 3000, 3000, 0, time.Time{}, 0)

	r, err := p.UpsertRule(ModelRule{Name: "族-低分不跑", Mode: RuleModeDeny, Models: []string{"exp*"}, MinCredits: 500})
	if err != nil {
		t.Fatalf("新建规则失败: %v", err)
	}
	r2, err := p.UpsertRule(ModelRule{Name: "更贵的一档", Mode: RuleModeDeny, Models: []string{"expensive*"}, MinCredits: 2000})
	if err != nil {
		t.Fatalf("新建规则失败: %v", err)
	}
	for _, uid := range []string{"poor", "mid", "rich"} {
		if _, err := p.AssignRules(uid, []string{r.ID, r2.ID}); err != nil {
			t.Fatalf("挂规则失败: %v", err)
		}
	}

	// poor(400)：两条线都过不去。
	if !p.RuleBlocked("poor", "exp-lite") {
		t.Error("400 分低于 500 线，exp-lite 该拦")
	}
	if !p.RuleBlocked("poor", "expensive-plus") {
		t.Error("400 分低于 2000 线，expensive-plus 该拦")
	}
	// mid(1500)：只命中 exp*（500）时放行；同时命中 expensive*（2000）时必须拦。
	// 若实现取了「最低线」，这里会变成放行 → 用例红。
	if p.RuleBlocked("mid", "exp-lite") {
		t.Error("1500 分高于 500 线，exp-lite 不该拦")
	}
	if !p.RuleBlocked("mid", "expensive-plus") {
		t.Error("1500 分低于 2000 线，expensive-plus 该拦（多条线取最高）")
	}
	// rich(3000)：两条线都过了，照旧能用。
	for _, m := range []string{"exp-lite", "expensive-plus"} {
		if p.RuleBlocked("rich", m) {
			t.Errorf("3000 分的号不该被积分线拦住 %s", m)
		}
	}
	// 通配覆盖不到的一律不受影响。
	if p.RuleBlocked("poor", "cheap") {
		t.Error("不在通配范围内的 cheap 不该被拦")
	}
}

// 写规则时的大小写也一样：规则串里的 'HY4-PREVIEW-*' 会被 normalizeRuleModel lower，
// 落地成 hy4-preview-*，判定时同样命中——通配不能因为大小写被"存进去就失效"。
func TestModelRuleGlobRuleCaseNormalized(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	r, err := p.UpsertRule(ModelRule{Name: "大写写通配", Mode: RuleModeDeny, Models: []string{"  Hy4-Preview-*  "}})
	if err != nil {
		t.Fatalf("新建规则失败: %v", err)
	}
	if got := r.Models[0]; got != "hy4-preview-*" {
		t.Fatalf("规则串应归一化为小写并去空白，得到 %q", got)
	}
	if _, err := p.AssignRules("u1", []string{r.ID}); err != nil {
		t.Fatalf("挂规则失败: %v", err)
	}
	if !p.byUID["u1"].blockedByRules("hy4-preview-2") {
		t.Error("归一化后的通配应拦住 hy4-preview-2")
	}
	if p.byUID["u1"].blockedByRules("hy4-preview") {
		t.Error("'*' 在末尾要求有 '-' 前缀，hy4-preview 不该被 hy4-preview-* 拦住")
	}
}
