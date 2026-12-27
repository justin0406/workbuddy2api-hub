package server

import (
	"context"
	"sync/atomic"
	"time"
)

// rotateState 收拢一次 chatCompletions 请求里账号/模型轮转的可变状态。
//
// 重构前这些状态是散落在 chatCompletions 里、被十几个闭包共同捕获的局部变量
// （triedFor / fallbackTriedFor / nextBackoff 等），读写点穿越两千多行，很难
// 一眼看清哪条路径改了哪份状态。集中到这里后：
//   - 字段只描述状态，方法承载「记一次尝试 / 消耗一次性提示 / 推进退避」这类
//     小而明确的迁移；
//   - 容易出错的细节（fallbackTriedFor("") 的预检查表、退避序号独立于 for 的 i）
//     都留在类型实现里，调用方不再自己维护 map 的零值逻辑。
//
// 只服务单请求：chatCompletions 里 newRotateState 一次，请求内串行使用，无需加锁。
type rotateState struct {
	// tried 按模型记录本请求已试过的账号：model -> uid 集合。模型降级后新模型
	// 有自己的表，原模型上试过的号不带过去。
	tried map[string]map[string]bool
	// fallbackTried 按账号记录本请求已试过的降级目标模型：uid -> model 集合。
	// 不能全局一张表：A 在 M 上 6004 后把 T1/T2 都试过，B 在 M 上再 6004 时
	// 如果共用这张表，B 会跳过全部备用模型。key "" 表示「还没选中账号」的
	// 预检查/无号 fallback 路径。
	fallbackTried map[string]map[string]bool
	// activeFallbackTried 指向「当前正在尝试的账号」的降级去重表：选中账号后
	// 切到该账号的表；还没选号（本地预检查）或暂时选不到号时沿用上一张表。
	activeFallbackTried map[string]bool

	// pinUID 模型降级后「回到同一账号」的一次性提示（limit_order=model_first：
	// 同账号换模型）。下一轮优先它；选不到才回落粘性/普通轮换。消费即清。
	pinUID string
	// paramInvalidRetried 本次请求是否已为 11133（模型供应商拒绝参数）同号重试过一次。
	paramInvalidRetried bool
	// paramInvalidRetryUID 非空 = 下一轮要钉死用这个账号重试（11133 偶发重试：同号
	// 才能保住账号级前缀缓存，换号就是几十万 token 的全量 miss）。
	paramInvalidRetryUID string

	// accountBudget 本轮先换号的换号预算：每次进入选号前按当前模型可路由账号数
	// 重算（0 配置语义），未装配限流 tracker 时退回 h.cfg.MaxRotate。
	accountBudget int
	// accountTries 已消耗的 account-first 6004 换号预算计数。
	accountTries int
	// accountBudgetSpent 先换号预算用完：下一轮不再选新号，只走 acct==nil 的
	// fallback/429 出口（保证最后一个号 6004 也能进入备用模型）。
	accountBudgetSpent bool

	// upstreamTries 本请求真实发出的上游调用总数（含同号重试/降级链/救援重发）。
	upstreamTries int
	// maxUpstreamTries 上游调用总数硬闸：MaxRotate + rotateTryBudgetExtra。
	maxUpstreamTries int
	// rotateStarted 轮转墙钟预算起点；进入轮转循环前由 markStart 记下。
	rotateStarted time.Time
	// rotateStep 退避阶梯序号：独立于 for 的 i（i 被 i-- 退档时退避仍要递增）。
	rotateStep int

	// extraUpstreamTries 续写/救援换段 goroutine 回报的上游调用数（WB-17 纳入
	// 上游调用预算计数）：与主协程写的 upstreamTries 分开用原子变量累计，避免跨
	// goroutine 数据竞争。
	extraUpstreamTries atomic.Int64
}

// newRotateState 构造一次请求的轮转状态。maxRotate 取 h.cfg.MaxRotate，上游尝试
// 硬闸 = maxRotate + rotateTryBudgetExtra（与重构前逐字一致）。
//
// 墙钟起点不在这里取：原实现直到进入轮转循环前才 time.Now()，提前到构造时会让
// 前面本地校验/选号准备的耗时也计入 rotateWallBudget；因此由 markStart 在同一
// 位置单独记下。
func newRotateState(maxRotate int) *rotateState {
	s := &rotateState{
		tried:            map[string]map[string]bool{},
		fallbackTried:    map[string]map[string]bool{},
		maxUpstreamTries: maxRotate + rotateTryBudgetExtra,
	}
	s.activeFallbackTried = s.fallbackTriedFor("")
	return s
}

// markStart 记下轮转墙钟预算起点（须在进入轮转循环前调用）。
func (s *rotateState) markStart(now time.Time) { s.rotateStarted = now }

// triedFor 返回 model 的已试账号集合，按需建表。
func (s *rotateState) triedFor(model string) map[string]bool {
	m := s.tried[model]
	if m == nil {
		m = map[string]bool{}
		s.tried[model] = m
	}
	return m
}

// markTried 把账号 uid 记入 model 的已试集合（本轮已选过它）。
func (s *rotateState) markTried(uid, model string) { s.triedFor(model)[uid] = true }

// untry 把账号 uid 从 model 的已试集合移除：排队、首帧否决的抢救重发、11153
// 修复等「不是账号过错」的重试要让同一个号还能再被试一次。
func (s *rotateState) untry(uid, model string) { delete(s.triedFor(model), uid) }

// isTried 报告账号 uid 是否已在 model 上试过。
func (s *rotateState) isTried(uid, model string) bool { return s.triedFor(model)[uid] }

// clearTried 清空所有模型的已试账号集合（全池 6004 冷却后整池改道新模型）。
func (s *rotateState) clearTried() { clear(s.tried) }

// fallbackTriedFor 返回 uid 的已试降级目标集合，按需建表。
func (s *rotateState) fallbackTriedFor(uid string) map[string]bool {
	m := s.fallbackTried[uid]
	if m == nil {
		m = map[string]bool{}
		s.fallbackTried[uid] = m
	}
	return m
}

// markFallbackTried 记录当前账号已试过降级目标 to（由 applyFallback 调用）。
func (s *rotateState) markFallbackTried(to string) { s.activeFallbackTried[to] = true }

// setActiveAccount 把降级去重表切到 uid 对应的账号表（"" = 尚未选号的预检查表）。
func (s *rotateState) setActiveAccount(uid string) { s.activeFallbackTried = s.fallbackTriedFor(uid) }

// takePinUID 取走 model_first 降级后「回到同一账号」的一次性提示（消费即清）。
// 调用方须先确认本轮允许尝试 pin（未被 11133 钉死、换号预算未用完），再取走它。
func (s *rotateState) takePinUID() string {
	uid := s.pinUID
	s.pinUID = ""
	return uid
}

// takeParamInvalidRetry 取走 11133 偶发重试的一次性同号提示；第二个返回值表示
// 本轮是否被钉死同号（原实现 paramInvalidRetryPinned 的等价物）。
func (s *rotateState) takeParamInvalidRetry() (uid string, pinned bool) {
	if s.paramInvalidRetryUID == "" {
		return "", false
	}
	uid = s.paramInvalidRetryUID
	s.paramInvalidRetryUID = ""
	return uid, true
}

// setAccountBudget 设置本轮先换号的换号预算；<=0 时按 1 处理（与旧实现一致）。
func (s *rotateState) setAccountBudget(n int) {
	if n <= 0 {
		n = 1
	}
	s.accountBudget = n
}

// bumpAccountTry 记一次 account-first 6004 的换号，返回更新后的计数；达到本轮
// 预算时置 accountBudgetSpent，下一轮不再选新号、只走 fallback/429 出口。
func (s *rotateState) bumpAccountTry() int {
	s.accountTries++
	if s.accountTries >= s.accountBudget {
		s.accountBudgetSpent = true
	}
	return s.accountTries
}

// resetAccountTries 换到新模型（或 model_first 链走完回原模型）时清空先换号计数。
func (s *rotateState) resetAccountTries() {
	s.accountTries = 0
	s.accountBudgetSpent = false
}

// bumpUpstreamTry 记一次真实上游调用（chatStreamTry 的计数点）。
func (s *rotateState) bumpUpstreamTry() { s.upstreamTries++ }

// bumpUpstreamTryAsync 记一次异步换段（续写/救援）上游调用：可跨 goroutine 调用。
func (s *rotateState) bumpUpstreamTryAsync() { s.extraUpstreamTries.Add(1) }

// totalUpstreamTries 本请求真实发出的上游调用总数（主协程 + 续写换段）。
func (s *rotateState) totalUpstreamTries() int {
	return s.upstreamTries + int(s.extraUpstreamTries.Load())
}

// hardGateTripped 报告与 for 下标无关的轮转硬闸是否到点：上游尝试总数达到上限，
// 或墙钟预算耗尽。任一成立调用方都应立即 break 走末端错误。
func (s *rotateState) hardGateTripped(now time.Time) bool {
	return s.totalUpstreamTries() >= s.maxUpstreamTries || now.Sub(s.rotateStarted) >= rotateWallBudget
}

// nextBackoff 推进退避阶梯：第 n 次调用使用 rotateBackoff(n)，序号独立于 for 的 i。
// 返回 false 表示 ctx 已取消（客户端断开），调用方应终止轮转。
func (s *rotateState) nextBackoff(ctx context.Context) bool {
	n := s.rotateStep
	s.rotateStep++
	return rotateBackoff(n, ctx)
}

// attemptAction 是轮转循环每一轮结束后的显式动作（报告 §6.2）：替换旧实现里散落
// 的 15 处 `i--` 魔术写法。动作只决定「这一轮是否消耗 MaxRotate 槽位」以及语义
// 归类——真实的账号/模型/退避状态迁移仍由调用点按原顺序完成，行为逐字不变。
type attemptAction int

const (
	// actionConsumeSlot 普通一轮：推进 MaxRotate 槽位（默认，零值）。
	actionConsumeSlot attemptAction = iota
	// actionNextSameAcct 同号重放/抢救重试：不消耗槽位（原 i--）。
	actionNextSameAcct
	// actionNextAcct 换号（account-first 6004 换号预算已记账）：不消耗槽位。
	actionNextAcct
	// actionNextModel 换模型（6004 降级链 / 无号降级 / 链尾回原模型）：不消耗槽位。
	actionNextModel
	// actionWaitAndRetry 等待资源后再试（14003 busy-wait / 在途槽位等待 / 6020 排队）：
	// 不消耗槽位。
	actionWaitAndRetry
	// actionStop 终止轮转（走末端错误）。
	actionStop
)

// consumesSlot 报告该动作是否消耗一个 MaxRotate 槽位（等价于旧 for 的 i++ 是否生效）。
func (a attemptAction) consumesSlot() bool { return a == actionConsumeSlot }

// rotationCursor 是轮转循环的显式槽位游标：
//
//	for ; cur.more(); cur.step() {
//	    cur.action = actionConsumeSlot
//	    ...
//	    cur.action = actionNextModel // 原 i--
//	    continue
//	}
//
// step 在每个 continue/循环尾执行：只有 actionConsumeSlot 推进 slots，其它动作等价
// 于原来的「i-- 后再 i++」= 净不变。循环终止条件仍只看 slots < max（与原
// `i < MaxRotate` 一致），硬闸仍由 rotateState.hardGateTripped 单独裁决。
type rotationCursor struct {
	slots  int
	max    int
	action attemptAction
}

func newRotationCursor(max int) *rotationCursor {
	return &rotationCursor{max: max}
}

func (c *rotationCursor) more() bool { return c.slots < c.max }

func (c *rotationCursor) step() {
	if c.action.consumesSlot() {
		c.slots++
	}
}
