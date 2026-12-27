package usage

import (
	"fmt"
	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"testing"
	"time"
)

// oldUsedFn 是 main.go 里注入给 predict 的旧 UsedFn 闭包的逐字复刻：
// 「ModelWindow(Window{From,To}) 全量扫桶 + 按 (uid, model[, realm]) 过滤求和」。
// 每个事件组合各调一次 → 复杂度 O(组合数 × 桶数)。新实现必须与它**逐位相等**。
func oldUsedFn(r *Recorder) func(uid, model, realm string, from, to time.Time) int64 {
	return func(uid, model, realm string, from, to time.Time) int64 {
		rows := r.ModelWindow(Window{From: from, To: to})
		var sum int64
		for _, row := range rows {
			if row.UID != uid || row.Model != model {
				continue
			}
			if realm != "" && row.Realm != "" && row.Realm != realm {
				continue
			}
			sum += row.Tokens
		}
		return sum
	}
}

// seedIndexFixture 造一批跨小时/跨天/跨域/跨倍率/带别名/带脏 scope 的桶。
func seedIndexFixture(t *testing.T) *Recorder {
	t.Helper()
	r := New("")
	base := time.Date(2026, 12, 8, 0, 0, 0, 0, cst.Loc)
	models := []string{"m1", "m2", "cn:m3", ""}
	uids := []string{"u1", "u2"}
	realms := []string{"cn", "global", ""}
	rates := []string{"", "1.0", "2.0"}
	n := 0
	for d := 0; d < 4; d++ {
		for h := 0; h < 6; h++ {
			ts := base.Add(time.Duration(d)*24*time.Hour + time.Duration(h)*time.Hour)
			for _, realm := range realms {
				for _, uid := range uids {
					for _, m := range models {
						for _, rate := range rates {
							// 让每个桶的 token 都不同，避免「巧合相等」掩盖口径差异。
							n++
							r.Add(ts, realm, uid, m, Delta{
								TotalTokens: int64(n), HasTotal: true,
								ModelRate: rate,
							}, n%3 != 0)
						}
					}
				}
			}
		}
	}
	// 日桶（Rollup 折叠出来的长期数据）：窗口判定按日起点。
	r.mu.Lock()
	for d := 0; d < 6; d++ {
		day := base.Add(-time.Duration(d+1) * 24 * time.Hour).Format(dayLayout)
		scope := "d:" + day
		for _, realm := range realms {
			for _, uid := range uids {
				for _, m := range models {
					n++
					r.buckets[scope+"|"+realm+"|"+uid+"|"+m+"|"] = &bucket{
						Scope: scope, Realm: realm, UID: uid, Model: m,
						Req: 1, TT: int64(n),
					}
				}
			}
		}
	}
	// 脏 scope：解析不出时间，窗口口径下必须被排除，无窗口口径下必须计入。
	r.buckets["d:坏日期|cn|u1|m1|"] = &bucket{Scope: "d:坏日期", Realm: "cn", UID: "u1", Model: "m1", Req: 1, TT: 9999}
	r.buckets["x:2026-01-01|cn|u1|m1|"] = &bucket{Scope: "x:2026-01-01", Realm: "cn", UID: "u1", Model: "m1", Req: 1, TT: 8888}
	// 本 fixture 直接往桶表里塞了日桶/脏桶（绕过 Add），补一次汇总重建。
	r.rebuildSummaryLocked()
	r.mu.Unlock()
	r.SetAliasMerge(func(realm, model string) string {
		if model == "m2" {
			return "m1"
		}
		return ""
	})
	return r
}

// TestModelIndexMatchesOldUsedFn 新索引与旧实现逐项相等（预测输入，错一点就会改变
// 用户看到的预测）。覆盖：窗口边界（含/不含两端）、无窗口口径、域过滤、别名归并、
// 多倍率桶、脏 scope、日桶。
func TestModelIndexMatchesOldUsedFn(t *testing.T) {
	r := seedIndexFixture(t)
	oldFn := oldUsedFn(r)
	ix := r.BuildModelIndex()
	if ix.Series() == 0 {
		t.Fatalf("索引为空，fixture 没造出桶")
	}

	base := time.Date(2026, 12, 8, 0, 0, 0, 0, cst.Loc)
	uids := []string{"u1", "u2", "u3"}
	models := []string{"m1", "m2", "m3", "cn:m3", "(unknown)", "nope"}
	realms := []string{"", "cn", "global", "CN"}
	froms := []time.Time{
		{},
		base,
		base.Add(30 * time.Minute), // 桶起点 < from → 该小时桶必须被排除
		base.Add(25 * time.Hour),
		base.Add(-72 * time.Hour),
		base.Add(-400 * 24 * time.Hour),
	}
	tos := []time.Time{
		{},
		base,
		base.Add(2 * time.Hour),
		base.Add(3*24*time.Hour + 5*time.Hour),
		base.Add(-24 * time.Hour),
	}

	checked := 0
	for _, uid := range uids {
		for _, model := range models {
			for _, realm := range realms {
				for _, from := range froms {
					for _, to := range tos {
						want := oldFn(uid, model, realm, from, to)
						got := ix.Sum(uid, model, realm, from, to)
						if got != want {
							t.Fatalf("口径漂移 uid=%q model=%q realm=%q from=%v to=%v: 新=%d 旧=%d",
								uid, model, realm, from, to, got, want)
						}
						checked++
					}
				}
			}
		}
	}
	if checked < 1000 {
		t.Fatalf("对比样本太少（%d），覆盖不足", checked)
	}
}

// TestModelIndexMatchesOldUsedFnOnEveryPair 直接按 fixture 里真实出现过的
// (uid, model, realm) 组合逐一对比（上面那张网格里有大量「不存在」的组合，
// 全是 0 == 0，覆盖不到真实有值的路径）。
func TestModelIndexMatchesOldUsedFnOnEveryPair(t *testing.T) {
	r := seedIndexFixture(t)
	oldFn := oldUsedFn(r)
	ix := r.BuildModelIndex()

	base := time.Date(2026, 12, 8, 0, 0, 0, 0, cst.Loc)
	pairs := [][3]string{}
	for _, uid := range []string{"u1", "u2"} {
		for _, model := range []string{"m1", "m2", "m3", "(unknown)"} {
			for _, realm := range []string{"", "cn", "global"} {
				pairs = append(pairs, [3]string{uid, model, realm})
			}
		}
	}
	nonZero := 0
	for i := 0; i < 120; i++ {
		from := base.Add(time.Duration(i)*3*time.Hour - 48*time.Hour)
		to := from.Add(time.Duration(1+i%7) * 24 * time.Hour)
		for _, p := range pairs {
			want := oldFn(p[0], p[1], p[2], from, to)
			got := ix.Sum(p[0], p[1], p[2], from, to)
			if got != want {
				t.Fatalf("口径漂移 pair=%v from=%v to=%v: 新=%d 旧=%d", p, from, to, got, want)
			}
			if want != 0 {
				nonZero++
			}
		}
	}
	if nonZero == 0 {
		t.Fatalf("所有对比都是 0==0，没有覆盖到有值的路径")
	}
}

// TestModelIndexCacheReusesAndRefreshes 缓存：桶没变就复用同一份（一次窗口聚合
// 服务整轮预测），桶变了在 TTL 后重建。
func TestModelIndexCacheReusesAndRefreshes(t *testing.T) {
	r := New("")
	now := time.Now()
	r.Add(now, "cn", "u1", "m1", Delta{TotalTokens: 10, HasTotal: true}, true)

	a := r.ModelIndex()
	b := r.ModelIndex()
	if a != b {
		t.Fatalf("桶没变时应复用同一份索引")
	}
	if got := a.Sum("u1", "m1", "cn", now.Add(-time.Hour), now.Add(time.Hour)); got != 10 {
		t.Fatalf("索引求和 = %d, want 10", got)
	}

	// 桶变了：BuildModelIndex（不读缓存）必须立刻反映新数据。
	r.Add(now, "cn", "u1", "m1", Delta{TotalTokens: 5, HasTotal: true}, true)
	fresh := r.BuildModelIndex()
	if got := fresh.Sum("u1", "m1", "cn", now.Add(-time.Hour), now.Add(time.Hour)); got != 15 {
		t.Fatalf("重建后索引求和 = %d, want 15", got)
	}
}

// TestModelIndexMatchesOldAfterRollup 折叠/淘汰之后，新旧口径仍逐位一致。
func TestModelIndexMatchesOldAfterRollup(t *testing.T) {
	r := New("")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, cst.Loc)
	for d := 0; d < 200; d++ {
		for h := 0; h < 3; h++ {
			ts := now.Add(-time.Duration(d)*24*time.Hour - time.Duration(h)*time.Hour)
			r.Add(ts, "cn", fmt.Sprintf("u%d", d%3), "m1",
				Delta{TotalTokens: int64(d*10 + h), HasTotal: true}, true)
		}
	}
	r.Rollup(now)

	oldFn := oldUsedFn(r)
	ix := r.BuildModelIndex()
	for d := 0; d < 200; d += 7 {
		from := now.Add(-time.Duration(d+3) * 24 * time.Hour)
		to := now.Add(-time.Duration(d) * 24 * time.Hour)
		for _, uid := range []string{"u0", "u1", "u2"} {
			want := oldFn(uid, "m1", "cn", from, to)
			got := ix.Sum(uid, "m1", "cn", from, to)
			if got != want {
				t.Fatalf("折叠后口径漂移 uid=%s from=%v to=%v: 新=%d 旧=%d", uid, from, to, got, want)
			}
		}
	}
}
