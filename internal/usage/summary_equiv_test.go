package usage

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// ---------------------------------------------------------------- 参考实现 ----
//
// 下面是改动前「每次从全部桶重算」的 SnapshotWindow / ModelWindow 原样逻辑
// （只把 r.statsModel 换成等价的本地 statsModel），仅用作等价性测试的对照，
// 生产代码走 summary.go 的增量汇总。

func fullScanSnapshot(r *Recorder, w Window, nicks map[string]string, currentRate func(realm, model string) string) Snapshot {
	from, to := w.bounds()
	explicit := !w.From.IsZero() || !w.To.IsZero()
	windowed := !from.IsZero() || !to.IsZero()

	r.mu.Lock()
	bs := make([]bucket, 0, len(r.buckets))
	for _, b := range r.buckets {
		bs = append(bs, *b)
	}
	merge := r.aliasMerge
	lastErr, failedFlushes := r.lastErr, r.failedFlushes
	r.mu.Unlock()

	statsModel := func(realm, model string) string {
		if merge != nil {
			if dst := merge(realm, model); dst != "" {
				model = dst
			}
		}
		return canonicalUsageModel(model)
	}

	var total aggAcc
	realmAgg := map[string]*aggAcc{}
	acctAgg := map[string]*aggAcc{}
	acctRealm := map[string]string{}
	modelAgg := map[string]*aggAcc{}
	hourSeries := map[string]*aggAcc{}
	daySeries := map[string]*aggAcc{}
	creditAcctAgg := map[string]*creditAcc{}
	creditModelAgg := map[string]*creditAcc{}
	rateCache := map[string]string{}

	since := ""
	matched := 0
	for i := range bs {
		b := &bs[i]
		if b.Scope < since || since == "" {
			since = b.Scope
		}
		if windowed {
			ts, ok := bucketTime(b.Scope)
			if !ok {
				continue
			}
			if !from.IsZero() && ts.Before(from) {
				continue
			}
			if !to.IsZero() && ts.After(to) {
				continue
			}
		}
		matched++
		total.add(b)

		if realmAgg[b.Realm] == nil {
			realmAgg[b.Realm] = &aggAcc{}
		}
		realmAgg[b.Realm].add(b)

		if acctAgg[b.UID] == nil {
			acctAgg[b.UID] = &aggAcc{}
		}
		acctAgg[b.UID].add(b)
		if acctRealm[b.UID] == "" {
			acctRealm[b.UID] = b.Realm
		}

		mName := statsModel(b.Realm, b.Model)
		if modelAgg[mName] == nil {
			modelAgg[mName] = &aggAcc{}
		}
		modelAgg[mName].add(b)

		if strings.HasPrefix(b.Scope, "h:") {
			scope := strings.TrimPrefix(b.Scope, "h:")
			if hourSeries[scope] == nil {
				hourSeries[scope] = &aggAcc{}
			}
			hourSeries[scope].add(b)
		} else {
			scope := strings.TrimPrefix(b.Scope, "d:")
			if daySeries[scope] == nil {
				daySeries[scope] = &aggAcc{}
			}
			daySeries[scope].add(b)
		}
		if b.CRN > 0 {
			ca := creditAcctAgg[b.UID]
			if ca == nil {
				ca = &creditAcc{CreditAgg: CreditAgg{
					Key:      b.UID,
					Realm:    b.Realm,
					Nickname: nicks[b.UID],
				}}
				creditAcctAgg[b.UID] = ca
			}
			ca.add(b)

			model := canonicalUsageModel(b.Model)
			rate := b.Rate
			if rate == "" && currentRate != nil {
				cacheKey := b.Realm + "\x00" + model
				if cached, ok := rateCache[cacheKey]; ok {
					rate = cached
				} else {
					rate = currentRate(b.Realm, model)
					rateCache[cacheKey] = rate
				}
			}
			label := b.Realm + ":" + model
			modelKey := label + "\x00" + rate
			cm := creditModelAgg[modelKey]
			if cm == nil {
				cm = &creditAcc{CreditAgg: CreditAgg{Key: label, Realm: b.Realm, Rate: rate}}
				creditModelAgg[modelKey] = cm
			}
			cm.add(b)
		}
	}

	snap := Snapshot{
		Totals: total.finish(),
		ByRealm: keyed(realmAgg, func(k string) (string, string) {
			return k, ""
		}),
		ByAccount: keyed(acctAgg, func(k string) (string, string) {
			return k, nicks[k]
		}),
		ByModel:         keyed(modelAgg, func(k string) (string, string) { return k, "" }),
		CreditByAccount: creditKeyed(creditAcctAgg),
		CreditByModel:   creditKeyed(creditModelAgg),
		Buckets:         matched,
		LastError:       lastErr,
		FailedFlushes:   failedFlushes,
	}
	for i := range snap.ByAccount {
		snap.ByAccount[i].Realm = acctRealm[snap.ByAccount[i].Key]
	}
	for _, k := range sortedKeys(daySeries) {
		snap.Series = append(snap.Series, Point{T: k, Scope: "day", Agg: daySeries[k].finish()})
	}
	for _, k := range sortedKeys(hourSeries) {
		snap.Series = append(snap.Series, Point{T: k, Scope: "hour", Agg: hourSeries[k].finish()})
	}
	snap.Since = strings.TrimPrefix(strings.TrimPrefix(since, "h:"), "d:")
	if explicit {
		if !w.From.IsZero() {
			snap.WindowFrom = w.From.Format(time.RFC3339)
		}
		if !w.To.IsZero() {
			snap.WindowTo = w.To.Format(time.RFC3339)
		}
	}
	return snap
}

func sortedKeys(m map[string]*aggAcc) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// 与旧实现相同的字典序排序（两两字符串比较即可）。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func fullScanModelWindow(r *Recorder, w Window) []ModelUsage {
	from, to := w.bounds()
	windowed := !from.IsZero() || !to.IsZero()
	r.mu.Lock()
	bs := make([]bucket, 0, len(r.buckets))
	for _, b := range r.buckets {
		bs = append(bs, *b)
	}
	merge := r.aliasMerge
	statsModel := func(realm, model string) string {
		if merge != nil {
			if dst := merge(realm, model); dst != "" {
				model = dst
			}
		}
		return canonicalUsageModel(model)
	}
	agg := make(map[modelUsageKey]ModelUsage)
	for i := range bs {
		b := &bs[i]
		ts, hasTS := bucketTime(b.Scope)
		if windowed {
			if !hasTS {
				continue
			}
			if !from.IsZero() && ts.Before(from) {
				continue
			}
			if !to.IsZero() && ts.After(to) {
				continue
			}
		}
		key := modelUsageKey{
			realm: strings.ToLower(strings.TrimSpace(b.Realm)),
			uid:   b.UID,
			model: statsModel(b.Realm, b.Model),
		}
		cur := agg[key]
		cur.Tokens += b.TT
		cur.Requests += b.Req
		cur.Errors += b.Err
		cur.Credits += b.CR
		cur.CreditSamples += b.CRN
		if hasTS && (cur.FirstAt.IsZero() || ts.Before(cur.FirstAt)) {
			cur.FirstAt = ts
		}
		agg[key] = cur
	}
	r.mu.Unlock()

	out := make([]ModelUsage, 0, len(agg))
	for key, v := range agg {
		v.Realm, v.UID, v.Model = key.realm, key.uid, key.model
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Realm != b.Realm {
			return a.Realm < b.Realm
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.UID < b.UID
	})
	return out
}

func assertSnapshotsEqual(t *testing.T, name string, got, want Snapshot) {
	t.Helper()
	got.Generated, want.Generated = "", ""
	got.FileBytes, want.FileBytes = 0, 0
	if reflect.DeepEqual(got, want) {
		return
	}
	gj, _ := json.MarshalIndent(got, "", "  ")
	wj, _ := json.MarshalIndent(want, "", "  ")
	t.Fatalf("%s: 增量汇总与原全量计算不等价\n--- got ---\n%s\n--- want ---\n%s", name, gj, wj)
}

// ---------------------------------------------------------------- 等价测试 ----

// 增量汇总（Add 同步维护）必须与「从全部桶逐条重算」的旧逻辑逐字段一致：
// 窗口过滤、rate 折叠、别名归并、倍率回填、credit 从无到有、时序排序。
func TestIncrementalSummaryMatchesFullScan(t *testing.T) {
	r := New("")
	rng := rand.New(rand.NewSource(20261223))
	base := time.Now().In(cst.Loc).Truncate(time.Hour)
	// 一个 uid 固定属于一个 realm：旧实现在「同一 uid 跨 realm」时按 map 遍历
	// 首个桶定展示域，本身就不确定；等价性测试不制造这种歧义输入。
	uids := []string{"u1", "u2", "u3"}
	uidRealms := []string{"cn", "global", ""}
	models := []string{"m1", "m2", "m3", "cn:m1", "global:m2", ""}
	rates := []string{"", "0.5", "1.0"}

	// 同一桶反复写入：混合有/无 credit、有/无缓存，覆盖「桶内首次出现 credit」的
	// 整体计入语义，以及 rate 桶折叠成一行汇总。
	for i := 0; i < 12; i++ {
		r.Add(base.Add(-time.Duration(i%3)*time.Hour), "cn", "u1", "m1", Delta{
			PromptTokens:     int64(i * 3),
			HasPromptTokens:  true,
			CompletionTokens: int64(i),
			HasCompletion:    true,
			CacheHitTokens:   int64(i * 7),
			CacheMissTokens:  int64(i * 2),
			HasCache:         i%2 == 0,
			Credit:           float64(i) * 0.25,
			HasCredit:        i%3 != 0,
			LatencyMs:        int64(i * 11),
			HasLatency:       true,
			TokensPerSecond:  float64(i) * 1.5,
			HasTPS:           true,
			ModelRate:        "0.5",
		}, i%4 != 0)
	}
	for i := 0; i < 600; i++ {
		at := base.Add(-time.Duration(rng.Intn(20*24)) * time.Hour)
		if i%3 != 0 {
			at = base.Add(-time.Duration(rng.Intn(96)) * time.Hour)
		}
		d := Delta{
			PromptTokens:     int64(rng.Intn(100)),
			HasPromptTokens:  rng.Intn(5) != 0,
			CompletionTokens: int64(rng.Intn(50)),
			HasCompletion:    rng.Intn(4) != 0,
			TotalTokens:      int64(rng.Intn(160)),
			HasTotal:         rng.Intn(3) != 0,
			CacheHitTokens:   int64(rng.Intn(80)),
			CacheMissTokens:  int64(rng.Intn(20)),
			HasCache:         rng.Intn(2) == 0,
			Credit:           float64(rng.Intn(9)) / 4,
			HasCredit:        rng.Intn(3) == 0,
			LatencyMs:        int64(rng.Intn(500)),
			HasLatency:       rng.Intn(3) != 0,
			TokensPerSecond:  float64(rng.Intn(70)),
			HasTPS:           rng.Intn(3) == 0,
			ModelRate:        rates[rng.Intn(len(rates))],
		}
		ui := rng.Intn(len(uids))
		r.Add(at, uidRealms[ui], uids[ui], models[rng.Intn(len(models))], d, rng.Intn(8) != 0)
	}
	r.SetAliasMerge(func(realm, model string) string {
		if model == "m2" {
			return "m1"
		}
		return ""
	})
	r.Rollup(time.Now()) // 折叠旧小时桶、滚动分片窗口（同时重建一次汇总）

	nicks := map[string]string{"u1": "甲", "u2": "乙"}
	currentRate := func(realm, model string) string {
		if model == "m1" {
			return "0.79"
		}
		return ""
	}
	windows := []Window{
		{},
		{From: base.Add(-24 * time.Hour)},
		{From: base.Add(-5 * 24 * time.Hour), To: base.Add(-24 * time.Hour)},
		{To: base.Add(-3 * 24 * time.Hour)},
		{From: base.Add(-60 * 24 * time.Hour), To: base.Add(-30 * 24 * time.Hour)},
		{From: base.Add(-10 * 24 * time.Hour), To: base},
	}
	for i, w := range windows {
		name := fmt.Sprintf("window[%d]=%+v", i, w)
		assertSnapshotsEqual(t, name, r.SnapshotWindow(w, nicks, currentRate), fullScanSnapshot(r, w, nicks, currentRate))
		if got, want := r.ModelWindow(w), fullScanModelWindow(r, w); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s ModelWindow 不等价:\n got=%+v\nwant=%+v", name, got, want)
		}
	}

	// 增量路径继续 Add 一笔（不再重建汇总），口径仍与全量重算一致。
	r.Add(base.Add(-30*time.Minute), "cn", "u9", "m9", Delta{
		TotalTokens: 321, HasTotal: true, Credit: 1.25, HasCredit: true, ModelRate: "0.8",
	}, true)
	w := Window{From: base.Add(-48 * time.Hour)}
	assertSnapshotsEqual(t, "add-after-rollup", r.SnapshotWindow(w, nicks, currentRate), fullScanSnapshot(r, w, nicks, currentRate))

	// 手动整表重建后也必须与增量结果相同（两条路径收敛到同一份汇总）。
	before := r.SnapshotWindow(w, nicks, currentRate)
	r.mu.Lock()
	r.rebuildSummaryLocked()
	r.mu.Unlock()
	after := r.SnapshotWindow(w, nicks, currentRate)
	assertSnapshotsEqual(t, "incremental-vs-rebuilt", before, after)

	// ModelIndex 与 ModelWindow 同口径。
	ix := r.BuildModelIndex()
	from := base.Add(-24 * time.Hour)
	for _, row := range r.ModelWindow(Window{From: from, To: base}) {
		if row.Realm == "" {
			continue
		}
		if got := ix.Sum(row.UID, row.Model, row.Realm, from, base); got != row.Tokens {
			t.Fatalf("ModelIndex.Sum(%s,%s,%s)=%d, ModelWindow tokens=%d", row.UID, row.Model, row.Realm, got, row.Tokens)
		}
	}
}

// (realm, uid, model) 汇总行不随 rate 拆行：同小时同三元组两个倍率桶 → 1 行。
func TestSummaryFoldsRateBuckets(t *testing.T) {
	r := New("")
	at := time.Now().In(cst.Loc).Truncate(time.Hour)
	r.Add(at, "cn", "u1", "m1", Delta{TotalTokens: 10, HasTotal: true, ModelRate: "1.0"}, true)
	r.Add(at, "cn", "u1", "m1", Delta{TotalTokens: 20, HasTotal: true, ModelRate: "2.0"}, true)
	r.Add(at, "cn", "u1", "m1", Delta{TotalTokens: 30, HasTotal: true, ModelRate: "2.0"}, true)

	scope := "h:" + at.Format(hourLayout)
	r.mu.Lock()
	ss := r.summary[scope]
	var rows, buckets int
	var tokens int64
	if ss != nil {
		rows = len(ss.rows)
		buckets = ss.buckets
		for _, row := range ss.rows {
			tokens += row.acc.TotalTokens
		}
	}
	r.mu.Unlock()
	if rows != 1 {
		t.Fatalf("summary rows=%d, want 1（rate 维度应折叠进 (realm,uid,model) 汇总）", rows)
	}
	if buckets != 2 {
		t.Fatalf("scope 原始桶数=%d, want 2（两个 rate 桶）", buckets)
	}
	if tokens != 60 {
		t.Fatalf("汇总 token=%d, want 60", tokens)
	}
	if got := r.Snapshot(24, nil); got.Buckets != 2 || got.Totals.TotalTokens != 60 {
		t.Fatalf("Snapshot buckets=%d tokens=%d, want 2/60", got.Buckets, got.Totals.TotalTokens)
	}
}
