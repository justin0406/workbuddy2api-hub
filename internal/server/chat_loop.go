package server

import (
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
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
	cur := r.cur
	realm := r.realm
	bareModel := r.bareModel
	clientIP := r.clientIP
	reqHasImage := r.reqHasImage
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
					h.cfg.Pool.Disable(acct.UID, "refresh session dead")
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
		r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
		st.status = status
		var kind upstream.ErrKind
		if uerr != nil {
			kind = uerr.Kind
		} else {
			kind = upstream.Classify(status, string(respBody))
			uerr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody)}
		}
		// 11-128 / 11128「请求被拦截，请重新发送」：上面的重发预算已用完仍是拦截。
		// 它是渠道级反滥用暂停，不是账号故障——不冷却、不换号、不喂连败，直接把上游
		// 原文回 400（客户端能看到「请重新发送」并自行决定是否重试该轮）。与 11115 /
		// 11148 / 11101 同一哲学：同一 body 换任何账号都是同一堵墙。
		if status == http.StatusBadRequest && upstream.IsAdvisoryBlock(string(respBody)) {
			r.failKeepBinding(acct.UID)
			msg := string(respBody)
			if strings.TrimSpace(msg) == "" {
				msg = "upstream blocked the request (channel verification, 11-128)"
			}
			writeOpenAIErrorHint(w, http.StatusBadRequest, "channel_verification_blocked", msg,
				h.hintOf(upstream.ErrAccountFault, string(respBody), bareModel, reqHasImage, uerr))
			st.status = http.StatusBadRequest
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
		// 11153「the conversation must end with a user message」：个别模型拒绝
		// 「工具结果后直接跟用户消息」的历史。请求形态问题、与账号无关（换号必然
		// 再撞）：在工具结果与尾部 user 之间补一条空 assistant 后重试一次，不罚号、
		// 不占轮转预算；后续同模型请求由上面的记忆直修，不再先吃一次 400。
		if !r.afterToolsApplied && upstream.IsAfterToolsRefused(string(respBody)) {
			if fixed, ok := upstream.ReplyAfterTools(r.body); ok {
				r.body = r.setBody(fixed)
				r.afterToolsApplied = true
				upstream.RememberAfterTools(bareModel)
				rot.untry(acct.UID, r.curModel)
				r.failKeepBinding(acct.UID)
				log.Printf("WARN: [server] 11153 acct=%s model=%s: inserted empty assistant between tool result and user message, retry once",
					logfmt.Label(acct.UID, acct.Nickname), bareModel)
				cur.action = actionNextSameAcct
				return flowContinue
			}
		}
		// ⭐ 模型降级（pool.model_fallback）：**仅 6004 模型级限流**触发。
		//
		// 语义：等价模型（如 deepseek-v4.1-flash → deepseek-v4-flash）是同一底层
		// 能力，只是计价不同；贵/便宜的那个被限流时改用另一个继续服务，而不是让
		// 客户端等冷却结束。**同账号**换模型（不换号）——换模型比换号代价小。
		//
		// ⚠️ 为什么只认 6004：11102（该后端无此模型）换模型也救不了（等价模型可能
		// 同样没有）；11101/普通 429/5xx 是账号级或瞬时问题，换模型无意义。
		//
		// ⚠️ 冷却必须记在**本轮实际出站的模型**（curModel）名下——见下方
		// applyErrorPolicy 调用处。它才是刚被 6004 拒掉的那个模型；记成 bareModel 会
		// 在多级降级里把「已经放弃的模型」反复记一遍，而真正撞墙的等价模型仍被当成
		// 健康：下一条同类请求会在同一个模型上再撞一次，限流页的推算式额度也会把
		// 已用错记到别的模型上。反过来也不必担心冷却了「还没试过的降级目标」——
		// applyErrorPolicy 只在收到错误之后才调用。
		if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(string(respBody)) {
			// 先按本轮模型罚账号/记冷却。两种策略都要做：A 在 M 上 6004，
			// 至少 M 对 A 进入冷却；后续无论换号还是换模型都不能再选回 A@M。
			h.applyErrorPolicy(acct.UID, kind, string(respBody), r.curModel, uerr)
			// 真实限流事件（issue #339）：这条 6004 分支会 settle 后直接 continue，
			// 落不到下面 ErrSoftRate 的统一点，所以事件在这里记。重置时刻的回写
			// 仍交给 settleModelRateLimit（两条信封共用的口径），不重复记。
			resetAt, _ := upstream.ParseRateReset(string(respBody))
			if resetAt.IsZero() && uerr != nil && uerr.RetryAfter > 0 {
				resetAt = time.Now().Add(uerr.RetryAfter)
			}
			h.recordUpstreamLimitEvent(realm, acct.UID, r.curModel, ratelimit.LimitSourceUpstream6004, 6004, string(respBody), resetAt)
			r.lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
			// 路由决策交给与首帧否决共用的 settleModelRateLimit：先换号/先换模型、
			// v4.1→v4 全池改道、重置时刻回写本地账本，两份信封同一套口径。
			cur.action = r.settleModelRateLimit(acct, string(respBody), uerr.RetryAfter, r.limitOrder)
			return flowContinue
		}
		// 内容拦截误报（passthrough/append 模式）：走抢救阶梯。抢救有自己的 3 次预算，
		// 不占 MaxRotate 名额（actionNextSameAcct 退掉本轮槽位），所以外层总调用上限是 MaxRotate+3。
		// 每一层都只在本来就会失败的请求上多花一次上游调用，正常流量零影响。
		// 内容问题非账号问题：applyErrorPolicy 不罚账号（见 ErrContentBlocked 分支）。
		if kind == upstream.ErrContentBlocked && r.rescueBlocked() {
			rot.untry(acct.UID, r.curModel)
			r.releaseHeld()
			cur.action = actionNextSameAcct
			return flowContinue
		}
		if kind == upstream.ErrContentBlocked {
			// 内容命中网关内容防火墙：立即回客户端，**不轮转**——换任何账号都会撞同一
			// 审核，轮转纯属浪费时间。不罚账号（ErrContentBlocked 分支无冷却/熔断/NoteError）。
			// error-passthrough：message 装上游 body 原文（code/msg/requestId 原样），
			// 不再改写成网关固定文案——客户端必须看到真实错误才能排查。
			h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
			r.failKeepBinding(acct.UID)
			msg := string(respBody)
			if strings.TrimSpace(msg) == "" {
				// 空 body 兜底：无上游原文可透传，保留可读分类文案（不编造原文）。
				msg = "content blocked by upstream content firewall"
			}
			writeOpenAIErrorHint(w, http.StatusBadRequest, "content_blocked", msg,
				h.hintOf(upstream.ErrContentBlocked, string(respBody), bareModel, reqHasImage, uerr))
			st.status = http.StatusBadRequest
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
		// 11115「prompt is too long」：立即透传上游原文回客户端，**不罚号不轮转**
		// ——上下文超限是请求的问题（同一 body 换任何号都超限，白扔健康号配额；
		// 与 WAF IP fail-fast 同哲学：确定与账号无关的错误直接终止轮转）。
		// applyErrorPolicy ErrPromptTooLong 分支零动作，fail 只释放租约。
		// message 装上游 body 原文（含真实 token 数与上限值——上游原文是最有价值
		// 的错误信息，客户端必须看到，禁止固定词覆盖）。
		if kind == upstream.ErrPromptTooLong {
			h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
			r.failKeepBinding(acct.UID)
			writeOpenAIErrorHint(w, http.StatusBadRequest, "prompt_too_long", promptTooLongMessage(string(respBody)),
				h.hintOf(upstream.ErrPromptTooLong, string(respBody), bareModel, reqHasImage, uerr))
			st.status = http.StatusBadRequest
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
		// 图片格式/数据无效：立即透传上游原文回客户端，不罚号不轮转。
		// 同一 body 换账号仍是同样的解析结果，轮转只会放大无效请求。
		if kind == upstream.ErrImageInvalid {
			h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
			r.failKeepBinding(acct.UID)
			msg := string(respBody)
			if strings.TrimSpace(msg) == "" {
				msg = "image request was rejected by upstream"
			}
			writeOpenAIErrorHint(w, http.StatusBadRequest, "image_invalid", msg,
				h.hintOf(upstream.ErrImageInvalid, string(respBody), bareModel, reqHasImage, uerr))
			st.status = http.StatusBadRequest
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
		// 6020「queue.waiting.title」/6021「queue.full.title」渠道级排队/容量满载：
		// **不罚号**（保留 1e70717/b0797d7 的核心修正——上游容量信号与账号无关，
		// 按 ErrSoftRate 罚号会与全冷却兜底互相喂成整池停摆，2026-10-15 实案），
		// 但恢复**请求内轮转**，终态映射见末端 ErrUpstreamBusy 分支（429 + Retry-After）。
		//
		// 为什么轮转回来了：排队可用性是**间歇的**——2026-10-28 生产实案（多号池，
		// kimi-k3.1-pro）同一分钟内既有 6021 也有成功（16:38 两号连续 6021 后 33s
		// 内同模型即恢复），一次性 fail-fast 把几秒的抖动直接交给客户端。队列按
		// client_user_type 全局共享（实测 position 2502→2648，9s 涨 146），换号
		// 通常只是多一次撞墙、无法绕过排队本身——所以这里轮转的价值不在「绕过」，
		// 而在间歇空窗不再逐请求致命；代价是 MaxRotate 次上游调用，客户端按
		// Retry-After 重试的节奏下有界。
		//
		// 为什么终态回 429 而不是 503：上游对这两个形态本身回的就是 429（6020 还
		// 带 data.retry_after=40），网关改写成 503 等于把「稍后再试」翻译成「服务
		// 不可用」——WorkBuddy CLI 对 429 按 Retry-After 自动重试（官方排队语义），
		// 对 503 直接中断任务（2026-10-28 实案：任务在两次 503 后死亡）。透传上游
		// 原状态，让下游用自己的重试策略消化排队。
		if kind == upstream.ErrUpstreamBusy {
			h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
			// 只释放租约，**不解绑会话粘性**：这是上游容量信号（账号无过错），换号会
			// 丢掉账号级前缀缓存（issue #188：同号命中 97–99%、换号 0–12%）。保留绑定 →
			// 客户端按 Retry-After 重试时仍回同一个号，缓存不重建；真换了号成功，
			// 下方成功分支会用 Bind 覆盖旧绑定，粘性照样跟随。
			r.releaseHeld()
			r.lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
			// 6020 带 data.retry_after（实测 40s、position 2502）时不再换号：上游已给出
			// 「N 秒后重试」的通道级口径，在这几毫秒内换号必然撞同一堵墙，只是把同一份
			// 排队请求多发几次（issue #125；embeddings 链路早已同口径 fail-fast）。
			// 6021（队列满、无 retry_after）保留轮转：那是间歇空窗，换号有机会碰上。
			if uerr.RetryAfter > 0 {
				// 排队本身是时间问题，不是账号问题：上游明说「N 秒后再来」。此前直接把
				// 排队甩给客户端，等于让用户立刻看到失败——ZCode 这类客户端只按 HTTP
				// 状态码/业务码判 retryable，不认识网关自造的 upstream_busy，整轮对话
				// 当场死掉。这里按上游口径先等一轮再试一次：只等一次、不换号、不罚号。
				// 等待期间不补注释帧：重试的状态还不知道，提前提交 200 会让再次排队时的
				// 429 + Retry-After 变成「200 + error 帧」（首帧心跳只在上游回 200 之后起，
				// 见 upstream/headkeepalive.go）。代价是这段等待对客户端是静默的。
				// 等到还是排队就走末端 429 + Retry-After，交给客户端自己的退避策略。
				if h.cfg.BusyRetry && !r.queueWaited && h.cfg.BusyWaitMax > 0 {
					d := uerr.RetryAfter
					if d > h.cfg.BusyWaitMax {
						d = h.cfg.BusyWaitMax
					}
					log.Printf("queue-wait: model=%s realm=%q upstream 6020 queued (retry_after=%s), waiting %s then retry once",
						bareModel, realm, uerr.RetryAfter.Round(time.Millisecond), d.Round(time.Millisecond))
					if !sleepCtx(r.req.Context(), d) {
						return flowBreak // 客户端已断连：不必再等
					}
					r.queueWaited = true
					rot.untry(acct.UID, r.curModel) // 排队不是账号过错：等完允许再试同一个号
					cur.action = actionWaitAndRetry // 等待不算一次换号：槽位留给真正的尝试
					return flowContinue
				}
				return flowBreak
			}
			if !rot.nextBackoff(r.req.Context()) {
				return flowBreak // ctx 取消：终止轮转（排队满载换号退避）
			}
			return flowContinue
		}
		// 11148「tool calls and tool results do not match」：请求内容级配对断裂。
		// 上游明示「直接重试无效，请新建任务」——同一 body 换任何账号都撞同一处，
		// 轮转只会把整池健康号逐个白打一遍（此前还按 ErrClient 喂连败降权），
		// 客户端等完全池后拿到 503「账号不可用」，与账号健康毫无关系。
		// fail-fast 400 透传上游原文 + hint 指向「开新会话」，不罚号不轮转。
		// shortcut: 未做「剥离工具历史后自愈重试一次」，Codex 坏会话仍需用户新建会话；
		// 补自愈时在 fail() 前重写 body 再走一次同账号尝试即可。
		if kind == upstream.ErrToolMismatch {
			h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
			// 同样是请求级错误（工具调用与结果配不上，换任何号都一样）：只释放租约，
			// 不解绑会话，避免客户端重试时被丢到一个缓存全冷的号上。
			r.failKeepBinding(acct.UID)
			msg := string(respBody)
			if strings.TrimSpace(msg) == "" {
				msg = "upstream rejected the request: tool calls and tool results do not match"
			}
			writeOpenAIErrorHint(w, http.StatusBadRequest, "tool_call_mismatch", msg,
				h.hintOf(upstream.ErrToolMismatch, string(respBody), bareModel, reqHasImage, uerr))
			st.status = http.StatusBadRequest
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
		// 请求级参数拒绝（11101 请求体解析失败 / 11133 模型供应商拒绝参数 / 11151 空 text 段 /
		// 11102 模型 id 不存在）：与 11115 / 图片无效同一哲学——同一 body 换任何账号都是同样的
		// 拒绝，轮转只会放大无效请求（每号一次上游调用 + rotateBackoff 占用在途名额）。更要紧的
		// 是：继续轮转后末端会落到「其余保持 503」，把确定失败的请求伪装成
		// "账号不可用、稍后再试"，客户端于是对必然失败的请求无限重试。立即透传
		// 上游原文回 400。（11101 吸收上游 fd5c5a6；11133 见 payload.go 实测
		// 「全号轮转同样被拒」；11151 的空段本该在出站前就补掉，走到这里是兜底；
		// 11102 见 issue #280：模型 id 不存在时三个号 4.1s 一字不差）
		if kind == upstream.ErrBadParams || kind == upstream.ErrModelParamInvalid || kind == upstream.ErrEmptyContent || kind == upstream.ErrModelMissing {
			// 11133 偶发：同号重试一次（见 rotateState.paramInvalidRetried 注释）。
			if kind == upstream.ErrModelParamInvalid && upstream.IsModelParamInvalid(string(respBody)) && !rot.paramInvalidRetried {
				rot.paramInvalidRetried = true
				log.Printf("retry: model=%s acct=%s upstream 11133 model_param_invalid（疑似偶发），%s 后同号重试一次",
					bareModel, acct.UID, paramInvalidRetryWait)
				if !sleepCtx(r.req.Context(), paramInvalidRetryWait) {
					return flowBreak // 客户端已断连：不必再试
				}
				r.failKeepBinding(acct.UID)
				rot.paramInvalidRetryUID = acct.UID // 下一轮钉死同号（保住前缀缓存）
				cur.action = actionNextSameAcct     // 重试不消耗 MaxRotate 槽位
				return flowContinue
			}
			code, fallback := "bad_params", "chat request body was rejected by upstream"
			switch kind {
			case upstream.ErrModelParamInvalid:
				code, fallback = "model_param_invalid", "request parameters were rejected by the upstream model provider"
			case upstream.ErrEmptyContent:
				code, fallback = "empty_content", "a message in the request history has empty content"
			case upstream.ErrModelMissing:
				code, fallback = "model_unavailable", "upstream does not have this model id"
			}
			h.applyErrorPolicy(acct.UID, kind, string(respBody), bareModel, uerr)
			r.fail(acct.UID)
			msg := string(respBody)
			if strings.TrimSpace(msg) == "" {
				msg = fallback
			}
			writeOpenAIErrorHint(w, http.StatusBadRequest, code, msg,
				h.hintOf(kind, string(respBody), bareModel, reqHasImage, uerr))
			st.status = http.StatusBadRequest
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
		// lastErr 携带完整 body（uerr.Msg 在 upstream 侧截断 200 字符，透传语义
		// 要求原文全量）+ Kind/RetryAfter（末端映射与冷却时长共用）。
		r.lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody), RetryAfter: uerr.RetryAfter}
		// 同上：模型级冷却/窗口登记按本轮实际出站的模型，避免降级后把错误记到原模型。
		h.applyErrorPolicy(acct.UID, kind, string(respBody), r.curModel, uerr)
		if kind == upstream.ErrSoftRate {
			source := ratelimit.LimitSourceUpstream429
			code := 429
			if upstream.IsModelRateLimit(string(respBody)) {
				source, code = ratelimit.LimitSourceUpstream6004, 6004
			}
			resetAt, _ := upstream.ParseRateReset(string(respBody))
			if resetAt.IsZero() && uerr.RetryAfter > 0 {
				resetAt = time.Now().Add(uerr.RetryAfter)
			}
			h.recordUpstreamLimitEvent(realm, acct.UID, r.curModel, source, code, string(respBody), resetAt)
		}
		r.fail(acct.UID)
		// v4.1→v4 特殊对：非「模型繁忙」的 6004 且全池都已 6004 冷却时，就地改道
		// 付费变体续跑；否则走下面的常规换号，别在其他号还有免费窗口时提前付费。
		if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(string(respBody)) &&
			!upstream.IsModelBusy(string(respBody)) && r.curModel == "deepseek-v4.1-flash" && r.tryPoolQuotaFallback(r.fallbackTo()) {
			cur.action = actionNextModel
			return flowContinue
		}
		// 11140 风控连坐（restrict.go）：上游判的是设备/出口而不是单个账号，换号等于
		// 把下一个号也送进去 → 就地停手，并把这次限制喂给所属域的暂停判定。
		if h.noteRestriction(acct, kind, string(respBody)) {
			return flowBreak
		}
		// WAF IP 级 fail-fast（优先于 rotateBackoff 退避——IP 级拦截时退避无意义）：
		// 该次 WAF 403 喂入 IP 级状态机，若激活（短窗多号命中，IP 被拦而非账号）
		// 则立即终止轮转——继续换号只会把请求放大 MaxRotate 倍打同一出口 IP，
		// 加重风控。账号级软冷却已在上方 applyErrorPolicy 照常记账。
		if kind == upstream.ErrWafBlock && h.wafIP.noteWaf(acct.UID) {
			return flowBreak
		}
		if !rot.nextBackoff(r.req.Context()) {
			return flowBreak // ctx 取消：终止轮转（分类错误换号退避）
		}
		return flowContinue
	}
	// 成功才带头。uid 是十六进制，昵称可能非 ASCII，不入头。
	w.Header().Set("X-Wb-Account", acct.UID)
	if !peek.Stream {
		r.noteSuccess(acct)
	}
	if peek.Stream && !h.cfg.PseudoStream {
		return r.handleStreamSuccess(acct, rc)
	}
	return r.handleSyncSuccess(acct, rc)
}

// writeTerminalError 轮转耗尽/选号失败后的末端错误透传：按 lastErr / modelBlock /
// noPick 归因出 HTTP 状态、code、message 与 gateway_hint，写响应并更新统计口径。
func (r *chatRun) writeTerminalError() {
	h, w := r.h, r.w
	st := r.st
	realm := r.realm
	bareModel := r.bareModel
	routeModel := r.routeModel
	reqHasImage := r.reqHasImage
	// 末端错误透传（error-passthrough）：上游返回的错误原样透传，不再规范化成固定文案。
	// 上游返回（*upstream.Error）→ error.message 装**上游 body 原文**（code/msg/
	// requestId 原样保留）。HTTP 状态码按 OpenAI 兼容口径映射类别：ErrSoftRate → 429
	// （限流语义、客户端应等待重试），其余保持 503。本地调度类错误（无可用账号/
	// 传输层抖动/非上游返回的 lastErr）→ 保留自有文案 no_healthy_account（本地错误
	// 没有上游原文可透传，不编造）。
	status := http.StatusServiceUnavailable
	code := "no_healthy_account"
	msg := "all accounts are temporarily unavailable, please retry later"
	// quota：积分耗尽专用形态（429 + type/code 同为 insufficient_quota，OpenAI
	// 自己的 quota 错误口径；客户端据此不重试）。
	quota := false
	// quotaCode 非 0 时用「上游业务码」形态回 429（code 透出上游的 6004/6000，
	// message 装上游原文）：客户端本来就按业务码判能不能重试，包成 insufficient_quota
	// 字符串反而让各家各猜一套（见 modelBlockAllQuota 分支）。
	quotaCode := 0
	// gateway_hint（末端透传）：上游错误按 Kind + 原文 + 请求形态判定；本地调度类
	// 错误（无上游原文）走 noHealthyHint —— 裸名落错域时改写成带前缀的指引。
	hint := h.noHealthyHint(routeModel, realm, bareModel)
	// upstreamMsgPassed 记录 error.message 是否已被上游原文占据：模型级阻塞分支
	// 据此决定要不要覆盖 msg（上游原文优先，含 requestId）。
	upstreamMsgPassed := false
	// retryAfterSec 非 0 时写 Retry-After 头：只有「全池该模型只是忙/被限流」
	// 这种可重试形态才有意义（见下方 modelBlock 分支）。
	retryAfterSec := 0
	var ue *upstream.Error
	if errors.As(r.lastErr, &ue) {
		hint = h.hintOf(ue.Kind, ue.Msg, bareModel, reqHasImage, ue)
		switch ue.Kind {
		case upstream.ErrSoftRate:
			status = http.StatusTooManyRequests
			code = "rate_limit_exceeded"
			msg = "rate limited: all accounts are cooling down, please wait a moment and try again"
		case upstream.ErrUpstreamBusy:
			// 6020/6021 渠道级排队/容量满载：轮转已耗尽（本请求每个号都撞同一堵墙）。
			// 回 429 + Retry-After（上游 data.retry_after，缺省 5s，封顶 maxRetryAfterSec）
			// 而不是 503：上游对这两个形态本身回 429（6020 带 retry_after=40），透传
			// 原状态让下游按 OpenAI 限流语义重试——WorkBuddy CLI 对 429 自动睡后重发
			//（官方排队语义），对 503 直接中断任务（2026-10-28 生产实案）。上游原文
			//（requestId / queue_position）仍在 message 原样透传，供客户端日志定位。
			status = http.StatusTooManyRequests
			code = "upstream_busy"
			msg = "upstream queue is full; retry after a short wait"
			if upstream.IsProviderOverloaded(ue.Msg) {
				// 11134 不是排队：本地兜底文案（上游原文为空时才用得上）照实说供应商过载。
				msg = "upstream model provider is temporarily overloaded; retry after a short wait or switch to another model"
			}
			if ue.RetryAfter > 0 {
				if secs := int(math.Ceil(ue.RetryAfter.Seconds())); secs > 0 {
					retryAfterSec = secs
					if retryAfterSec > maxRetryAfterSec {
						retryAfterSec = maxRetryAfterSec
					}
				}
			}
			if retryAfterSec == 0 {
				retryAfterSec = 5 // 上游未给口径时的本地兜底（沿用旧 fail-fast 分支的 5s）
			}
		case upstream.ErrHardCredit:
			// 14018/402：积分耗尽。429 + insufficient_quota，message 优先上游
			// 原文（含购买链接；下方统一覆盖）。
			status, quota = http.StatusTooManyRequests, true
			msg = hardCreditMessage
		case upstream.ErrWafBlock:
			if h.wafIP.active() {
				// IP 级拦截措辞（fail-fast 终止路径）：网关出口 IP 被 WAF 拦截、
				// 轮转已止损、窗口过后自动解除。客户端提前重试无意义（换号不换 IP）；
				// 有上游原文时原文优先（下方统一）。
				code = "waf_ip_blocked"
				msg = "waf ip-level block: upstream firewall is blocking the gateway IP, rotation stopped; retry after the block window expires"
			}
		case upstream.ErrModelMissing, upstream.ErrModelBlocked:
			// 11102「该模型 id 上游不存在」：上游原文（下方统一透传）已经写清了原因，
			// 换号无用（模型级，实测全池一字不差）；11158 是「该账号类型无权限」，
			// 也走同一 code。两种情况都不该给 no_healthy_account —— 那是"服务端过载"
			// 的语义，客户端据此会不断重试（#81 里就是 503 → 客户端自动重试 5 次），
			// 而真正该做的是换个模型（11102）或换个有权限的号（11158）。
			// 用 400 + 明确的 code 把不可重试的性质讲清楚。（吸收上游 44d6e04）
			code = "model_unavailable"
			status = http.StatusBadRequest
		}
		if s := strings.TrimSpace(ue.Msg); s != "" {
			// 上游原文优先：透传 code/msg/requestId，不拼接本地前缀。
			msg = s
			upstreamMsgPassed = true
		}
	}
	// 模型级阻塞覆盖上面的通用文案（上游原文优先，本地信息进 hint）。
	// 为什么能覆盖 code 而不丢信息：modelBlock.Reason 就是 BlockModelBackoff 存下的
	// 上游原因，已在 hint 里原样带出，所以覆盖 message 不会丢掉上游信息，反而补上
	// 了上游不会告诉客户端的两件事——「有几个号被挡」和「最早什么时候解封」。
	//
	// 用 400 而非 503：这是"你选的这个模型当前不可用"，不是"服务端暂时过载"。
	// 换号重试必然同样失败，客户端不该按可重试错误处理。
	// 积分耗尽细化（fork 自有）：与上面的 errors.As 分支互斥（无上游原文时才成立），
	// 且优先于模型级阻塞——池里一个号都试不出来时，「没积分」比「换模型」更准确。
	// 轮转耗尽 / WAF 止损等其它退出路径不经过选号失败分支，modelBlock 还是零值：
	// 在这里补一次快照。否则同一件「全池该模型只是忙」的事，走选号失败是
	// 503 model_busy + Retry-After，走轮转耗尽却是 429 rate_limit_exceeded 且没有
	// Retry-After（MaxRotate=1 时必现）。
	if !r.modelBlock.Blocked {
		r.modelBlock = h.cfg.Pool.ModelBlockedForRealm(r.curModel, realm)
	}
	if ue == nil && h.cfg.Pool != nil && h.cfg.Pool.AllHardCreditForRealm(realm) {
		// 池里一个可试的号都没有，且挡路的全是余额耗尽冷却：把笼统的「无可用账号」
		// 细化成积分耗尽语义——客户端对着必然失败的请求重试只是白等。
		status, quota = http.StatusTooManyRequests, true
		msg = hardCreditMessage
		hint = upstream.GatewayHint(upstream.ErrHardCredit, "", upstream.HintContext{})
	} else if ue == nil && modelBlockAllWindowQuota(r.modelBlock) {
		// 全池该模型都是「我们自己按窗口百分比提前停的」（#305）：额度确实要等窗口
		// 重置，但 6004 的业务码不是上游给的，不冒充——用网关自己的 429 额度语义。
		// 排在余额耗尽之后：一个号连积分都没了，比「窗口快用完」更根本。
		status, quota = http.StatusTooManyRequests, true
		msg = "every account's free window for this model is nearly used up; retry after the window resets"
		hint = fmt.Sprintf("model_quota_window: %d account(s) parked until their window resets", r.modelBlock.Count)
		if !r.modelBlock.Until.IsZero() {
			hint += "; earliest at " + r.modelBlock.Until.Format(time.RFC3339)
		}
	} else if ue == nil && modelBlockAllQuota(r.modelBlock) {
		// 全池该模型的锁都是「用量配额」（6004/6000：上游明说用量已超出频率限制、
		// 将在某时刻重置）。重置前重试**必然同样失败**，所以按配额语义回 429 + 上游
		// 原文，且**不发 Retry-After**：客户端普遍把它当「睡多久」的指令（codebuddy
		// CLI 直接 delayMs = retry-after×1000，不设上限），把几十分钟的冷却原样报
		// 出去就是客户端静默挂起——比报错更难排查。
		// 与下面 14003 的可重试分支互补：那个是瞬时繁忙（等就有效），这个是额度窗口
		// （等到重置前都无效）。
		status, quotaCode = http.StatusTooManyRequests, modelQuotaCode(r.modelBlock.Reason)
		msg = "model usage limit reached on every account; retry after the quota window resets"
		if s := strings.TrimSpace(r.modelBlock.Reason); s != "" {
			msg = s // 上游原文（含 code 6004 / 重置时刻 / requestId）
		}
		hint = fmt.Sprintf("model_quota: %d account(s) hit this model's usage limit", r.modelBlock.Count)
		if !r.modelBlock.Until.IsZero() {
			hint += "; resets at " + r.modelBlock.Until.Format(time.RFC3339)
		}
	} else if modelBlockAllSoftRate(r.modelBlock) {
		status = http.StatusTooManyRequests
		code = "rate_limit_exceeded"
		msg = "this model is rate limited on every account; wait for cooldown or choose another model"
		hint = fmt.Sprintf("model_rate_limit: %d account(s) cooling down this model", r.modelBlock.Count)
		if !r.modelBlock.Until.IsZero() {
			hint += "; earliest unblock at " + r.modelBlock.Until.Format(time.RFC3339)
		}
	} else if r.modelBlock.Blocked && modelBlockIsTransient(r.modelBlock.Reason) {
		// 全池该模型只是「忙」（14003：模型繁忙，等一等就好）；6004/6000 的用量配额
		// 已在上面按不可重试处置，走到这里的是「等有意义」的那一类。
		// 不是「这个模型不存在或这个号型不允许」——上游对这两种的处置完全不同：
		// 忙是该等（官方客户端就是这么做的：查 /v2/chat/queue/status 排队），
		// 而模型级 11102/11158 是换模型才有用。
		//
		// 此前一律回 400 model_unavailable，客户端（DeepSeek Harness / Codex 等）
		// 据此判定「模型被杀、重试无意义」，高峰期就表现为「DeepSeek 用不了」，
		// 而官方客户端同一时刻还在排队等结果（issue #24）。这里改成可重试语义：
		// 503 + Retry-After（= 最早解封时刻）+ code=model_busy，客户端按头等待重试。
		code = "model_busy"
		status = http.StatusServiceUnavailable
		if !upstreamMsgPassed {
			msg = "model is temporarily busy on every account (per-model cooldown); retry after the cooldown window"
		}
		hint = fmt.Sprintf("model_busy: %d account(s) cooling down this model", r.modelBlock.Count)
		if !r.modelBlock.Until.IsZero() {
			if d := time.Until(r.modelBlock.Until); d > 0 {
				secs := int(math.Ceil(d.Seconds()))
				retryAfterSec = secs
				if retryAfterSec > maxRetryAfterSec {
					retryAfterSec = maxRetryAfterSec // 头是「睡多久」的指令，见常量注释
				}
				hint += fmt.Sprintf("; earliest unblock in %ds", secs)
			}
		}
		if s := strings.TrimSpace(r.modelBlock.Reason); s != "" {
			hint += "; upstream: " + s
		}
	} else if r.modelBlock.Blocked {
		code = "model_unavailable"
		// 有上游原文时保留它（含 requestId，用户要拿去向上游反馈），只把"有几个号
		// 被挡、最早何时解封"这类本地调度信息放进 gateway_hint。
		if !upstreamMsgPassed {
			msg = "model is unavailable on every account (per-model cooldown), try another model"
		}
		hint = fmt.Sprintf("model_blocked: %d account(s) cooling down this model", r.modelBlock.Count)
		if !r.modelBlock.Until.IsZero() {
			hint += "; earliest unblock at " + r.modelBlock.Until.Format(time.RFC3339)
		}
		if s := strings.TrimSpace(r.modelBlock.Reason); s != "" {
			hint += "; upstream: " + s
		}
		status = http.StatusBadRequest
	}
	// 模型规则兜底：池里有号、号也健康，但本域所有账号都被人工规则挡住了这个模型。
	// 规则不会自愈（与模型级冷却不同），落到 no_healthy_account（503）会被客户端当成
	// 上游抖动反复重试；这里回 400 + 可辨识 code，让调用方知道"换模型才有用"。
	if code == "no_healthy_account" && h.cfg.Pool != nil {
		if blocked, eligible := h.cfg.Pool.RulesBlockedForRealm(r.curModel, realm); eligible > 0 && blocked == eligible {
			status, code = http.StatusBadRequest, "model_not_allowed"
			quota, quotaCode = false, 0
			msg = "this model is not allowed for any account in this group (model rules); try another model"
			hint = fmt.Sprintf("model_rules: %d/%d account(s) blocked by model rules", blocked, eligible)
		}
	}
	// 全池在途占满（issue #316）：号是好的，只是每个号都跑满了 max_in_flight。回 503
	// no_healthy_account 等于说「服务挂了」，下游按服务不可用重试反而把槽位压得更满
	// （报告人实测下游 660 次重试 vs 网关 38 次拒绝）。改 429 + Retry-After：标准
	// 「过载，稍后重试」语义，客户端会照着头退避而不是盲目 4 连击。
	// shortcut: Retry-After 固定 5s，不按实际在途时长估算；持续撞满说明并发上限偏小，
	// 该调 pool.max_in_flight，而不是等这一秒。
	//
	// noPick.InFlightFull 现在同时承载「在途占满」与「每分钟 Token 到上限（TPM）」
	// （见 internal/pool/nopick.go 的 case 注释）——两者对调用方是同一类「号忙，等一会
	// 就好」，所以文案必须同时点名两个 knob，否则运维照着 hint 只调 max_in_flight
	// 会发现毫无作用。
	if code == "no_healthy_account" && onlyInFlightFull(r.noPick) {
		status, code = http.StatusTooManyRequests, "pool_busy"
		msg = "all accounts are busy (in-flight slots or per-minute token limit); retry after a short wait"
		hint = fmt.Sprintf("pool_busy: %d account(s) busy — at max in-flight (pool.max_in_flight) or at per-minute token limit (pool.max_tpm); the accounts themselves are fine", r.noPick.InFlightFull)
		retryAfterSec = poolBusyRetryAfterSec
		quota, quotaCode = false, 0
	}
	// 成因拆解（issue #276）：有号却选不到时，把五类计数直接塞进 gateway_hint —— 用户
	// 不必登服务器翻日志就知道该充钱（reserve）、调阈值（floor）、提并发（in_flight_full）
	// 还是等冷却（cooling）。同一件事此前只有一个 no_healthy_account。
	if (code == "no_healthy_account" || code == "pool_busy") && r.noPick.Total > 0 {
		if hint != "" {
			hint += "; "
		}
		hint += "no_pick{" + r.noPick.String() + "}"
	}
	if proxypool.IsError(r.lastErr) {
		status, code, msg, hint = http.StatusServiceUnavailable, "proxy_unavailable", r.lastErr.Error(), ""
		retryAfterSec, quotaCode, quota = 0, 0, false
	}
	if r.noPickFailed {
		// 日志里的 code 必须与客户端看到的错误一致：quota 分支只改 status+quota 标志、
		// 不改 code（响应体由 writeOpenAIQuotaError 写成 insufficient_quota），
		// 直接用 code 会打出与实际响应不符的 no_healthy_account。
		logCode := code
		switch {
		case quotaCode != 0:
			logCode = fmt.Sprintf("model_quota(%d)", quotaCode)
		case quota:
			logCode = "insufficient_quota"
		case strings.Contains(hint, "model_quota_window"):
			logCode = "insufficient_quota/model_quota_window"
		}
		h.logNoSelectable(realm, r.curModel, status, logCode, r.noPick)
	}
	if retryAfterSec > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
	}
	// 长时间额度窗口的结构化字段（对齐上游 unavailable_pool）：全池该模型被「用量
	// 配额」挡住、且最早解封在 10 分钟以外时，响应体带 reset_at（Unix 秒），客户端
	// （Hermes 等）可立即展示真实重置时刻，而不是按默认退避空转。
	// retryable:false 只随「自家按窗口停车」一起发，理由见 modelQuotaWindowFields。
	var quotaFields map[string]any
	if ue == nil && (modelBlockAllQuota(r.modelBlock) || modelBlockAllWindowQuota(r.modelBlock)) {
		quotaFields = modelQuotaWindowFields(r.modelBlock.Until, modelBlockAllWindowQuota(r.modelBlock))
	}
	switch {
	case quotaCode != 0:
		writeModelQuotaErrorExtra(w, quotaCode, msg, hint, quotaFields)
	case quota:
		writeOpenAIQuotaErrorExtra(w, msg, hint, quotaFields)
	case code == "upstream_busy":
		// 排队错误：响应头已提交时写成客户端能识别的可重试形态，见 writeUpstreamBusyError。
		writeUpstreamBusyError(w, retryAfterSec, msg, hint)
	default:
		writeOpenAIErrorHint(w, status, code, msg, hint)
	}
	st.status = status
	// 上游流级失败（首帧否决 / 流内 error 帧）的观测是 stream_error：客户端拿到 503
	// 只是「网关没能提交流」的结果，不是另一类故障，别在这里洗成 http_error。
	// 客户端主动断连（interrupted）同理：人走了不是网关的 HTTP 错误，别洗成
	// http_error 混进失败统计。
	if st.outcome != reqlog.OutcomeStreamError && st.outcome != reqlog.OutcomeInterrupted {
		st.outcome = reqlog.OutcomeHTTPError
	}
}
