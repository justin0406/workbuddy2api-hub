package usage

import (
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// 增量汇总索引
//
// 每来一个请求，Add 在更新原始桶（带 scope、带 rate）的同时，把同一份增量并入
// 一份按 (时间片, realm, uid, model) 预聚合的 scopeSummary。SnapshotWindow /
// ModelWindow / BuildModelIndex 只读这份预聚合结果，不再每次把全部桶拷出来做
// 多维重算（旧实现每次快照/预测索引重建都从桶逐条累加）。
//
// 为什么保留时间片（scope）这一维：报表窗口按「桶起点落在 [from, to]」过滤，
// 小时桶与日桶各有起点；没有 scope 就无法回答任意窗口。请求时生效的倍率
// （rate）不在汇总键里——除 CreditByModel 外所有维度都不按 rate 拆行，而
// CreditByModel 需要的 rate 明细单独放在 scopeSummary.credit。
//
// 一致性：Add 走增量路径；Rollup / load 这类结构性变更之后整表重建
// （rebuildSummaryLocked）。两条路径必须产出完全相同的汇总，测试锁死。

// summaryKey 是汇总行键（不含时间片）：(realm, uid, model)。
type summaryKey struct {
	realm string
	uid   string
	model string
}

// creditRateKey 是 credit 明细的增量汇总键：(realm, uid, 原始模型名, 生效倍率)，
// 与原始桶的 (realm, uid, model, rate) 同粒度（scope 另存于 scopeSummary）。
// 旧实现按桶判定 CreditSamples>0 后把那个桶的完整字段计入 CreditByAccount 与
// CreditByModel——两者都不按倍率/模型/账号拆行的组合都从这份明细合并而来。
type creditRateKey struct {
	realm string
	uid   string
	model string
	rate  string
}

// summaryRow 是一行 (realm, uid, model) 的累计量。
type summaryRow struct {
	acc aggAcc
}

// scopeSummary 是一个时间片（"h:..." 或 "d:..."）内的预聚合。
type scopeSummary struct {
	scope string
	ts    time.Time
	hasTS bool
	rows  map[summaryKey]*summaryRow
	// credit 只收 CreditSamples>0 的桶（与旧实现逐桶判定一致）。行里保存的是
	// 桶的完整 Req/CR/CRN/CRT/CH/CM —— 旧实现按桶整体计入，不只是带 credit
	// 的那几次请求。
	credit map[creditRateKey]*creditAcc
	// total 是本时间片全部桶的合计；Series 直接取它，不必再扫 rows。
	total aggAcc
	// buckets 是本时间片的原始桶数（Snapshot.Buckets 的口径）。
	buckets int
}

// addSummaryLocked 把一次请求的增量并入汇总（调用方持有 r.mu）。
// isNew：本次是否新建了原始桶；wasCredit：合并前该桶是否已有 credit 样本。
func (r *Recorder) addSummaryLocked(b *bucket, inc *bucket, isNew, wasCredit bool) {
	ss := r.summary[b.Scope]
	if ss == nil {
		ts, ok := bucketTime(b.Scope)
		ss = &scopeSummary{
			scope:  b.Scope,
			ts:     ts,
			hasTS:  ok,
			rows:   make(map[summaryKey]*summaryRow),
			credit: make(map[creditRateKey]*creditAcc),
		}
		r.summary[b.Scope] = ss
	}
	ss.total.add(inc)

	k := summaryKey{realm: b.Realm, uid: b.UID, model: b.Model}
	row := ss.rows[k]
	if row == nil {
		row = &summaryRow{}
		ss.rows[k] = row
	}
	row.acc.add(inc)
	if isNew {
		ss.buckets++
	}

	if b.CRN > 0 {
		ck := creditRateKey{realm: b.Realm, uid: b.UID, model: b.Model, rate: b.Rate}
		cr := ss.credit[ck]
		if cr == nil {
			cr = &creditAcc{}
			ss.credit[ck] = cr
		}
		if wasCredit {
			cr.add(inc)
		} else {
			// 桶从「无 credit 样本」变成「有」：旧实现按桶整体计入
			// CreditByModel（含同桶里没观测到 credit 的请求的 Req/CH/CM），
			// 所以补整个桶，而不是只补本次增量。
			cr.add(b)
		}
	}
}

// rebuildSummaryLocked 从原始桶全量重建汇总（Rollup / load 后调用）。
// Add 走增量路径，这里只在结构发生变化时用。
func (r *Recorder) rebuildSummaryLocked() {
	sm := make(map[string]*scopeSummary, len(r.summary))
	for _, b := range r.buckets {
		ss := sm[b.Scope]
		if ss == nil {
			ts, ok := bucketTime(b.Scope)
			ss = &scopeSummary{
				scope:  b.Scope,
				ts:     ts,
				hasTS:  ok,
				rows:   make(map[summaryKey]*summaryRow),
				credit: make(map[creditRateKey]*creditAcc),
			}
			sm[b.Scope] = ss
		}
		ss.total.add(b)
		ss.buckets++

		k := summaryKey{realm: b.Realm, uid: b.UID, model: b.Model}
		row := ss.rows[k]
		if row == nil {
			row = &summaryRow{}
			ss.rows[k] = row
		}
		row.acc.add(b)

		if b.CRN > 0 {
			ck := creditRateKey{realm: b.Realm, uid: b.UID, model: b.Model, rate: b.Rate}
			cr := ss.credit[ck]
			if cr == nil {
				cr = &creditAcc{}
				ss.credit[ck] = cr
			}
			cr.add(b)
		}
	}
	r.summary = sm
}

// merge 并入另一份 aggAcc 的可加字段。
//
// 注意：AvgLatencyMs / AvgTPS / CreditsPer1MTokens / CacheHitRate 是 finish()
// 算出来的派生字段，不能相加；汇总里保存的 aggAcc 不调用 finish()，这些字段
// 恒为零。这里只加原始累计量与均值分母。
func (g *aggAcc) merge(o *aggAcc) {
	g.Requests += o.Requests
	g.Errors += o.Errors
	g.PromptTokens += o.PromptTokens
	g.CompletionTok += o.CompletionTok
	g.TotalTokens += o.TotalTokens
	g.CacheHitTok += o.CacheHitTok
	g.CacheMissTok += o.CacheMissTok
	g.Credits += o.Credits
	g.CreditSamples += o.CreditSamples
	g.CreditTokens += o.CreditTokens
	g.latSum += o.latSum
	g.latSamples += o.latSamples
	g.tpsSum += o.tpsSum
	g.tpsSamples += o.tpsSamples
}

// merge 并入另一份 creditAcc 的原始累计量（不含 finish() 派生字段）。
func (a *creditAcc) merge(o *creditAcc) {
	a.Requests += o.Requests
	a.Credits += o.Credits
	a.CreditSamples += o.CreditSamples
	a.CreditTokens += o.CreditTokens
	a.CacheHitTokens += o.CacheHitTokens
	a.CacheMissTokens += o.CacheMissTokens
}

// bucketDay 把一个桶 scope 解析成 CST 日历日（"2006-01-02"）。脏 scope 返回 false。
func bucketDay(scope string) (string, bool) {
	var ts time.Time
	var err error
	switch {
	case len(scope) > 2 && scope[:2] == "h:":
		ts, err = time.ParseInLocation(hourLayout, scope[2:], cst.Loc)
	case len(scope) > 2 && scope[:2] == "d:":
		ts, err = time.ParseInLocation(dayLayout, scope[2:], cst.Loc)
	default:
		return "", false
	}
	if err != nil {
		return "", false
	}
	return ts.Format(dayLayout), true
}
