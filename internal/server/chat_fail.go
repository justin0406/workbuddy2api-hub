package server

import (
	"errors"
	"fmt"
	"io"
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

// handleHTTPError 处置上游 HTTP ≥400 的失败信封：请求级错误立即 400 透传（不轮转），
// 11153 补空 assistant 同号重试一次，6004 走 settleModelRateLimit，内容拦截走抢救
// 阶梯，6020/6021 排队可等一轮再试，11140 风控连坐停手，WAF 403 激活 IP 级
// fail-fast，其余按 applyErrorPolicy 罚号并退避换号。返回 flowReturn/flowContinue/
// flowBreak 交回 attempt 处理。
func (r *chatRun) handleHTTPError(acct *auth.Auth, status int, respBody []byte, uerr *upstream.Error) runFlow {
	h, w := r.h, r.w
	st := r.st
	rot := r.rot
	cur := r.cur
	realm := r.realm
	bareModel := r.bareModel
	reqHasImage := r.reqHasImage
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
	// 12153 短窗多号止损熔断：本次账号处置后若该域熔断门已激活，直接终止轮转，
	// 交由末端错误映射回 503 session_dead_circuit_open + Retry-After。
	if until, paused := h.sessionDead.paused(acct.Realm()); paused {
		r.lastErr = fmt.Errorf("%w (realm=%s until=%s)", errSessionDeadCircuit, acct.Realm(), until.Format(time.RFC3339))
		return flowBreak
	}
	if !rot.nextBackoff(r.req.Context()) {
		return flowBreak // ctx 取消：终止轮转（分类错误换号退避）
	}
	return flowContinue
}

// handleHeadVeto 处置 HTTP 200 + 首帧 error 帧（upstream.HeadVetoError）：网关一个字节
// 都没写出，这次尝试对客户端无痕——按错误类型罚号/抢救/6004 路由后回到轮转循环。
// 零有效帧（Payload 空）只换号不罚号；11140 风控连坐就地停手。
func (r *chatRun) handleHeadVeto(acct *auth.Auth, hv *upstream.HeadVetoError, cont *continueReader, rc io.ReadCloser, sErr error) runFlow {
	h, w := r.h, r.w
	st := r.st
	rot := r.rot
	cur := r.cur
	realm := r.realm
	bareModel := r.bareModel
	reqHasImage := r.reqHasImage
	// 客户端一个字节没收到，但续写层在首帧之前可能已经跑完过一段（零输出的首段
	// 触发了救援重发、救援段才吐出 error 帧）：那一段已经计费，照实记账。
	bd, bc, _, bhc := billedDelta(cont.billedUsage())
	r.recordAttempt(acct.UID, bd, bc, bhc, r.attemptStarted, 0)
	st.status = http.StatusServiceUnavailable
	st.outcome = reqlog.OutcomeStreamError
	// 上游 body 是活的（200 长流），随轮转立即关闭，不留给函数末尾的 defer 堆 fd。
	rc.Close()
	// 续写层也随轮转立即关（停 open 定时器、排掉在途续写段），本块所有出口都覆盖。
	r.closeStreamCont()
	frameKind := upstream.ErrNone
	if hv.Payload != "" {
		frameKind = upstream.FrameKind(hv.Payload)
	}
	if frameKind == upstream.ErrContentBlocked {
		// 与 HTTP 400 的 content_blocked 同口径：客户端一个字节没收到，
		// 抢救阶梯（拆分/下移 system、最后整段改写）仍可重发。此前这里
		// 直接 forget + 400，同样的误报在流式请求上就没有第二次机会。
		if r.rescueBlocked() {
			rot.untry(acct.UID, r.curModel)
			r.releaseHeld()
			cur.action = actionNextSameAcct
			return flowContinue
		}
		// 抢救用完/不适用：本条输入的抢救形态被判失效，别再重放。
		h.rescue.forget(r.rescueKeyOf())
		r.rescueInvalidated = true
	}
	if _, requestLevel := requestErrorCodes[frameKind]; requestLevel {
		// 请求级错误与账号无关：只释放租约、不解绑会话，同 HTTP 路径的 11115 / 图片无效 / 11148。
		r.failKeepBinding(acct.UID)
	} else {
		r.fail(acct.UID)
	}
	if hv.Payload == "" {
		// 零有效帧：上游缺陷，不是账号的问题（不罚号），但换号值得一试。
		r.lastErr = sErr
		log.Printf("WARN: [server] stream acct=%s model=%s: empty upstream stream (no byte written, rotating)", logfmt.Label(acct.UID, acct.Nickname), bareModel)
	} else {
		// 帧内错误没有独立 HTTP 状态：末端映射只看 Kind，Status 仅作信封占位。
		kind := frameKind
		// 与 HTTP ≥400 路径同口径：模型级冷却按本轮实际出站的模型（帧内 6004
		// 出现在降级重试上时，撞墙的是等价模型，不是请求原模型）。
		h.applyErrorPolicy(acct.UID, kind, hv.Payload, r.curModel, nil)
		// 6004 与 HTTP ≥400 路径完全同口径：先换号/先换模型、v4.1→v4 全池
		// 改道、accountBudget 预算、重置时刻回写本地账本，全部走同一个
		// settleModelRateLimit。首帧否决只是「同一个错误的另一种信封」，
		// 不能因为传输形态不同就退化成只认一个特例的简化版。
		// 限流事件在这里也记一笔：429 根本不进 settle（settle 只管 6004 的
		// 路由），漏了它限流页就只剩模型级那半边。
		if kind == upstream.ErrSoftRate {
			source := ratelimit.LimitSourceUpstream429
			code := 429
			if upstream.IsModelRateLimit(hv.Payload) {
				source, code = ratelimit.LimitSourceUpstream6004, 6004
			}
			resetAt, _ := upstream.ParseRateReset(hv.Payload)
			h.recordUpstreamLimitEvent(realm, acct.UID, r.curModel, source, code, hv.Payload, resetAt)
		}
		if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(hv.Payload) &&
			!upstream.IsModelBusy(hv.Payload) {
			if act := r.settleModelRateLimit(acct, hv.Payload, 0, r.limitOrder); act != actionStop {
				cur.action = act
				return flowContinue
			}
		}
		// 请求本身的错误（内容拦截 / 超长 / 参数 / 工具定义……）以「200 + 首帧 error 帧」
		// 出现时与 HTTP ≥400 路径同口径：同一 body 换任何账号都是同一个拒绝，立即回 400
		// 并透传 error 帧原文。否则轮转额度烧完后落到末端 503 no_healthy_account，
		// 客户端把必然失败的请求当可重试反复重发。客户端一个字节都没收到，状态码还能改。
		if code, ok := requestErrorCodes[kind]; ok {
			log.Printf("WARN: [server] stream acct=%s model=%s: request-level error frame before first byte kind=%s payload=%s (not rotating)",
				logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(hv.Payload, 200))
			writeOpenAIErrorHint(w, http.StatusBadRequest, code, hv.Payload,
				h.hintOf(kind, hv.Payload, bareModel, reqHasImage, nil))
			st.status = http.StatusBadRequest
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
		r.lastErr = &upstream.Error{Kind: kind, Msg: hv.Payload}
		log.Printf("WARN: [server] stream acct=%s model=%s: upstream error frame before first byte kind=%s payload=%s (rotating)",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(hv.Payload, 200))
		// 11140 风控限制与 HTTP 路径同口径：就地停手，不把下一个号也送进去。
		if h.noteRestriction(acct, kind, hv.Payload) {
			return flowBreak
		}
		if until, paused := h.sessionDead.paused(acct.Realm()); paused {
			r.lastErr = fmt.Errorf("%w (realm=%s until=%s)", errSessionDeadCircuit, acct.Realm(), until.Format(time.RFC3339))
			return flowBreak
		}
	}
	if !rot.nextBackoff(r.req.Context()) {
		return flowBreak // ctx 取消：终止轮转（首帧否决换号退避）
	}
	return flowContinue
}

// handleStreamFrameError 收敛「HTTP 200 内嵌错误帧」（upstream.StreamFrameError）在
// 伪流式聚合与非流式聚合两条路径上的同一套处置：内容拦截失效标记 → 请求级错误
// 直接 400 透传（不轮转、不解绑会话）→ 账号级罚号/冷却/限流事件 → 6004 共用
// settleModelRateLimit → 11140 风控停手 → 退避换号。tag 仅用于 WARN 日志前缀
// （"pseudo-stream" / "sync"）。
func (r *chatRun) handleStreamFrameError(fe *upstream.StreamFrameError, acct *auth.Auth, tag string) runFlow {
	h, w := r.h, r.w
	st := r.st
	rot := r.rot
	cur := r.cur
	realm := r.realm
	bareModel := r.bareModel
	reqHasImage := r.reqHasImage
	st.status = http.StatusServiceUnavailable
	st.outcome = reqlog.OutcomeStreamError
	kind := fe.Kind()
	if kind == upstream.ErrContentBlocked {
		h.rescue.forget(r.rescueKeyOf())
		r.rescueInvalidated = true
	}
	if _, requestLevel := requestErrorCodes[kind]; requestLevel {
		// 请求级错误与账号无关：只释放租约、不解绑会话。
		r.failKeepBinding(acct.UID)
	} else {
		r.fail(acct.UID)
	}
	if code, ok := requestErrorCodes[kind]; ok {
		log.Printf("WARN: [server] %s acct=%s model=%s: request-level error frame kind=%s payload=%s (not rotating)", tag,
			logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
		// 已提交响应头（聚合期间补过注释帧）时，writeOpenAIErrorHint 会自动
		// 降级成协议内 error 帧，不会往 200 SSE 里塞 JSON。
		writeOpenAIErrorHint(w, http.StatusBadRequest, code, fe.Payload,
			h.hintOf(kind, fe.Payload, bareModel, reqHasImage, nil))
		st.status = http.StatusBadRequest
		st.outcome = reqlog.OutcomeHTTPError
		return flowReturn
	}
	// 与 HTTP ≥400 路径同口径：模型级冷却按本轮实际出站的模型记账。
	h.applyErrorPolicy(acct.UID, kind, fe.Payload, r.curModel, nil)
	if kind == upstream.ErrSoftRate {
		source := ratelimit.LimitSourceUpstream429
		code := 429
		if upstream.IsModelRateLimit(fe.Payload) {
			source, code = ratelimit.LimitSourceUpstream6004, 6004
		}
		resetAt, _ := upstream.ParseRateReset(fe.Payload)
		h.recordUpstreamLimitEvent(realm, acct.UID, r.curModel, source, code, fe.Payload, resetAt)
	}
	if kind == upstream.ErrSoftRate && upstream.IsModelRateLimit(fe.Payload) &&
		!upstream.IsModelBusy(fe.Payload) {
		if act := r.settleModelRateLimit(acct, fe.Payload, 0, r.limitOrder); act != actionStop {
			cur.action = act
			return flowContinue
		}
	}
	r.lastErr = &upstream.Error{Kind: kind, Msg: fe.Payload}
	log.Printf("WARN: [server] %s acct=%s model=%s: upstream error frame kind=%s payload=%s (rotating)", tag,
		logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
	// 11140 风控限制与 HTTP / 首帧否决路径同口径：就地停手，
	// 不把下一个号也送进去。
	if h.noteRestriction(acct, kind, fe.Payload) {
		return flowBreak
	}
	if until, paused := h.sessionDead.paused(acct.Realm()); paused {
		r.lastErr = fmt.Errorf("%w (realm=%s until=%s)", errSessionDeadCircuit, acct.Realm(), until.Format(time.RFC3339))
		return flowBreak
	}
	if !rot.nextBackoff(r.req.Context()) {
		return flowBreak // ctx 取消：终止轮转（流内错误帧换号退避）
	}
	return flowContinue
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
	// 12153 止损熔断：不是池子耗尽，而是上游刚连续吊销多个会话、网关主动刹车。
	if errors.Is(r.lastErr, errSessionDeadCircuit) {
		until, _ := h.sessionDead.paused(realm)
		if until.IsZero() {
			until = time.Now().Add(sessionDeadBurstPause)
		}
		status = http.StatusServiceUnavailable
		code = sessionDeadCircuitCode
		msg, hint, retryAfterSec = sessionDeadCircuitError(until)
		if retryAfterSec > maxRetryAfterSec {
			retryAfterSec = maxRetryAfterSec
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
		writeOpenAIErrorHint(w, status, code, msg, hint)
		st.status = status
		if st.outcome != reqlog.OutcomeStreamError && st.outcome != reqlog.OutcomeInterrupted {
			st.outcome = reqlog.OutcomeHTTPError
		}
		return
	}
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
