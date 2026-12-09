package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// —— 抽签阶段对照实现 ——
//
// pick.go 里有两处权重计算：
//
//	初排（pick.go:190-193）  ws[i].w = routingWeightOf(e, maxCredits=全集, now=初排时刻,
//	                                 latRef=同层全集) / usageDiv / predictDivFactor
//	抽签（pick.go:479-490）  w       = routingWeightOf(e, maxCredits=**eligible 子集**,
//	                                 now=**抽签时刻**, latRef=**eligible 子集**) / …
//
// 三项输入都不同（分母集合、延迟基线集合、时钟），所以抽签阶段的 w **不是**初排 w 的重复
// 计算，直接复用会改变 int64 定点权重与累积区间，抽签概率分布随之变化。
// 下面的对照实现把两种口径都显式写出来，供测试断言「现行行为 = 子集口径」且
// 「复用初排口径 ≠ 现行行为」。

const drawScale = 1_000_000 // 与 pickWeighted 的定点放大一致

// drawWeightsForTest 按给定 (maxCredits, latRef, now) 口径算定点权重与总和。
// 无窗口用量（usageCtx 零值 → usageDiv 恒 1）、reqModel 为空（predictDivFactor 恒 1）。
func drawWeightsForTest(p *Pool, cands []*entry, maxCredits int64, latRef float64, now time.Time) ([]int64, int64) {
	weights := make([]int64, len(cands))
	var total int64
	for i, e := range cands {
		w := p.routingWeightOf(e, maxCredits, now, latRef) / p.usageDiv(e, usageCtx{}, now) /
			p.predictDivFactor(e, "")
		weights[i] = int64(w * drawScale)
		total += weights[i]
	}
	return weights, total
}

// drawFromWeights 按累积区间抽签（与 pickWeighted 的扫描口径一致）。
func drawFromWeights(cands []*entry, weights []int64, total int64, frac float64) *entry {
	if len(cands) == 0 {
		return nil
	}
	if total <= 0 {
		idx := int(frac * float64(len(cands)))
		if idx >= len(cands) {
			idx = len(cands) - 1
		}
		return cands[idx]
	}
	r := int64(frac * float64(total))
	if r >= total {
		r = total - 1
	}
	if r < 0 {
		r = 0
	}
	var acc int64
	for i, e := range cands {
		acc += weights[i]
		if r < acc {
			return e
		}
	}
	return cands[len(cands)-1]
}

// legacyDrawPick 现行（改前）抽签口径：maxCredits / latRef 都取**抽签子集**自身。
func legacyDrawPick(p *Pool, cands []*entry, frac float64) (*entry, int64) {
	now := time.Now()
	w, total := drawWeightsForTest(p, cands, secondCredits(cands), latencyRefLocked(cands), now)
	return drawFromWeights(cands, w, total, frac), total
}

// reuseDrawPick 「直接复用初排权重」口径：maxCredits / latRef 取**初排全集**。
func reuseDrawPick(p *Pool, cands []*entry, frac float64, rankMax int64, rankLatRef float64) (*entry, int64) {
	w, total := drawWeightsForTest(p, cands, rankMax, rankLatRef, time.Now())
	return drawFromWeights(cands, w, total, frac), total
}

// entriesOf 按给定 uid 顺序取 entry（测试内单线程，无需持锁）。
func entriesOf(p *Pool, uids ...string) []*entry {
	out := make([]*entry, 0, len(uids))
	for _, uid := range uids {
		out = append(out, p.byUID[uid])
	}
	return out
}

// fracSource 返回一个「按 frac 比例落点」的确定性随机源（n 随调用变化，r 恒落在 [0,n)）。
func fracSource(frac *float64) func(int64) int64 {
	return func(n int64) int64 {
		if n <= 0 {
			return 0
		}
		r := int64(*frac * float64(n))
		if r >= n {
			r = n - 1
		}
		if r < 0 {
			r = 0
		}
		return r
	}
}

// TestPickWeightedEqualWeightsMatchesLegacyDraw 等权重候选的等价性测试：
// 全员权重相等时，抽签必须与独立对照实现逐次一致，且在均匀扫过的 frac 上严格均匀。
func TestPickWeightedEqualWeightsMatchesLegacyDraw(t *testing.T) {
	withNoPickGap(t) // 关掉防撞号窗口，让全部候选始终留在 eligible 里
	p := New("")
	// 闲置补偿置 0：lastUsed 变化不再影响权重，权重只由 credits 决定 → 可重复断言。
	// SetWeights 忽略非正值，故在包内直接置字段。
	p.idleWeightPerHour = 0
	p.idleWeightMax = 0
	uids := []string{"u1", "u2", "u3", "u4", "u5"}
	for _, uid := range uids {
		p.Add(&auth.Auth{UID: uid})
	}
	// 全员 credits=0 → secondCredits 返回 0 → credits 项恒 0 → 权重恒 1.0。
	order := entriesOf(p, uids...) // 初排：cost1k 全 0、权重全等 → 按 uid 升序

	var frac float64
	p.SetRandomSource(fracSource(&frac))

	const sweeps = 200
	counts := map[string]int{}
	for i := 0; i < sweeps; i++ {
		frac = (float64(i) + 0.5) / sweeps
		got := p.Pick()
		if got == nil {
			t.Fatalf("sweep %d: pick 返回 nil", i)
		}
		want, total := legacyDrawPick(p, order, frac)
		if total != int64(len(uids))*drawScale {
			t.Fatalf("等权重候选的定点权重和应为 %d，得到 %d（权重不相等）", int64(len(uids))*drawScale, total)
		}
		if got.UID != want.a.UID {
			t.Fatalf("sweep %d (frac=%.4f): pick=%s，对照实现=%s", i, frac, got.UID, want.a.UID)
		}
		counts[got.UID]++
	}
	for _, uid := range uids {
		if counts[uid] != sweeps/len(uids) {
			t.Errorf("等权重候选 %s 命中 %d 次，应为 %d 次（分布不均）", uid, counts[uid], sweeps/len(uids))
		}
	}
}

// TestPickDrawSequenceStableUnderFixedSeed 固定种子的确定性测试：
// 同一个种子跑 N 次，断言抽中的候选序列与固化期望值一致，且逐步等于独立对照实现。
// 场景刻意让最高余额账号在第 2 步被防撞号窗口挤出 eligible —— 此时抽签阶段的
// maxCredits 子集口径与初排全集口径不同，序列因此能钉住「抽签不是初排权重的复用」。
func TestPickDrawSequenceStableUnderFixedSeed(t *testing.T) {
	old := minPickGap
	minPickGap = time.Hour // 第 1 次选中后，该号在后续 pick 里退出 eligible
	t.Cleanup(func() { minPickGap = old })

	p := New("")
	p.idleWeightPerHour = 0
	p.idleWeightMax = 0
	credits := []struct {
		uid string
		c   int64
	}{{"u1", 1000}, {"u2", 10}, {"u3", 20}, {"u4", 30}, {"u5", 40}}
	for _, c := range credits {
		p.Add(&auth.Auth{UID: c.uid})
		p.SetCredits(c.uid, c.c, 0)
	}

	// 初排顺序（全集 maxCredits=1000）：权重 u1=11、u5=1.4、u4=1.3、u3=1.2、u2=1.1
	rankOrder := entriesOf(p, "u1", "u5", "u4", "u3", "u2")
	rankMax := secondCredits(rankOrder)
	rankLatRef := latencyRefLocked(rankOrder)

	// 固定种子 LCG → frac（改前改后同一序列）
	seed := uint64(20261129)
	nextFrac := func() float64 {
		seed = seed*6364136223846793005 + 1442695040888963407
		return float64(seed>>11) / float64(uint64(1)<<53)
	}

	var frac float64
	p.SetRandomSource(fracSource(&frac))

	const N = 5 // 5 个号：第 6 步 eligible 会空（走 LRU 兜底），不在本用例范围
	picked := make([]string, 0, N)
	reuseSeq := make([]string, 0, N)
	used := map[string]bool{}
	for i := 0; i < N; i++ {
		frac = nextFrac()
		// 本步 eligible = 初排顺序里此前未被本轮选中的号（防撞号窗口 1h）。
		// 必须在 pick 之前算：pick 会在锁内把选中号的 lastUsed 置为 now。
		eligible := make([]*entry, 0, len(rankOrder))
		for _, e := range rankOrder {
			if !used[e.a.UID] {
				eligible = append(eligible, e)
			}
		}
		want, _ := legacyDrawPick(p, eligible, frac)
		reuse, _ := reuseDrawPick(p, eligible, frac, rankMax, rankLatRef)
		reuseSeq = append(reuseSeq, reuse.a.UID)

		got := p.Pick()
		if got == nil {
			t.Fatalf("step %d: pick 返回 nil", i)
		}
		picked = append(picked, got.UID)
		used[got.UID] = true

		if got.UID != want.a.UID {
			t.Fatalf("step %d (frac=%.6f): pick=%s，对照实现=%s", i, frac, got.UID, want.a.UID)
		}
		// eligible 被截断后，子集口径与初排口径的定点权重和必须不同（证明不可复用）。
		if len(eligible) < len(rankOrder) {
			_, subTotal := legacyDrawPick(p, eligible, frac)
			_, reuseTotal := reuseDrawPick(p, eligible, frac, rankMax, rankLatRef)
			if subTotal == reuseTotal {
				t.Fatalf("step %d: 子集口径与初排口径权重和相同（%d），该场景无法区分复用与否", i, subTotal)
			}
		}
	}

	want := []string{"u1", "u5", "u2", "u3", "u4"} // 固化期望序列（现行行为）
	if len(picked) != len(want) {
		t.Fatalf("序列长度 %d != %d", len(picked), len(want))
	}
	for i := range want {
		if picked[i] != want[i] {
			t.Fatalf("固定种子序列漂移：got=%v want=%v", picked, want)
		}
	}
	// 复用初排权重会得到另一条序列 → 这条用例在「抽签复用 ws[i].w」被实现时会失败。
	same := len(reuseSeq) == len(picked)
	if same {
		for i := range picked {
			if picked[i] != reuseSeq[i] {
				same = false
				break
			}
		}
	}
	if same {
		t.Fatalf("复用初排口径的序列与现行序列完全一致（%v），本用例失去判别力", reuseSeq)
	}
	t.Logf("现行序列=%v；复用初排权重会得到=%v", picked, reuseSeq)
}

// TestPickDrawBaselineDiffersFromRankingBaseline 直接钉住「初排权重不可被抽签复用」：
// 最高余额账号退出 eligible 后，子集 maxCredits 与初排全集 maxCredits 不同，
// 两种口径的定点权重和不同，且在均匀扫过的 frac 上抽中的候选必然出现分歧。
func TestPickDrawBaselineDiffersFromRankingBaseline(t *testing.T) {
	p := New("")
	p.idleWeightPerHour = 0
	p.idleWeightMax = 0
	for uid, c := range map[string]int64{"rich": 1000, "a": 10, "b": 20, "c": 30, "d": 40} {
		p.Add(&auth.Auth{UID: uid})
		p.SetCredits(uid, c, 0)
	}
	all := entriesOf(p, "rich", "d", "c", "b", "a")
	eligible := entriesOf(p, "d", "c", "b", "a") // rich 被防撞号窗口挤出

	if secondCredits(all) == secondCredits(eligible) {
		t.Fatalf("前提不成立：全集与子集的 maxCredits 相同（%d）", secondCredits(all))
	}
	_, subTotal := legacyDrawPick(p, eligible, 0.5)
	_, reuseTotal := reuseDrawPick(p, eligible, 0.5, secondCredits(all), latencyRefLocked(all))
	if subTotal == reuseTotal {
		t.Fatalf("两种口径权重和相同（%d），无法证明差异", subTotal)
	}
	if subTotal <= 0 || reuseTotal <= 0 {
		t.Fatalf("权重和必须为正：sub=%d reuse=%d", subTotal, reuseTotal)
	}

	const sweeps = 200
	diff := 0
	for i := 0; i < sweeps; i++ {
		frac := (float64(i) + 0.5) / sweeps
		sub, _ := legacyDrawPick(p, eligible, frac)
		reuse, _ := reuseDrawPick(p, eligible, frac, secondCredits(all), latencyRefLocked(all))
		if sub.a.UID != reuse.a.UID {
			diff++
		}
	}
	if diff == 0 {
		t.Fatalf("扫过 %d 个 frac 两种口径抽中的候选完全一致，权重和不同（%d vs %d）但无判别力",
			sweeps, subTotal, reuseTotal)
	}
	t.Logf("子集口径 total=%d、复用初排口径 total=%d；%d/%d 个 frac 抽中的候选不同",
		subTotal, reuseTotal, diff, sweeps)
}
