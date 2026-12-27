package server

import (
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// handleStreamSuccess 流式成功分支：continueReader 截断续写层 → chatStatsReader →
// StreamHint 透传/首帧否决/卡死重开 → 流尾观测与用量/成本记账。返回 flowReturn
// 表示流已写完（或请求级错误已回写）handler 直接返回；首帧否决等可重试错误返回
// flowContinue/flowBreak 回到轮转循环。
func (r *chatRun) handleStreamSuccess(acct *auth.Auth, rc io.ReadCloser) runFlow {
	h, w := r.h, r.w
	st := r.st
	rot := r.rot
	cur := r.cur
	peek := r.peek
	realm := r.realm
	bareModel := r.bareModel
	modelEcho := r.modelEcho
	clientIP := r.clientIP
	declaredTools := r.declaredTools
	reqHasImage := r.reqHasImage
	sessKey := r.sessKey
	cacheKeyID := r.cacheKeyID
	msgCount := r.msgCount
	// 流式：透传结束后立即关闭上游 body，避免 defer 在轮转场景下堆积 fd。
	st.status = http.StatusOK
	// 截断自动续写（见 continue.go）：上游 finish_reason=length 且为纯文本/推理
	// 段时，同账号同模型补发「已输出内容+续写指令」，多段拼成一条客户端可见流。
	// 显式限额 / 工具参数截断 / 续写请求失败 → 自动降级为今天的截断终态。
	// 本轮生效档位对应的输出预算下限：续写/救援段从原始 body 重建，靠它把
	// max_tokens 补回可用值（与出站抬额度同一口径、按目录封顶，见 upstream.OutputBudgetFloor）。
	cont := newContinueReaderWithFloor(r.req.Context(), h.cfg.Upstream, acct, r.body, clientIP, r.chatMeta.ForAccount(acct.UID), rc,
		h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, r.hopTiming.Effort))
	cont.setUpstreamCallHook(rot.bumpUpstreamTryAsync)
	// 立刻挂到关闭闸上：下面 StreamHint panic 时也不会漏掉这条上游 body。
	r.openCont = cont
	live := h.loadLive()
	cont.narrationOff = live.NarrationOff
	cont.toolOnlyOff = live.ToolOnlyOff
	stats := newChatStatsReaderSince(cont, st.start)
	// gateway_hint（SSE）：成功状态 200 已开流，中途 error 帧透传时附加
	// hint 字段（hintFn 惰性求值——正常流零开销，只有真撞到 error 帧才
	// 组装请求上下文做判定）。
	// 标记修复：上游在没有 tools 的请求里会把工具调用吐成原生标记文本，
	// 这里在透传前还原成 delta.tool_calls（见 upstream/dsml.go）。
	// 第二个参数 true = 名单为空时启用弱判定——tools 声明在链路上丢失是
	// 实测最常见的泄漏成因，只做严格判定等于对主场景不设防。
	repair := upstream.NewMarkupRepair(declaredTools, true)
	sErr := upstream.StreamHint(w, stats, upstream.FrameHintFunc(func() upstream.HintContext {
		return h.hintContext(bareModel, reqHasImage)
	}), upstream.WithMarkupRepair(repair), upstream.WithModelEcho(modelEcho),
		// 客户端已断开时上游只是被动跟随，别把断流记成上游故障（日志归因）。
		upstream.WithClientGoneFn(func() bool { return r.req.Context().Err() != nil }),
		upstream.WithHeadKeepalive(h.cfg.HeadKeepalive),
		// 正文开始前的空流/断流交给我们重开，而不是就地写兜底 error 帧。
		upstream.WithStallRetry(),
		// 首帧确认可用后才落成功记账（见 noteSuccess 的说明）。
		upstream.WithFirstFrameOK(func() { r.noteSuccess(acct) }))
	// 首帧否决（见 upstream.HeadVetoError）：网关一个字节都没写出，这次尝试对
	// 客户端完全无痕——按错误类型处置账号后换号，而不是把「HTTP 200 + error 帧」
	// 透给客户端（SSE 发过字节就改不了状态码，此前只能这么兜底）。
	// 首包后卡死（只写过注释/role 帧、正文还没开始）：同号重开一次，
	// 继续往同一条响应里写。客户端看到的是「多等了一会儿」，不是断流。
	//
	// 为什么同号：前缀缓存同号命中 97–99%、换号 0–12%，这段正文都还没开始，
	// 重开对客户端无痕，没必要付换号的缓存代价。为什么只一次：连续两次在
	// 正文前卡死，说明上游/链路此刻不行，再试只是把同样的等待重复一遍。
	var stall *upstream.HeadStallError
	if errors.As(sErr, &stall) && r.req.Context().Err() == nil {
		r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
		log.Printf("WARN: [server] stream acct=%s model=%s: 上游在正文前卡死（%v），同号重开一次",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, stall)
		cont.Close()
		if rc != nil {
			rc.Close()
		}
		r.attemptStarted = time.Now()
		rc2, status2, _, terr2 := r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &r.hopTiming)
		if terr2 == nil && status2 < 400 && rc2 != nil {
			rc = rc2
			st.prep, st.do = r.hopTiming.Prep, r.hopTiming.Do
			st.effort, st.effortReq = r.hopTiming.Effort, r.hopTiming.RequestedEffort
			cont = newContinueReaderWithFloor(r.req.Context(), h.cfg.Upstream, acct, r.body, clientIP, r.chatMeta.ForAccount(acct.UID), rc,
				h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, r.hopTiming.Effort))
			cont.setUpstreamCallHook(rot.bumpUpstreamTryAsync)
			r.openCont = cont // 旧的那条上面已显式 Close；关闭闸跟到新的这条
			live := h.loadLive()
			cont.narrationOff = live.NarrationOff
			cont.toolOnlyOff = live.ToolOnlyOff
			stats = newChatStatsReaderSince(cont, st.start)
			repair = upstream.NewMarkupRepair(declaredTools, true)
			sErr = upstream.StreamHint(w, stats, upstream.FrameHintFunc(func() upstream.HintContext {
				return h.hintContext(bareModel, reqHasImage)
			}), upstream.WithMarkupRepair(repair), upstream.WithModelEcho(modelEcho),
				upstream.WithClientGoneFn(func() bool { return r.req.Context().Err() != nil }),
				upstream.WithHeadKeepalive(h.cfg.HeadKeepalive),
				upstream.WithStallRetry(),
				upstream.WithFirstFrameOK(func() { r.noteSuccess(acct) }))
		}
	}
	// 重开之后仍卡死：不再试，补上兜底收尾（error 帧 + [DONE]）。
	// 不补的话客户端拿到 200 之后一个字节都没有，只能等自己的超时。
	if errors.As(sErr, &stall) {
		upstream.WriteEmptyStreamFallback(w)
	}
	r.openCont = cont // 重开之后仍是这一条（无重开时是幂等赋值）
	var hv *upstream.HeadVetoError
	if errors.As(sErr, &hv) {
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
		}
		if !rot.nextBackoff(r.req.Context()) {
			return flowBreak // ctx 取消：终止轮转（首帧否决换号退避）
		}
		return flowContinue
	}
	// 末帧 usage 缺失 + 见过工具调用分片 = 上游把流剪在 usage 之前结束，客户端拿到的
	// 参数可能半截（客户端侧报「action arrived cut off partway through」就是它）。
	// 状态码仍是 200（客户端可见语义不动），但记账不能再记 success，否则这块
	// 发生率在面板里永远是 0。
	_, hasUsage := stats.Tokens()
	incompleteTools := stats.IncompleteToolCalls()
	switch {
	case upstream.IsEmptyStreamError(sErr):
		// 上游 200 但空流（0 有效帧）：只有「注释/心跳行已先写出、响应头已提交」
		// 的残留形态能走到这里（首帧否决已把零字节形态换号了）。StreamHint 已写
		// error 帧 + [DONE] 兜底（只能 200），但这是上游缺陷不是成功——日志/
		// 状态收敛到 502 观测，与非流式 Aggregate 空流→502 upstream_parse
		// 同语义（此前 `_ =` 吞错把失败流记成 200，运维看到假成功）。
		// 只认 IsEmptyStreamError：客户端断连的写失败不误标（人已走，
		// 502 观测没有意义）。
		st.status = http.StatusBadGateway
		st.outcome = reqlog.OutcomeStreamError
		log.Printf("WARN: [server] stream acct=%s model=%s: empty upstream stream (200+0 frames)", logfmt.Label(acct.UID, acct.Nickname), bareModel)
	case upstream.IsOrphanMarkupError(sErr):
		// 上游只吐出整行孤立的 DSML 闭标签（剥离后既无可见正文也无任何 tool_calls）：
		// StreamHint 已在流尾改发 upstream_parse error 帧（Responses 翻成
		// response.failed，Anthropic 翻成 error），防止客户端回合静默空转；此处
		// 记为 stream_error 供面板排障，但不冷却账号（属模型偶发长上下文截断幻觉，
		// 非账号限流或失效）。
		st.status = http.StatusBadGateway
		st.outcome = reqlog.OutcomeStreamError
		log.Printf("WARN: [server] stream acct=%s model=%s: stripped %d orphan DSML closing tag line(s) with empty response (tool names known=%d)",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, repair.Residue(), len(declaredTools))
	case sErr != nil:
		if r.req.Context().Err() != nil {
			st.outcome = reqlog.OutcomeInterrupted
		} else {
			// Client is still here, so the upstream/egress broke the
			// stream. Record it as a 502 observation instead of
			// "interrupted"; do not penalize the account because a
			// mid-stream break cannot be attributed reliably and one
			// flaky link would otherwise degrade the whole pool.
			st.status = http.StatusBadGateway
			st.outcome = reqlog.OutcomeStreamError
			log.Printf("WARN: [server] stream acct=%s model=%s: upstream stream broke after 200: %v",
				logfmt.Label(acct.UID, acct.Nickname), bareModel, sErr)
		}
	case stats.SawErrorFrame():
		st.outcome = reqlog.OutcomeStreamError
		// 已产出内容的流里出现错误帧：换号已不可能（字节已经发给客户端），
		// 但账号该罚的还得罚——此前这里只改 outcome，同一个额度错误在流式
		// 路径上永远不进冷却，下一个请求继续撞同一堵墙（非流式与首帧否决
		// 两条路径都会 applyErrorPolicy）。请求级错误与账号无关，不罚。
		if payload := stats.ErrorFramePayload(); payload != "" {
			kind := upstream.FrameKind(payload)
			if _, requestLevel := requestErrorCodes[kind]; kind != upstream.ErrNone && !requestLevel {
				h.applyErrorPolicy(acct.UID, kind, payload, r.curModel, nil)
				if kind == upstream.ErrSoftRate {
					source := ratelimit.LimitSourceUpstream429
					code := 429
					if upstream.IsModelRateLimit(payload) {
						source, code = ratelimit.LimitSourceUpstream6004, 6004
					}
					resetAt, _ := upstream.ParseRateReset(payload)
					h.recordUpstreamLimitEvent(realm, acct.UID, r.curModel, source, code, payload, resetAt)
				}
				log.Printf("WARN: [server] stream acct=%s model=%s: upstream error frame after output kind=%s payload=%s (cooled, not rotating)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(payload, 200))
			}
		}
	case abnormalFinishReason(stats.FinishReason()):
		// 上游显式剪流：末帧 finish_reason=abort/aborted/error/network_error。
		// 既不是正常收尾，也不是 SSE 错误帧——HTTP 200 与已转发的字节都改不了，
		// 只能把观测口径拉正，否则这条流在面板里永远是 success（吸收上游 #387，
		// 异常名单对齐上游 3cd9f52 补 error/network_error）。
		// 不罚号：剪流可能来自客户端主动取消，归属判不准。
		st.finishReason = stats.FinishReason()
		if r.req.Context().Err() != nil {
			st.outcome = reqlog.OutcomeInterrupted
		} else {
			st.outcome = reqlog.OutcomeStreamError
		}
		log.Printf("WARN: [server] stream acct=%s model=%s: 上游以 finish_reason=%q 终止（非正常收尾，记为 stream_error）",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, stats.FinishReason())
	case stats.SawToolCalls() && !hasUsage && usageRequested(r.body):
		st.outcome = reqlog.OutcomeInterrupted
		log.Printf("WARN: [server] stream acct=%s model=%s: 工具调用流在末帧 usage 前结束（finish=%q，客户端拿到的参数可能半截）",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, stats.FinishReason())
	case len(incompleteTools) > 0:
		// 与上一条同类，但末帧 usage 齐全（或客户端没要 usage）：只看参数本身。
		// 上游把 tool_call 参数剪在半截，客户端拿着解析不了的 JSON 只能弃跑
		// 这一回合（Hermes 侧报「只有思考没有正文」）。字节与状态码不动，只记账。
		st.outcome = reqlog.OutcomeInterrupted
		log.Printf("WARN: [server] stream acct=%s model=%s: 工具调用参数不完整（finish=%q 调用=%s，客户端拿到的 JSON 解析不了，回合未执行）",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, stats.FinishReason(), strings.Join(incompleteTools, ","))
	default:
		st.outcome = reqlog.OutcomeSuccess
	}
	// 只有在「没被掐断、流里也没有错误帧」时，这次抢救形态才算被证实可用。
	if sErr == nil && !stats.SawErrorFrame() {
		r.learnRescue()
	}
	credit, hasCredit := stats.Credit()
	total, hasTotal := stats.TotalTokens()
	// 计费字段合法性闸门（流式与聚合共用口径，见 validUsageCost）：只在
	// credit 显式存在且有限非负、total 为正整数时计入成本账本/用量账；
	// 缺字段/NaN/负值不再被当成「免费」或脏数据污染台账（上游 PR #104）。
	hasCredit = validUsageCost(credit, hasCredit, total, hasTotal)
	bill := stats.Usage()
	// 记账取续写层的各段纯求和（见 continueReader.billed）：续写、盲重试、各类救援每段
	// 都是一次计费的上游调用，客户端可见的合计 usage 只留末段 prompt；客户端中途断开时
	// 那条合计帧根本没发出来，已结束各段的用量也不能丢。
	if u := cont.billedUsage(); u != nil {
		bill, credit, total, hasCredit = billedDelta(u)
	}
	r.recordAttempt(acct.UID, bill, credit, hasCredit, r.attemptStarted, stats.TTFB())
	// 上游把「该模型 24h 窗口已用百分比」放在末帧 usage.quota 里（#305）：
	// 达到配置阈值就让 pool 提前停车，不必先撞一次 6004。WB-08：与下方成本
	// 记账合并成一次 ApplyAttemptAccounting（同一次加锁），这里先记下字段。
	var quotaPct int
	var quotaReset time.Time
	quotaOK := false
	if _, pct, resetAt, ok := stats.Quota(); ok {
		quotaPct, quotaReset, quotaOK = pct, resetAt, true
	}
	if n, ok := stats.Thinking(); ok {
		st.think = n
	}
	if n := repair.Converted(); n > 0 {
		// 修复命中：上游本来会把工具调用吐成正文标记，这里已还原成 tool_calls。
		// 一行日志便于运维确认「这次不再空转」并统计发生率。
		log.Printf("INFO: [server] stream acct=%s model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, n, len(declaredTools))
	} else if m := repair.Seen(); m > 0 {
		// 识别到标记却没还原：判定没过（工具名不合规 / 块内夹带正文 / 参数畸形）。
		// 单独一行，排障时能一眼区分「没识别到」与「识别到但拒绝」。
		log.Printf("WARN: [server] stream acct=%s model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, m, len(declaredTools))
	} else if n := repair.Orphan(); n > 0 {
		// 正文里有 invoke 头却没有外层 calls 包裹：DeepSeek 系在长上下文下会漏写包裹，
		// 本仓库的修复器以包裹为锚，这种形态一律透出成正文（客户端不会执行）。
		// 只报不转：发生率没量到之前，加转换分支是纯风险。见到这条就说明该修了。
		log.Printf("WARN: [server] stream acct=%s model=%s: 透出 %d 处缺 calls 包裹的 invoke 块（工具调用漏成正文）",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, n)
	} else if n := repair.Residue(); n > 0 {
		// 包裹头连 invoke 头一起丢了，正文里只剩闭标签：修复层已把这些行剪掉，
		// 客户端不会看到乱码（issue #346）。见到这条说明上游漏得更彻底。
		log.Printf("WARN: [server] stream acct=%s model=%s: 剪掉 %d 行无开标签的 DSML 闭标签残片",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, n)
	}
	// issue #44：声明了 tools 却拿到 finish_reason=stop 且全流零 tool_calls ——
	// 上游把这个形态当正常收尾，客户端据此认为回合完成、工具一次没跑，用户
	// 只能手动催一句。此前网关侧完全无痕（这是定位困难的主因），这里只记日志
	// 并非把流改成错误：模型「判断不需要工具、直接回答」是合法行为，强行改写成
	// 错误会让这类正常回合反复重试、每次都真实计费。
	//
	// 级别是 INFO 不是 WARN：这是合法收尾，不是故障。记 WARN 会进「错误汇总」
	// 的兜底桶（其他（未归类）），把正常回合当成错误看待。
	st.toolsDeclared = len(declaredTools)
	if stats.SawToolCalls() {
		st.toolCalls = 1
	}
	if len(declaredTools) > 0 && !stats.SawToolCalls() && stats.FinishReason() == "stop" {
		// 带上用量：tok≈think 时正文几乎是空的（模型想完就收，客户端看到「说到一半」），
		// tok 远大于 think 才是真的答完了。没有这两个数，事后无法区分这两类收尾。
		ct, hasCT := stats.Tokens()
		th, hasTh := stats.Thinking()
		log.Printf("INFO: [server] stream acct=%s model=%s: finish_reason=stop with zero tool_calls despite %d declared tool(s) (tok=%d think=%d hasTok=%v hasThink=%v 本轮无工具调用，正常收尾)",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, len(declaredTools), ct, th, hasCT, hasTh)
	}
	// 正文截断留痕：finish_reason=length 表示上游在输出额度处切断了这一轮。
	// 此前 reqlog 不记 finish_reason、日志也没有任何 length 行，「回答写到一半
	// 就停了」在运维侧完全不可见（只能靠猜）。这里落一行可计数的 WARN（进
	// 错误汇总），带用量与「客户端是否自带限额」——一眼分清「客户端额度太小」
	// 与「思考吃光同一份额度」（后者是 cn:deepseek 系的真实高频成因）。
	if stats.FinishReason() == "length" && !stats.SawToolCalls() {
		ct, hasCT := stats.Tokens()
		th, hasTh := stats.Thinking()
		log.Printf("WARN: [server] stream acct=%s model=%s: finish_reason=length 正文截断（tok=%d think=%d hasTok=%v hasThink=%v 客户端限额=%v）——输出额度用尽，上游在此处切断",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, ct, th, hasCT, hasTh, bodyHasOutputLimit(r.body))
	}
	st.ttfb = stats.TTFB()
	// usage 缺失时保留 chatStat.toks 的 -1 哨兵（观测缺失 → 显示 "-"），
	// 不写入零值——否则「没观测到 usage」被伪造成「测得 0 token」，
	// 与非流式走 completionTokens 返回 -1 的口径不一致。
	if toks, hasUsage := stats.Tokens(); hasUsage {
		st.toks = toks
	}
	st.cacheHit, st.cacheMiss, st.hasCache = stats.Cache()
	if bill.HasCacheTokens {
		// 与 st.promptTokens（recordAttempt 按记账口径填的各段 prompt 之和）同口径，
		// 否则缓存告警会拿「各段 prompt 之和」去比「末段 miss」。
		st.cacheHit, st.cacheMiss, st.hasCache = int(bill.CacheHitTokens), int(bill.CacheMissTokens), true
	}
	// WARN 信号（issue #92 同步）：曾命中过的模型本次大前缀整段未命中 →
	// 记一条可行动告警（上游前缀缓存重算，费用数倍放大）。
	// 本次成功尝试实际服务的模型（降级后 != bareModel）：缓存告警与实测单价都必须
	// 记在它名下，否则兜底模型的单价记到原模型上，选号会按错的单价挑号。
	served := attemptModel(r.curModel, bareModel, peek.Model)
	if st.hasCache {
		// 带全归因维度：换模型 / 换账号 / 换会话 / 输入变少 / 条数变少
		// 都是预期内的整段未命中，只有全都没变才是真 WARN（见 logging.go）。
		cacheMissWarn.noteCache(cacheObs{
			Model: served, UID: sessKey, Acct: acct.UID, ConvID: cacheKeyID, Msgs: msgCount,
			Prompt: st.promptTokens, Hit: int64(st.cacheHit), Miss: int64(st.cacheMiss),
		})
	}
	// 成本账本：末帧 usage 带 credit 与 token 总数时记录实测单价，
	// 供下次选号把免费/便宜的号排在前面；与 quota 停车合并为一次加锁。
	if hasCredit || quotaOK {
		if hasCredit {
			st.credit, st.hasCredit = credit, true
		}
		acc := pool.AttemptAccounting{
			CostModel: served, HasCredit: hasCredit, Credit: credit, Tokens: total,
		}
		if quotaOK {
			acc.QuotaModel, acc.QuotaPercent, acc.QuotaReset = r.curModel, quotaPct, quotaReset
		}
		h.cfg.Pool.ApplyAttemptAccounting(acct.UID, acc)
	}
	rc.Close()
	return flowReturn
}
