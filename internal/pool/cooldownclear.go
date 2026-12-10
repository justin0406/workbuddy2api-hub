// cooldownclear.go 运维手动清冷却（面板「清除冷却」按钮的服务端实现）。
//
// 为什么要有这个入口：账号/模型级冷却本来就该等它自己到期，但冷却有三类误判来源——
// ① 上游把一次抖动报成 429（本仓按 Retry-After 冷却，最长可到 soft_rate_max）；
// ② 模型级 6004 的对齐墙钟被上游给了个很远的值，实际早就恢复了；
// ③ 运维刚排查完、明确知道这次是误判。
// 这三类情形下「等下去」是纯损失：号是好的，只是被自家闸门挡着。此前只能靠
// pause+resume 或 Revive（后者连禁用/降权一起清，太重）间接达到目的。
//
// 与 Revive 的分界（**不要混用**）：
//   - Revive 是「无条件恢复」：清禁用 + 暂停 + 冷却 + 熔断 + 降权 + 各计数，一句话
//     「这个号当我没判过」。
//   - 本文件的两个方法是「只清冷却域」：不动 disabled / paused / 熔断 / 连败降权。
//     号若仍被禁用，清完冷却照样不可用——这是刻意的，避免运维点一下冷却按钮就把一个
//     真正该重登的号放回池子。
package pool

import "time"

// ClearCooldown 清除账号级冷却域（until / coolKind / softStreak / reason），
// 以及随之失效的模型级独立冷却（modelCooldowns）。
//
// 为什么连 softStreak 一起清：softStreak 是软冷却是数（指数退避的指数）。只清 until
// 不清它，下一次软冷却会直接按已经累积的指数退避——运维「我确认这是误判」的判断
// 等于没生效，下次还罚得更久。清除语义与 clearCoolingLocked 一致。
//
// 为什么模型级冷却也一起清：modelCooldowns 是「该模型在此账号上不可用」，与账号级
// 冷却是同一类闸门、同一批误判来源（6004 的墙钟对齐）。分两个按钮是为了粒度，
// 但清账号级时留着模型级会让「清完还是选不到这号跑这个模型」，与按钮文案不符。
// 需要只清模型的场景用 ClearModelCooldowns。
//
// reason 的处理：未禁用时 reason 承载的是冷却原因，可清；已禁用时 reason 是**禁用原因**，
// 必须留着——否则面板上那个号会变成「已禁用但不知道为啥」，运维无从判断该不该重登。
//
// 返回 (存在, 是否真的清掉了什么)。第二个返回值供面板区分「清成功了」与「本来就没冷却」，
// 前者回「已清除」，后者回「无冷却」——比统一回「成功」诚实。
func (p *Pool) ClearCooldown(uid string) (bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, false
	}
	cleared := false
	if !e.until.IsZero() || e.coolKind != 0 || e.softStreak != 0 || len(e.modelCooldowns) > 0 {
		cleared = true
	}
	e.until = time.Time{}
	e.coolKind = 0
	e.softStreak = 0
	e.modelCooldowns = nil
	if !e.disabled {
		e.reason = ""
	}
	if cleared {
		p.dirty.Store(true) // until/coolKind/reason/softStreak 都进 state.json，改完必须落盘
	}
	return true, cleared
}

// ClearModelCooldowns 只清该账号的模型级独立冷却（6004 限流 / 11102 负缓存），
// 账号级冷却、禁用、暂停、熔断一概不动。返回 (存在, 清掉的条数)。
//
// 用途：某个模型在这个号上被判了很远的墙钟，而账号本身完全健康——此时清账号级冷却
// 是过度操作（会把别的模型上真实生效的冷却也干掉），只清这一个模型才精确。
func (p *Pool) ClearModelCooldowns(uid string) (bool, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, 0
	}
	n := len(e.modelCooldowns)
	if n == 0 {
		return true, 0
	}
	e.modelCooldowns = nil
	p.dirty.Store(true)
	return true, n
}

// SetNoCooldown 设置账号是否豁免软冷却（限流 / 模型繁忙 / 不可用）。
//
// 打开时顺手清掉已生效的冷却：开关的语义是「这个号不该被时机判断挡住」，留着旧冷却
// 等于「开了还是要等」。这与 cli2api 的 no_cooldown 同一取向，也是本仓
// 「clear_cooldown 之后为什么还会冷」这类困惑的来源。
//
// 关闭时**不动**当前冷却（不主动补罚，也不清）：运维改回默认策略后，下一次真实失败
// 照常写冷却；此刻若刚好在冷却中，那是它本来就该在的状态。
//
// 返回 (存在, 是否真的清掉了冷却)。硬冷却（积分耗尽）**不在本开关的清理范围**内——
// 它不是时机判断，清了只会让请求反复撞 402（见 entry.noCooldown 注释）。
func (p *Pool) SetNoCooldown(uid string, on bool) (bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false, false
	}
	if e.noCooldown == on {
		return true, false
	}
	e.noCooldown = on
	cleared := false
	if on && e.coolKind != CoolHard {
		if !e.until.IsZero() || e.softStreak != 0 || len(e.modelCooldowns) > 0 {
			cleared = true
		}
		e.until = time.Time{}
		e.coolKind = 0
		e.softStreak = 0
		e.modelCooldowns = nil
		if !e.disabled {
			e.reason = ""
		}
	}
	p.dirty.Store(true)
	return true, cleared
}
