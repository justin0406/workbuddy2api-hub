package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/proxypool"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// execute 是 chatCompletions 的组合方法：入站准备 → 注册请求级清理 defer → 本地闸 →
// 请求级状态/提示词/出站元信息准备 → 轮转循环 → 末端错误透传。
func (r *chatRun) execute() {
	if !r.prepare() {
		return
	}
	defer r.st.done()
	// head_keepalive 已把 200 提交给客户端（注释帧写出）时，末端错误只能在协议内写成
	// error 帧：客户端拿到的是 200，流水行与 reqlog 也必须按 200 + stream_error 记，
	// 否则面板上「客户端成功 / 流水 503」对不上（#P1）。滑窗仍按真实失败码记
	// （healthStatus），别把失败洗成成功。
	defer func() {
		if k, ok := r.w.(*sseCommitWriter); ok && k.Committed() && r.st.status != http.StatusOK {
			r.st.healthStatus = r.st.status
			r.st.status = http.StatusOK
			r.st.outcome = reqlog.OutcomeStreamError
		}
	}()
	if !r.checkGates() {
		return
	}
	// 在途租约：成功选中即占名额；函数出口（含成功 return 与 panic）统一释放。
	// 流式续写层（continueReader）的唯一关闭闸：循环外单 defer + 变量持有。
	// 旧实现把 `defer cont.Close()` 写在 StreamHint **之后**且在 for 循环内：
	// StreamHint panic 时 defer 还没注册 → 上游 body 泄漏；每次轮转还多攒一个
	// defer，上一轮的 cont 要等函数结束才关（上游连接与 fd 白占）。现在 cont 一建
	// 出来就挂到 openCont 上，轮转出口显式 closeStreamCont()，兜底由循环外 defer 负责。
	defer r.closeStreamCont()
	defer func() {
		if r.heldUID != "" {
			r.h.cfg.Pool.Release(r.heldUID)
		}
	}()
	r.setup()
	if r.loop() == flowReturn {
		return
	}
	r.writeTerminalError()
}

// loop 轮转主循环：硬闸 → 待定 model 改写落盘 → 选号 → 本次尝试（成功直接写出或返回
// flowReturn；可重试错误由 attempt 设好 cur.action 返回 flowContinue；终止/耗尽返回
// flowBreak 由调用方走末端错误透传）。
func (r *chatRun) loop() runFlow {
	h := r.h
	rot := r.rot
	// 11115 降额重试只做一次（每请求）：同一份 body 只压一次 max_tokens 才有意义，
	// 压两次等于把输出上限反复砍半，第二次起上游不会再因为额度超限而拒绝。
	r.promptTooLongRetried = false
	// 轮转硬闸（P1）：循环槽位（rotationCursor）在重排/等待轮不推进（attemptAction
	// 非消费动作，等价旧 i--），循环真正的终止条件退化成「账号被试完」，退避也因
	// 槽位不前进而恒回落 500ms。
	// 下面两个闸门与 i 无关，任一到点即 break 走末端错误（状态与判定都在
	// rotateState：upstreamTries / maxUpstreamTries / rotateStarted /
	// hardGateTripped；退避序号 rotateStep 也在那边，独立于 i）：
	//   - upstreamTries：本请求真实发出的上游调用总数（含同号重试/降级链/救援重发）；
	//   - rotateStarted：轮转的墙钟预算（单次上游调用本身仍只受首字节超时约束，不被打断）。
	// 墙钟起点必须在进入循环前、与原实现同一位置记下（前面本地校验的耗时不入预算）。
	r.rot.markStart(time.Now())
	r.cur = newRotationCursor(h.cfg.MaxRotate)
	cur := r.cur
	bareModel := r.bareModel
	for ; cur.more(); cur.step() {
		// 每轮默认动作 = 消耗一个 MaxRotate 槽位；非消耗动作显式覆盖。
		cur.action = actionConsumeSlot
		if rot.hardGateTripped(time.Now()) {
			log.Printf("WARN: [server] rotate hard gate: tries=%d/%d elapsed=%s model=%s -> terminal error",
				rot.upstreamTries, rot.maxUpstreamTries, time.Since(rot.rotateStarted).Round(time.Millisecond), bareModel)
			break
		}
		// 上一轮降级改的是顶层 model：进入本轮先把待定改写落到 body（无待定时零开销），
		// 本轮后续所有读 body 的地方（aftertools / 出站 / 重试体）看到的都是最新模型。
		r.flushBodyModel()
		acct, flow := r.selectAccount()
		if acct == nil {
			if flow == flowReturn {
				return flowReturn
			}
			if flow == flowBreak {
				return flowBreak
			}
			continue
		}
		if flow := r.attempt(acct); flow != flowContinue {
			if flow == flowReturn {
				return flowReturn
			}
			return flowBreak
		}
	}
	return flowBreak
}

// selectAccount 本地闸预算与选号：11133 钉号 → model_first pinUID → 粘性号 → 普通排除法
// 轮换。acct==nil 时在本地处理模型降级链/本地配额 429/on_hit=hold/14003 busy-wait/
// 在途占满 slot-wait 与无号终止。返回 (nil, flowContinue) 表示已设置 cur.action 继续
// 下一轮；(nil, flowReturn) 表示已写出错误响应；选中账号时 flow 恒为 flowContinue。
func (r *chatRun) selectAccount() (*auth.Auth, runFlow) {
	h := r.h
	w := r.w
	st := r.st
	rot := r.rot
	cur := r.cur
	realm := r.realm
	bareModel := r.bareModel
	// 6004 处理顺序锚在原请求模型，不跟着降级后的 curModel 变：链上的目标模型
	// 通常没有自己的顺序配置，跟着 curModel 查会退回默认 account_first，把已经
	// 进入“先换模型”的请求半路改成“先换号”。整轮只认原模型 M 的策略。
	r.limitOrder = ratelimit.OrderAccountFirst
	var quotaExcluded map[string]bool
	// 先换号的换号预算：0 配置语义 = 当前模型可路由账号数，不额外封顶。
	// 未装配限流 tracker 时退回旧的 MaxRotate 预算。预算与计数在 rotateState。
	rot.setAccountBudget(h.cfg.MaxRotate)
	if tr := h.cfg.ModelLimits; tr != nil {
		r.limitOrder = tr.LimitOrder(realm, bareModel)
		quotaExcluded = tr.ExcludedAccounts(realm, r.curModel)
		if n := tr.RoutableAccounts(realm, r.curModel); n > 0 {
			rot.setAccountBudget(n)
		}
	}
	// 选号：粘性号优先（PickByUIDForModel 已校验该模型可用性 + 在途未满），否则普通轮换。
	// 先换号预算用完时 rot.accountBudgetSpent=true：下一轮不再选新号，只走
	// acct==nil 的 fallback/429 出口。这保证「最后一个号 6004」也能进入备用模型，
	// 不会因为 for i < MaxRotate 的条件先退出循环。
	var acct *auth.Auth
	// 11133 偶发重试：钉死同号（不走 sticky / tried 路径）。该号若已不可用
	// （冷却 / 在途占满 / 模型限额）→ PickByUIDForModel 返回 nil，下面照常回落常规选号。
	paramInvalidRetryUID, paramInvalidRetryPinned := rot.takeParamInvalidRetry()
	if paramInvalidRetryPinned {
		acct = h.cfg.Pool.PickByUIDForModel(paramInvalidRetryUID, r.curModel)
		if acct != nil && realm != "" && acct.Realm() != realm {
			acct = nil
		}
	}
	// model_first 降级后必须回到同一个号（同账号换模型）：pinUID 是一次性提示，
	// 选不到（新模型上冷却/占满/域不符）才回落到粘性/普通轮换。
	if !paramInvalidRetryPinned && !rot.accountBudgetSpent && rot.pinUID != "" {
		pin := rot.takePinUID()
		// 本地配额是选号前判据，pin 也不能绕过：号在目标模型上已到线时，
		// 回到它身上只会立刻撞 429（还会把降级链误当成走通）。
		if !quotaExcluded[pin] && !rot.isTried(pin, r.curModel) {
			if acct = h.cfg.Pool.PickByUIDForModel(pin, r.curModel); acct != nil && realm != "" && acct.Realm() != realm {
				acct = nil
			}
		}
	}
	if !paramInvalidRetryPinned && !rot.accountBudgetSpent && acct == nil && r.stickyUID != "" {
		// 本地配额是选号前判据：粘性号到线也必须让路，不能因为「粘性」绕过。
		// ★这里用 Unbind 而不是 Demote：配额是按天（到 reset 才恢复）的结构性
		// 不可用，到 reset 时前缀缓存早已过期，「保留暖号」收益接近零，却会长期
		// 占掉 HistoryDepth 的一个槽位。Demote 只留给 429 软冷却 / 在途占满 /
		// 6004 模型限额这类短时状态。
		if quotaExcluded[r.stickyUID] {
			r.unbindSticky()
		} else {
			acct = h.cfg.Pool.PickByUIDForModel(r.stickyUID, r.curModel)
		}
		if !rot.accountBudgetSpent && (acct == nil || (realm != "" && acct.Realm() != realm)) {
			// 粘性号在当前模型不可用（冷却/占满/该模型被 6004 限额）或 realm 不符 → 解绑，
			// 本次回落普通轮换。
			r.demoteSticky()
			acct = nil
		}
	}
	if acct == nil && !rot.accountBudgetSpent {
		// 模型感知 + realm 感知选号：模型非空时启用 6004 模型级冷却豁免
		// （healthyForModel），realm 谓词过滤跨域账号。
		//
		// 本地配额到线的账号在**选号前**排除：不先选中再 429，因此不消耗
		// MaxRotate/换号预算；全满时 pick 返回 nil，走 fallback/429。
		pickSkip := rot.triedFor(r.curModel)
		if len(quotaExcluded) > 0 {
			pickSkip = make(map[string]bool, len(pickSkip)+len(quotaExcluded))
			for uid := range rot.triedFor(r.curModel) {
				pickSkip[uid] = true
			}
			for uid := range quotaExcluded {
				pickSkip[uid] = true
			}
		}
		acct = h.cfg.Pool.PickExcludingForRealm(pickSkip, r.curModel, realm)
	}
	if acct != nil {
		// 去重表跟着当前账号走：A 试过的降级目标不能挡住 B；同一账号内
		// A→B→A 仍会被这张表拦住。
		rot.setActiveAccount(acct.UID)
	}
	if acct == nil {
		// ⭐ 模型降级兜底（20261021 补的真实缺口）：全池该模型都处于 6004 冷却时，
		// PickExcludingForRealm 直接返回 nil —— 若只在上游返回 6004 后降级，这里会
		// **先报 503、根本走不到降级**，恰好在最需要降级的场景（全池被限流）失效。
		// 故在「选不到号」时也尝试换模型：锁定等值模型后重新进入下一轮选号。
		// v4.1→v4 特殊对走 tryPoolQuotaFallback：只有全池都进入 6004 冷却才允许
		// 改道付费模型；未全冷却时 poolQuotaPair 直接拦下，继续走换号/429 出口。
		if to := r.fallbackTo(); r.tryPoolQuotaFallback(to) {
			cur.action = actionNextModel
			return nil, flowContinue
		} else if to != "" && !r.poolQuotaPair(to) {
			log.Printf("model fallback: %s -> %s (no account for model, 6004 blocked)", r.curModel, to)
			if r.applyFallback(to) {
				st.modelEff = to
				r.resolveSticky()
				// 新模型有自己的一张 tried 表；原模型上试过的账号不会带过去。
				rot.resetAccountTries()
				cur.action = actionNextModel // fallback 不消耗 MaxRotate：下一轮要能真正选到新模型
				return nil, flowContinue
			}
		}
		// “先换模型”走到链尾仍选不到号：回到原请求模型 M，换下一个账号继续。
		// 不能在这里直接按链尾模型的本地配额报 429 —— A 在 M 上 6004 只说明
		// A 的 M 额度满了，B 的 M 额度大概率还在，停在低配模型上会白浪费 B 的
		// 主力模型额度。M 的 tried 表保留，链尾模型上试过的号不会污染 M。
		if r.limitOrder == ratelimit.OrderModelFirst && r.curModel != bareModel {
			if r.setOutboundModel(bareModel) {
				log.Printf("model-first chain exhausted: %s -> %s, continue account rotation", r.curModel, bareModel)
				st.modelEff = bareModel
				// M 自己的 tried 表仍保留：M 上已 6004 的号不会重试；
				// 链尾模型上试过的号也不会污染 M。
				rot.resetAccountTries()
				cur.action = actionNextModel // fallback 不消耗 MaxRotate：下一轮要能真正选到新模型
				return nil, flowContinue
			}
		}
		// 本地 token 配额全满且没有备用链：429，不落到下面的 503
		// no_healthy_account（那是「账号不可用」，客户端会按服务端故障重试）。
		if tr := h.cfg.ModelLimits; tr != nil && tr.LocalQuotaExhausted(realm, r.curModel) {
			row, _ := tr.RowOf(realm, r.curModel)
			resetAt, _ := time.Parse(time.RFC3339, row.QuotaResetAt)
			tr.RecordLimitEvent(ratelimit.LimitEvent{
				At: time.Now(), Realm: realm, Model: r.curModel, Source: ratelimit.LimitSourceLocalQuota,
				Scope:  ratelimit.LimitEventScopePool,
				Tokens: row.Pool.UsedTokens, Credits: row.Pool.UsedCredits,
				Requests: row.Usage.Requests, ResetAt: resetAt,
				Reason: "all accounts reached the local token quota",
			})
			if row.RetryAfterSec > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(row.RetryAfterSec))
			}
			msg := fmt.Sprintf("all accounts reached the local token quota for model %s on realm %s", r.curModel, realm)
			writeOpenAIErrorHint(w, http.StatusTooManyRequests, "local_quota_exhausted", msg,
				"this is a local quota policy, not an upstream failure: retry after the window rolls over, raise the quota, or configure a fallback chain")
			st.status = http.StatusTooManyRequests
			st.outcome = reqlog.OutcomeHTTPError
			return nil, flowReturn
		}
		// on_hit=hold 表示“没有备用模型，全满直接 429”。上面的 token 本地配额只覆盖
		// 一种全满；全部账号被 6004/其他上游限流挡住时也要给 429，而不是 503。
		if tr := h.cfg.ModelLimits; tr != nil {
			if row, ok := tr.RowOf(realm, r.curModel); ok && row.OnHit == ratelimit.OnHitHold {
				blk := h.cfg.Pool.ModelBlockedForRealm(r.curModel, realm)
				if row.LimitState == "locked" || blk.Blocked {
					retry := row.RetryAfterSec
					if retry <= 0 && !blk.Until.IsZero() {
						if sec := int(time.Until(blk.Until).Seconds()); sec > 0 {
							retry = sec
						}
					}
					if retry > 0 {
						w.Header().Set("Retry-After", strconv.Itoa(retry))
					}
					msg := fmt.Sprintf("all accounts are unavailable for model %s on realm %s", r.curModel, realm)
					writeOpenAIErrorHint(w, http.StatusTooManyRequests, "all_accounts_unavailable", msg,
						"all accounts are locally exhausted or cooling down; retry after the earliest recovery, raise quotas, or choose a fallback model")
					st.status = http.StatusTooManyRequests
					st.outcome = reqlog.OutcomeHTTPError
					return nil, flowReturn
				}
			}
		}
		// issue #46：全池该模型只是被 14003「模型繁忙」的短冷却挡住时，先等它的
		// 最早解封（上限 busyWaitCap）再试，而不是把几秒的抖动直接变成客户端
		// 可见的断流。实测上游繁忙是间歇的（同一分钟内既有 14003 也有成功），
		// 而三个号的冷却叠在一起会把间歇放大成整段黑障。
		// 只等一次、不占在途名额；超过上限（冷却已被连续命中拉长）仍按 503 报。
		if !r.busyWaited {
			if blk := h.cfg.Pool.ModelBlockedForRealm(r.curModel, realm); blk.Blocked {
				if d := busyWaitFor(blk, time.Now(), busyWaitCap); d > 0 {
					w := waitPast(d)
					log.Printf("busy-wait: model=%s realm=%q %d account(s) busy, waiting %s then retry once (issue #46)", bareModel, realm, blk.Count, w.Round(time.Millisecond))
					if !sleepCtx(r.req.Context(), w) {
						return nil, flowBreak // 客户端已断连：不必再等
					}
					r.busyWaited = true
					r.modelBlock = blk
					cur.action = actionWaitAndRetry // 等待不算一次换号：槽位留给真正的尝试
					return nil, flowContinue
				}
			}
		}
		// issue #117：全池该模型没号，但原因不是冷却而是**在途占满**时，等一个
		// 名额再试一次。此前直接 503「all accounts are temporarily unavailable」，
		// 而真实情况是并发把剩下的号打满了 max_in_flight：两号池里一号撞 6004 锁
		// 模型后只剩 3 个名额，第 4 个并发请求必然 503，其实几十毫秒后就有名额。
		// 只等一次、不占在途名额；上限 busyWaitCap（与 14003 同一预算）。
		// 放在 14003 busy-wait 之后：那是有解封时刻的确定性等待，优先级更高。
		if !r.slotWaited && h.cfg.Pool.SlotWaitForRealm(r.curModel, realm) {
			r.slotWaited = true
			log.Printf("slot-wait: model=%s realm=%q all healthy accounts at in-flight cap, waiting up to %s then retry once (issue #117)",
				bareModel, realm, busyWaitCap)
			if !waitForSlot(r.req.Context(), h.cfg.Pool, r.curModel, realm) {
				return nil, flowBreak // 客户端已断连：不必再等
			}
			cur.action = actionWaitAndRetry // 等待不算一次换号：槽位留给真正的尝试
			return nil, flowContinue
		}
		st.status = http.StatusServiceUnavailable
		// 记下"是不是模型级阻塞"。选号返回 nil 有两种完全不同的成因：
		//   (a) 池子真的没有可用号（账号级冷却/在途占满/积分保底）；
		//   (b) 号都在，但每个号都对这个模型处于模型级冷却（11102/11158/6004）。
		// 两者此前都报 no_healthy_account，导致「模型不可用」被读成「号全挂了」。
		// 在这里取一次快照，供下方错误构造区分；按 realm 统计，否则另一域的
		// 健康号会把「本域全被模型级冷却挡住」掩盖成还有号可服务。
		r.modelBlock = h.cfg.Pool.ModelBlockedForRealm(r.curModel, realm)
		r.noPick = h.cfg.Pool.NoPickForRealm(r.curModel, realm, rot.triedFor(r.curModel))
		r.noPickFailed = true
		return nil, flowBreak
	}
	return acct, flowContinue

}

// attempt 对已选中的账号执行一次尝试：占名额/预扣 TPM → 临期 refresh → 出站调用
// （advisory 11-128 同号重发、11115 降额重试）→ 传输层错误换号退避 → HTTP≥400 /
// 200 流式与伪流式/非流式成功分支。
func (r *chatRun) attempt(acct *auth.Auth) runFlow {
	h, w := r.h, r.w
	st := r.st
	rot := r.rot
	bareModel := r.bareModel
	clientIP := r.clientIP
	peek := r.peek
	st.uid = acct.UID
	// 同步昵称：请求流水行只写 uid8 时无法直观看是哪一号，昵称随本次选号带入日志行。
	st.nick = acct.Nickname
	st.realm = acct.Realm()
	rot.markTried(acct.UID, r.curModel)

	// 占用在途名额：Pick 已跳过满额账号，此处 CAS 兜底并发抢名额的竞态。
	// 预扣 TPM：按 body 字节粗估 prompt token（字节/4），让在途请求也占额度；
	// 响应后 pool.noteTPM 用上游真实 usage 校正（多退少补）。上限关闭时零开销。
	if !h.cfg.Pool.AcquireWithEstimate(acct.UID, estimatePromptTokens(r.body)) {
		// 若被抢的正是粘性号，立即解绑并回落普通轮换，避免下一轮仍撞同一个
		// 满载粘性号再浪费一次 PickByUID 往返（语义与 fail()/PickByUID-nil 的解绑一致）。
		if r.stickyUID != "" && acct.UID == r.stickyUID {
			r.demoteSticky()
		}
		if !rot.nextBackoff(r.req.Context()) {
			// 客户端已断连：换号重试无意义，终止轮转走末端错误透传。
			return flowBreak
		}
		return flowContinue // 最后一个名额被并发抢走 → 换号
	}
	r.heldUID = acct.UID

	// 12153 短窗多号止损熔断门（session_dead_gate.go）：同域刚连续多个号被吊销时，
	// 拿到号也不发请求（换号只会把剩余健康号逐个送去撞同一堵墙）。释放租约后快速失败。
	if until, paused := h.sessionDead.paused(acct.Realm()); paused {
		r.fail(acct.UID)
		st.status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", strconv.Itoa(sessionDeadRetryAfter(until)))
		r.lastErr = fmt.Errorf("%w (realm=%s until=%s)", errSessionDeadCircuit, acct.Realm(), until.Format(time.RFC3339))
		log.Printf("WARN: [server] 12153 circuit open realm=%q until=%s, fail fast", acct.Realm(), until.Format(time.RFC3339))
		return flowBreak
	}

	// token 临近过期 → 先 refresh（失败冷却换号）
	if acct.NeedsRefresh(h.cfg.RefreshSkew) {
		if err := h.cfg.Upstream.RefreshTokenIfNeeded(acct, h.cfg.RefreshSkew); err != nil {
			var ue *upstream.Error
			// refresh token 失效 ≠ 账号不可用：AT 尚未过期时本请求仍会成功
			// （issue #83 生产实测：refresh 恒 12153 的号 chat 仍 200）。
			// 这种号不罚、也不换号——直接拿现有 AT 发这一次请求。
			// SessionDeadFails>0 例外：chat 侧已真打过 401，JWT 的 exp 不代表可用
			// （#296 实测被提前 15 天拉黑），继续宣称「仍有效」只会让面板撒谎。
			usable := upstream.SessionDeadButUsable(acct)
			if st, ok := h.cfg.Pool.Status(acct.UID); ok && st.SessionDeadFails > 0 {
				usable = false
			}
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead && usable {
				kind := upstream.RefreshDeadKind(ue)
				h.cfg.Pool.MarkRenewDead(acct.UID, kind)
				log.Printf("INFO: [server] 账号 %s refresh token 已失效（%s）但 access token 仍有效，用现有 token 继续",
					logfmt.Label(acct.UID, acct.Nickname), kind)
			} else {
				r.lastErr = err
				if proxypool.IsError(err) {
					return flowBreak
				}
				if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
					wasDisabled := h.accountDisabled(acct.UID)
					if upstream.IsExplicitRevokeKind(upstream.RefreshDeadKind(ue)) {
						h.cfg.Pool.Disable(acct.UID, "refresh session dead ("+upstream.RefreshDeadKind(ue)+")")
					} else {
						// 非明确吊销的裸 12153 不做一击禁用，累计阈值并交由后续退避收敛。
						h.cfg.Pool.NoteSessionDeadWith(acct.UID, "refresh 12153 非明确吊销（阈值计次）")
					}
					if active, until := h.sessionDead.note(acct.Realm(), acct.UID, wasDisabled); active {
						r.fail(acct.UID)
						st.status = http.StatusServiceUnavailable
						w.Header().Set("Retry-After", strconv.Itoa(sessionDeadRetryAfter(until)))
						r.lastErr = fmt.Errorf("%w (realm=%s until=%s)", errSessionDeadCircuit, acct.Realm(), until.Format(time.RFC3339))
						return flowBreak
					}
				} else {
					h.cfg.Pool.NoteError(acct.UID)
				}
				r.fail(acct.UID)
				if !rot.nextBackoff(r.req.Context()) {
					return flowBreak // ctx 取消：终止轮转（refresh 失败换号退避）
				}
				return flowContinue
			}
		} else if err := acct.SaveAtomicRetry(); err != nil {
			// 刷新成功但落盘失败：下次启动会用旧 token，必须暴露
			log.Printf("ERR: [server] chat refresh acct=%s: save auth failed: %v", logfmt.Label(acct.UID, acct.Nickname), err)
		}
	}

	// 按模型的首字节策略（upstream.model_header_timeout_seconds）需要当前模型名。
	// 每轮都要刷：6004 降级 / 本地限流降级会换模型，超时表得跟着实际出站的模型走。
	r.chatMeta.Model = r.curModel

	// 客户端 IP 按请求传递（PassthroughIP 开启时注入；消除共享字段竞态）。
	r.attemptStarted = time.Now()
	r.hopTiming = upstream.ChatTiming{}
	// 11153 记忆：该模型拒过「工具结果后直接跟 user」的历史 → 出站前先补空
	// assistant（aftertools.go），不必每条都先吃一次 400 再重试。
	r.body = r.setBody(upstream.ReplyAfterToolsIfKnown(bareModel, r.body))
	rc, status, respBody, terr := r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &r.hopTiming)
	// 11-128 / 11128「请求被拦截，请重新发送」：上游渠道校验的**建议重发**暂停，
	// 不是对报文本身的判决。同一账号、同一 body 重发最多 advisoryResendMax 次
	// （400ms、800ms 退避）；其它 4xx 一次都不重试。
	//
	// 为什么必须在这里（而不是靠上面的轮转）：11-128 是渠道级信号，换号只会让下一个
	// 健康号撞同一堵墙。此前它落 ErrAccountFault → CooldownSoftRate 600s，等于把健康
	// 号踢出池子却没真正重试过一次。为什么用同账号：上游判定不在账号，同号重发才能
	// 保住前缀缓存（同号 97–99% vs 换号 0–12%）。
	resendAborted := false
	for resend := 0; resend < advisoryResendMax && isAdvisoryResponse(status, respBody); resend++ {
		// 每次被拦都是一次真实上游尝试：st.attempts / 用量视图里的重试放大要可见。
		r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
		delay := advisoryResendBase * time.Duration(resend+1)
		log.Printf("WARN: [server] chat acct=%s model=%s: upstream advisory block (11-128), resend %d/%d in %s",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, resend+1, advisoryResendMax, delay)
		if !sleepCtx(r.req.Context(), delay) {
			resendAborted = true // 客户端已断连：别再拿这份 11-128 去罚号
			break
		}
		r.attemptStarted = time.Now()
		rc, status, respBody, terr = r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &r.hopTiming)
	}
	// 坏图块自动剥离（unsupported_image_format）：客户端偶发把无法解码的图片
	// 序列化成 1x1 占位 PNG 随历史发来，上游 400 并在错误体给出
	// messages[i].content[j]。删掉该图片块后同号同会话重试：不罚号、不轮转、
	// 不占 MaxRotate 槽位，其余消息与图片完整保留。仍失败才走原有 400 透传。
	for r.badImageRetries < badImageRetryMax && status == http.StatusBadRequest &&
		upstream.IsBadImageFormat(string(respBody)) {
		fixed, ok := upstream.StripBadImagePart(r.body, string(respBody))
		if !ok {
			break
		}
		if rc != nil {
			rc.Close()
			rc = nil
		}
		r.badImageRetries++
		r.body = r.setBody(fixed)
		r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
		log.Printf("WARN: [server] chat acct=%s model=%s: upstream bad image (unsupported_image_format), strip #%d and resend same account",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, r.badImageRetries)
		if !sleepCtx(r.req.Context(), badImageRetryWait) {
			resendAborted = true
			break
		}
		r.attemptStarted = time.Now()
		rc, status, respBody, terr = r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &r.hopTiming)
	}
	st.prep, st.do = r.hopTiming.Prep, r.hopTiming.Do
	st.effort = r.hopTiming.Effort
	st.effortReq = r.hopTiming.RequestedEffort
	// 分类信封一次成型：upstream 已在错误路径返回 *upstream.Error（Kind +
	// Retry-After 头解析）。传输层错误（非 *Error）走抖动换号分支；防御分支
	// （terr 为 nil 但 status>=400，如 ErrNone 兜底）回落本地 Classify，双保险。
	var uerr *upstream.Error
	if errors.As(terr, &uerr) {
		status = uerr.Status
	}
	// 11115「prompt is too long」降额重试：同一账号、同一 body，只压 max_tokens。
	// 上游判的是 prompt + 输出预留之和超窗；多数客户端不发 max_tokens，我们按目录
	// 补的那个大额度往往才是超限主因（见 prompttoolong.go）。
	if uerr != nil && uerr.Kind == upstream.ErrPromptTooLong && !r.promptTooLongRetried {
		if nb, ok := shrinkMaxTokensForRetry(r.body, promptTooLongRetryMaxTokens); ok {
			r.promptTooLongRetried = true
			// 这是一次真实上游尝试：用量视图里的重试放大要看得见。
			r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
			log.Printf("WARN: [server] chat acct=%s model=%s: 11115 prompt too long, retry once with max_tokens=%d",
				logfmt.Label(acct.UID, acct.Nickname), bareModel, promptTooLongRetryMaxTokens)
			r.body = r.setBody(nb)
			r.attemptStarted = time.Now()
			rc, status, respBody, terr = r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &r.hopTiming)
			st.prep, st.do = r.hopTiming.Prep, r.hopTiming.Do
			st.effort, st.effortReq = r.hopTiming.Effort, r.hopTiming.RequestedEffort
			uerr = nil
			if errors.As(terr, &uerr) {
				status = uerr.Status
			}
		}
	}
	if resendAborted {
		// 客户端在重发退避里断连：不是这个号的错，保绑定、不罚号。
		st.outcome = reqlog.OutcomeInterrupted
		r.failKeepBinding(acct.UID)
		return flowBreak
	}
	if uerr == nil && terr != nil {
		// 网络层抖动：只换号，不喂熔断计数（传输层错误对连续失败连坐熔断过于严苛）。
		// 连败兜底（issue #114）：喂连败计数——连不上上游是「不知道原因的失败」，
		// 连败 N 次临时出池，单次/偶发不罚（NoteFailures 内部达阈才动作）。
		// 上游 client 已打 transport error 日志。
		r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
		st.status = http.StatusServiceUnavailable
		r.lastErr = terr
		if proxypool.IsError(terr) {
			return flowBreak
		}
		// 客户端已断连（人走了）例外：传输错误是断连的**结果**，不是这个号的
		// 错——喂连败会把每次断连都记到当时被选中的号上，几次之后整池逐个被
		// 降权、且边降边被后续重试刷新，表现为「账号永远解不了封」；换号也只是
		// 白打上游。真传输抖动（ctx 未取消）照旧计罚。
		if r.req.Context().Err() != nil {
			st.outcome = reqlog.OutcomeInterrupted
			r.fail(acct.UID)
			return flowBreak
		}
		// 出口级归因（egress.go）：走到这里的传输层失败**只可能**是直连路径
		// （经代理的失败是 proxypool.Error，上面已终止轮转），而直连出口由本域
		// 全部账号共用。拨号/TLS 失败发生在上游看到这个号之前，不携带「这个号
		// 坏了」的任何证据；记到账号头上时，一次链路抖动会顺着轮转逐个给被选中
		// 的号记连败——hub 现场实测 4 小时 196 次 URLError 陆续降权 13 个号，
		// 而链路只断了几秒。改记出口，退避降到秒级。
		streak := h.cfg.Pool.NoteEgressFailure(egressKey(acct), time.Now())
		r.fail(acct.UID)
		if streak >= egressGiveUpStreak {
			// 链路连续失败：换号只是把同样的等待与失败重复一遍（换不到别的
			// 链路），快速失败让客户端按自己的节奏重试。
			return flowBreak
		}
		if !sleepCtx(r.req.Context(), egressBackoff(streak, egressBackoffBase)) {
			return flowBreak // ctx 取消：终止轮转（传输层错误换路退避）
		}
		return flowContinue
	}
	if status >= 400 {
		return r.handleHTTPError(acct, status, respBody, uerr)
	}
	// 成功才带头。uid 是十六进制，昵称可能非 ASCII，不入头。
	w.Header().Set("X-Wb-Account", acct.UID)
	// 任意同域账号请求成功即提前解除 12153 止损熔断并清空窗口计数。
	h.sessionDead.clear(acct.Realm(), logfmt.Label(acct.UID, acct.Nickname))
	if !peek.Stream {
		r.noteSuccess(acct)
	}
	if peek.Stream && !h.cfg.PseudoStream {
		return r.handleStreamSuccess(acct, rc)
	}
	return r.handleSyncSuccess(acct, rc)
}
