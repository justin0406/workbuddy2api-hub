package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// TestTPMCounterWindow 最近 60 秒内累计 token 到上限就满；最早样本滑出窗口后扣减并不漂移；
// 不限时不记、非正 token 不记。
//
// 变异判据：
//   - 把 pruneLocked 的 cut 从 now-tpmWindow 改成 now（或删掉归零分支）→ 「第一条滑出后
//     剩 1 条 400」「全部滑出后归零」两条断言红；
//   - 把 add 的 `limit <= 0 || tokens <= 0` 早退删掉 → 「不限时不应记样本」红。
func TestTPMCounterWindow(t *testing.T) {
	var c tpmCounter
	t0 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

	// 不限时不算满、也不分配样本。
	c.add(0, 5000, t0)
	if c.full(0, t0) || len(c.samples) != 0 || c.sum != 0 {
		t.Fatalf("不限时不应记样本: samples=%d sum=%d", len(c.samples), c.sum)
	}
	// 非正 token 不记。
	c.add(1000, 0, t0)
	c.add(1000, -100, t0)
	if len(c.samples) != 0 || c.sum != 0 {
		t.Fatalf("非正 token 不应写入: samples=%d sum=%d", len(c.samples), c.sum)
	}

	c.add(1000, 600, t0)
	c.add(1000, 400, t0.Add(10*time.Second))
	if !c.full(1000, t0.Add(59*time.Second)) || c.sum != 1000 {
		t.Fatalf("60 秒内累计 1000 应满: sum=%d", c.sum)
	}
	// 第一条在 t0+60s 刚好滑出窗口，剩 400 未满。
	if c.full(1000, t0.Add(60*time.Second)) {
		t.Fatal("第一条滑出窗口后剩余 400，不应满")
	}
	if len(c.samples) != 1 || c.sum != 400 {
		t.Fatalf("滑出后应剩 1 条 400，实际 samples=%d sum=%d", len(c.samples), c.sum)
	}
	// 全部滑出窗口后 sum 精确归零（防漂移）。
	if c.full(1000, t0.Add(70*time.Second)) || len(c.samples) != 0 || c.sum != 0 {
		t.Fatalf("全部滑出后应归零: samples=%d sum=%d", len(c.samples), c.sum)
	}

	// 漂移守卫：样本全空时 sum 必须被强制归零，而不是留着逐条扣减剩下的残值。
	// 变异判据：删掉 pruneLocked 里空表分支的 `c.sum = 0` → 本断言红。
	c.samples = nil
	c.sum = 123
	c.pruneLocked(t0)
	if c.sum != 0 {
		t.Fatalf("样本全空时 sum 应强制归零，实际 %d", c.sum)
	}
}

// TestTPMDeltaTokens 记账口径：优先 TotalTokens，缺失/非正时回落 Prompt+Completion，
// 无有效观测（失败请求）返回 0。
func TestTPMDeltaTokens(t *testing.T) {
	if got := deltaTokens(TokenUsageDelta{HasTotalTokens: true, TotalTokens: 1000,
		HasPromptTokens: true, PromptTokens: 300, HasCompletionTokens: true, CompletionTokens: 200}); got != 1000 {
		t.Errorf("应优先 TotalTokens=1000，得到 %d", got)
	}
	if got := deltaTokens(TokenUsageDelta{HasPromptTokens: true, PromptTokens: 300,
		HasCompletionTokens: true, CompletionTokens: 250}); got != 550 {
		t.Errorf("TotalTokens 缺失应回落 300+250=550，得到 %d", got)
	}
	if got := deltaTokens(TokenUsageDelta{Model: "glm-5.2"}); got != 0 {
		t.Errorf("无 token 观测（失败请求）应得 0，得到 %d", got)
	}
	if got := deltaTokens(TokenUsageDelta{HasTotalTokens: true, TotalTokens: -10}); got != 0 {
		t.Errorf("非正 total 应回落且无其它观测得 0，得到 %d", got)
	}
}

// TestTPMRecordAndRealmSplit 记账接在 RecordTokenUsage（上游真实 token，事后记账）；
// 国内/国际两档各管各的域、不互相回落；负值保留原值；不限时零分配。
//
// 变异判据：把 RecordTokenUsage 里的 `p.noteTPM(e, delta)` 删掉 → 本用例的
// 「TPM 到上限」相关断言全红。
func TestTPMRecordAndRealmSplit(t *testing.T) {
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })
	p := New("")
	p.Add(&auth.Auth{UID: "c1", Domain: "www.codebuddy.cn"})
	p.Add(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai"})

	// 不限时：零分配（连计数器表都不建）。
	p.RecordTokenUsage("c1", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 99999})
	if len(p.tpm) != 0 {
		t.Fatalf("不限时不应记录样本: tpm 表长度 %d", len(p.tpm))
	}
	if p.tpmFull(p.byUID["c1"], time.Now()) {
		t.Fatal("不限时应恒不忙")
	}

	p.SetMaxTPM(1000)
	p.SetMaxTPM(-500) // 负值保留 1000
	// 失败尝试（无有效 token）不扣 TPM 窗。
	p.RecordTokenUsage("c1", TokenUsageDelta{Model: "glm-5.2"})
	p.RecordTokenUsage("c1", TokenUsageDelta{HasTotalTokens: true, TotalTokens: -10})
	if got := p.TPMWindowTokens("c1"); got != 0 {
		t.Fatalf("无有效 token 不应写入 TPM 窗: sum=%d", got)
	}

	// 写入 1000 token（优先 TotalTokens）→ c1 满。
	p.RecordTokenUsage("c1", TokenUsageDelta{
		Model:               "glm-5.2",
		HasPromptTokens:     true,
		PromptTokens:        300,
		HasCompletionTokens: true,
		CompletionTokens:    200,
		HasTotalTokens:      true,
		TotalTokens:         1000,
	})
	if !p.tpmFull(p.byUID["c1"], time.Now()) {
		t.Fatal("c1 窗口内累计 1000 应判满")
	}
	if got := p.TPMWindowTokens("c1"); got != 1000 {
		t.Fatalf("窗口累计应为 1000，得到 %d", got)
	}

	// 国际版档未设（0 = 不限）：不回落国内档，也不记录样本。
	p.RecordTokenUsage("g1", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 99999})
	if _, ok := p.tpm["g1"]; ok {
		t.Fatal("国际版不限 TPM 时不应记录样本")
	}
	if p.tpmFull(p.byUID["g1"], time.Now()) {
		t.Fatal("国际版不限 TPM，应一直可接")
	}

	// 国际版打开上限后才开始记；TotalTokens 缺失时回落 Prompt+Completion。
	p.SetMaxTPMGlobal(500)
	p.SetMaxTPMGlobal(-1) // 负值保留 500
	p.RecordTokenUsage("g1", TokenUsageDelta{
		HasPromptTokens:     true,
		PromptTokens:        300,
		HasCompletionTokens: true,
		CompletionTokens:    250,
	})
	if !p.tpmFull(p.byUID["g1"], time.Now()) {
		t.Fatal("国际版回落 Prompt+Completion=550 >= 500，应判满")
	}
	// 国内档不受国际档影响（各管各的域）。
	p.RecordTokenUsage("c1", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 1})
	if got := p.TPMWindowTokens("c1"); got != 1001 {
		t.Fatalf("国内档独立记账，应为 1001，得到 %d", got)
	}
}

// TestTPMSelectionPaths TPM 到上限的号与「在途占满」同等判「号忙」：三条选号路径
// （正常 pick / 全冷却兜底 fallback_earliest_expiry / 粘性 PickByUIDForModel）一致跳过，
// 观测面（AvailableUIDs / ServableForRealm / SlotWaitForRealm / RealmHealth）同口径，
// 窗口滑出后恢复可选。
//
// 变异判据：
//   - 删 state.go selectable 里的 `p.tpmFull(e, now)` → 「正常 pick 只选 u2」「粘性返回 nil」
//     「AvailableUIDs 不含 u1」红；
//   - 删 pick.go 兜底路径的 `if p.tpmFull(e, now) { continue }` → 「兜底不选 TPM 满的号」红；
//   - 删 SlotWaitForRealm / ServableForRealm 里的 tpmFull → 「两号都忙时应排队而非 503」
//     与「healthz 口径」断言红。
func TestTPMSelectionPaths(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetMaxTPM(1000)

	p.RecordTokenUsage("u1", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 1000})

	// 1) 正常 pick 路径：u1 满，只能选 u2。
	for i := 0; i < 5; i++ {
		if a := p.PickExcludingForRealm(nil, "m", ""); a == nil || a.UID != "u2" {
			t.Fatalf("u1 TPM 到上限，应只选 u2，实际 %v", a)
		}
	}
	// 2) 粘性路径：命中 TPM 到上限的号必须返回 nil，让调用方换号。
	if p.PickByUIDForModel("u1", "m") != nil || p.PickByUID("u1") != nil {
		t.Fatal("粘性命中 TPM 到上限的号应返回 nil，让调用方换号")
	}
	if p.PickByUIDForModel("u2", "m") == nil {
		t.Fatal("未到上限的号粘性应仍可命中")
	}
	// 3) 观测面同口径：可分配集合不含 u1。
	if uids := p.AvailableUIDsForModel("m"); len(uids) != 1 || uids[0] != "u2" {
		t.Fatalf("AvailableUIDsForModel 应只剩 u2，实际 %v", uids)
	}
	if uids := p.AvailableUIDs(); len(uids) != 1 || uids[0] != "u2" {
		t.Fatalf("AvailableUIDs 应只剩 u2，实际 %v", uids)
	}

	// u2 也满：此刻接不了（Servable=false）、但等得到（SlotWait=true，窗口会滑出）。
	p.RecordTokenUsage("u2", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 1000})
	if p.ServableForRealm("") {
		t.Fatal("两号都 TPM 到上限，healthz 口径应报不可服务（否则 chat 503 而探活 200）")
	}
	if !p.SlotWaitForRealm("m", "") {
		t.Fatal("两号都只是 TPM 满（等窗口滑出就好），应排队而不是直接 503")
	}
	if p.PickExcludingForRealm(nil, "m", "") != nil {
		t.Fatal("两号都忙，正常路径应选不到号")
	}
	if h := p.RealmHealth(""); h.InFlightFull != 2 {
		t.Fatalf("满载计数应含 TPM 到上限的号，实际 %d", h.InFlightFull)
	}

	// u1 样本滑出窗口：又能接，healthz 恢复可服务。
	c := p.tpm["u1"]
	if c == nil || len(c.samples) == 0 {
		t.Fatal("u1 应有 TPM 样本")
	}
	c.mu.Lock()
	c.samples[0].at = time.Now().Add(-tpmWindow - time.Second)
	c.mu.Unlock()
	if a := p.PickExcludingForRealm(nil, "m", ""); a == nil || a.UID != "u1" {
		t.Fatalf("u1 窗口过了应能再选，实际 %v", a)
	}
	if !p.ServableForRealm("") {
		t.Fatal("u1 恢复后应可服务")
	}
	// u2 仍满：SlotWait 仍为真（还有号在忙），但请求已经能选到 u1。
	if !p.SlotWaitForRealm("m", "") {
		t.Fatal("u2 仍 TPM 满，SlotWait 应仍报告有号在忙")
	}
	// u2 的样本也滑出窗口：没有号忙了，SlotWait 归假（无需排队）。
	c2 := p.tpm["u2"]
	c2.mu.Lock()
	c2.samples[0].at = time.Now().Add(-tpmWindow - time.Second)
	c2.mu.Unlock()
	if p.SlotWaitForRealm("m", "") {
		t.Fatal("两号窗口都过了，不应再排队")
	}
}

// TestTPMObservationSurfaces 观测面与选号面同口径：按 realm 列可用账号的三个粒度、
// 模型锁池视图的 Servable 计数、选号失败成因拆解（NoPick）都必须把 TPM 到上限的号当作
// 「号忙」，否则面板/503 hint 会给出与真实可达性矛盾的数字。
//
// 变异判据：
//   - 删 realm.go 三处任一的 `|| p.tpmFull(e, now)` → 对应 Available* 断言红；
//   - 删 modelview.go 的 `&& !p.tpmFull(e, now)` → Servable 断言红；
//   - 删 nopick.go 的 `|| p.tpmFull(e, now)` → InFlightFull/Healthy 断言红。
func TestTPMObservationSurfaces(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetMaxTPM(1000)
	// u1 烧满 TPM；u2 在模型 m 上处于 6004 模型级冷却（让 ModelLockView 有一行可算）。
	p.RecordTokenUsage("u1", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 1000})
	p.CooldownSoftForModel("u2", 10*time.Minute, time.Now().Add(30*time.Minute), "m", "model 6004")

	if uids := p.AvailableUIDsForRealm(""); len(uids) != 1 || uids[0] != "u2" {
		t.Fatalf("AvailableUIDsForRealm 应只剩 u2，实际 %v", uids)
	}
	if uids := p.AvailableUIDsForModelRealm("m", ""); len(uids) != 0 {
		t.Fatalf("u1 TPM 满、u2 模型冷却，带模型的可分配集合应为空，实际 %v", uids)
	}
	if uids := p.WeightedAvailableUIDsForModelRealm("m", ""); len(uids) != 0 {
		t.Fatalf("带权重的可分配集合应为空，实际 %v", uids)
	}

	rows := p.ModelLockView()
	if len(rows) != 1 {
		t.Fatalf("应有一行 (realm, m) 锁池记录，实际 %d 行", len(rows))
	}
	if rows[0].Servable != 0 {
		t.Fatalf("u1 TPM 满不算可服务，Servable 应为 0，实际 %d", rows[0].Servable)
	}

	// 选号失败成因拆解：u1 归「号忙」（在途/TPM），u2 归模型冷却，不是「健康却没选中」。
	n := p.NoPickForRealm("m", "", nil)
	if n.InFlightFull != 1 || n.Healthy != 0 {
		t.Fatalf("u1 应归 in_flight_full=1 且 healthy=0，实际 %s", n)
	}
}

// TestTPMFallbackPath 全冷却兜底（fallback_earliest_expiry）同样不得把 TPM 到上限的号
// 捞回来：兜底是最后一道选号路径，漏判就等于 TPM 没生效。
//
// 变异判据：删 pick.go 兜底里的 `if p.tpmFull(e, now) { continue }` → 本用例红。
func TestTPMFallbackPath(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.SetMaxTPM(1000)

	// 两号都进软冷却（healthy 全灭 → 正常路径 cands 为空 → 走兜底）。
	// u1 到期更早（兜底本会优先选它），但它 TPM 已满。
	p.Cooldown("u1", CoolSoft, time.Minute, "test")
	p.Cooldown("u2", CoolSoft, 10*time.Minute, "test")
	p.RecordTokenUsage("u1", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 1000})

	if a := p.PickExcludingForRealm(nil, "m", ""); a == nil || a.UID != "u2" {
		t.Fatalf("兜底路径应跳过 TPM 到上限的 u1 选 u2，实际 %v", a)
	}
	// u2 也满：兜底也选不到（不能为了出票把满 TPM 的号捞回来）。
	p.RecordTokenUsage("u2", TokenUsageDelta{HasTotalTokens: true, TotalTokens: 1000})
	if a := p.PickExcludingForRealm(nil, "m", ""); a != nil {
		t.Fatalf("两号都 TPM 到上限，兜底应返回 nil，实际 %v", a)
	}
}
