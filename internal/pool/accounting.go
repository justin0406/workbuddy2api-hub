package pool

import "time"

// AttemptAccounting 一次上游尝试结束后的批量记账字段（WB-08）：零值项跳过，
// 非零项在**同一次** p.mu 写锁内按单方法既有口径依次落账，把成功请求的记账
// 加锁次数从 5~6 次压到 1~2 次（首帧成功一次 + 流尾用量/成本一次）。
//
// 字段语义与对应单方法逐一相同：
//   - Success → NoteSuccess
//   - ClearModel → BlockModelClear（清 11102/11158 模型负缓存）
//   - RecordUsage/Delta → RecordTokenUsage
//   - TTFBMs → NoteLatency（<=0 跳过）
//   - HasCredit/CostModel/Credit/Tokens → NoteModelCost
//   - QuotaModel/QuotaPercent/QuotaReset → NoteModelQuota
type AttemptAccounting struct {
	Success    bool
	ClearModel string

	RecordUsage bool
	Delta       TokenUsageDelta
	TTFBMs      int64

	CostModel string
	HasCredit bool
	Credit    float64
	Tokens    int

	QuotaModel   string
	QuotaPercent int
	QuotaReset   time.Time
}

// ApplyAttemptAccounting 在单次 p.mu 写锁内完成一次尝试的全部记账。
// 全零字段直接返回（不取锁）；账号不存在时同各单方法一样静默忽略。
func (p *Pool) ApplyAttemptAccounting(uid string, a AttemptAccounting) {
	if uid == "" {
		return
	}
	if !a.Success && a.ClearModel == "" && !a.RecordUsage && a.TTFBMs <= 0 &&
		(!a.HasCredit || a.CostModel == "") &&
		(a.QuotaModel == "" || a.QuotaPercent <= 0 || a.QuotaReset.IsZero()) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e == nil {
		return
	}
	if a.Success {
		p.noteSuccessLocked(e)
	}
	if a.ClearModel != "" {
		p.blockModelClearLocked(e, a.ClearModel)
	}
	if a.RecordUsage {
		p.recordTokenUsageLocked(e, a.Delta)
	}
	if a.TTFBMs > 0 {
		p.noteLatencyLocked(e, a.TTFBMs)
	}
	if a.HasCredit && a.CostModel != "" {
		p.noteModelCostLocked(e, a.CostModel, a.Credit, a.Tokens)
	}
	if a.QuotaModel != "" && a.QuotaPercent > 0 && !a.QuotaReset.IsZero() {
		p.noteModelQuotaLocked(e, a.QuotaModel, a.QuotaPercent, a.QuotaReset)
	}
}
