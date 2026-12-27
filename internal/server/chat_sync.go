package server

import (
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// handleSyncSuccess 非流式 / 伪流式成功分支：伪流式先 continueReader+Aggregate 聚合
// 并按流内错误帧/空完成/断连重试，非流式聚合后走空截断救援（starved）、浏览器完成
// 标记续写、工具标记修复、模型名回显，再写 JSON / 合成 SSE 并记观测/成本账。
// 可重试错误按 flowContinue/flowBreak 回到轮转循环；写出终态返回 flowReturn。
func (r *chatRun) handleSyncSuccess(acct *auth.Auth, rc io.ReadCloser) runFlow {
	h, w := r.h, r.w
	st := r.st
	rot := r.rot
	cur := r.cur
	realm := r.realm
	bareModel := r.bareModel
	modelEcho := r.modelEcho
	clientIP := r.clientIP
	declaredTools := r.declaredTools
	reqHasImage := r.reqHasImage
	peek := r.peek
	sessKey := r.sessKey
	cacheKeyID := r.cacheKeyID
	msgCount := r.msgCount
	// 伪流式：先聚合、成功后再合成 SSE。断流/空完成发生在客户端零内容阶段，
	// 因此可以按账号轮转换号；聚合期间只写 SSE 注释帧保活。
	var pseudoResp map[string]any
	var pseudoQuotaPct int
	var pseudoQuotaReset time.Time
	pseudoQuotaOK := false
	if peek.Stream {
		st.status = http.StatusOK
		cont := newContinueReaderWithFloor(r.req.Context(), h.cfg.Upstream, acct, r.body, clientIP, r.chatMeta.ForAccount(acct.UID), rc,
			h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, r.hopTiming.Effort))
		cont.setUpstreamCallHook(rot.bumpUpstreamTryAsync)
		live := h.loadLive()
		cont.narrationOff = live.NarrationOff
		cont.toolOnlyOff = live.ToolOnlyOff
		cont.pseudo = true
		stats := newChatStatsReaderSince(cont, st.start)
		stopKeepalive := upstream.PseudoKeepalive(w, h.cfg.HeadKeepalive)
		var aerr error
		pseudoResp, aerr = upstream.Aggregate(stats)
		stopKeepalive()
		// 显式 Close，不 defer：伪流式失败会 continue 下一轮，defer 会把每个失败段的
		// fd 堆到函数返回才释放（现有流式分支能 defer 是因为它只尝试一次就 return）。
		cont.Close()
		if aerr != nil {
			r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
			// 调用方先走了（前置 CDN 回源超时、AsyncOpenAI 类客户端 timeout、用户点停止）：
			// 上游当时还在正常输出，网关也没出错——与同步路径同口径先判 ctx 再决定处置，
			// 不罚号、不换号（此前 fail() 在 ctx 判定之前，EdgeOne 15s 回源超时那类
			// 客户端中断会把账号记成失败）。
			if cerr := r.req.Context().Err(); cerr != nil {
				log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 调用方断开（%v），上游输出已丢弃",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, cerr)
				st.status = 499
				st.outcome = reqlog.OutcomeInterrupted
				return flowBreak
			}
			// 聚合被拒/解析失败不能当作「缓存形态可用」的证据。
			h.rescue.forget(r.rescueKeyOf())
			st.status = http.StatusServiceUnavailable
			st.outcome = reqlog.OutcomeStreamError
			r.lastErr = aerr
			// 流内业务/额度错误帧（HTTP 200 内嵌，见 upstream.StreamFrameError）：
			// 与同步路径同口径——请求级错误与账号无关（不罚号、不换号，回 400 + 上游原文），
			// 账号级错误才罚号换号；此前伪流式一律 fail()+换号，内容拦截/参数错误会把
			// 全池逐个罚一遍，最后只剩一个 503 no_healthy_account。
			var fe *upstream.StreamFrameError
			if errors.As(aerr, &fe) {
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
					log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: request-level error frame kind=%s payload=%s (not rotating)",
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
				log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: upstream error frame kind=%s payload=%s (rotating)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
				// 11140 风控限制与 HTTP / 首帧否决路径同口径：就地停手，
				// 不把下一个号也送进去。
				if h.noteRestriction(acct, kind, fe.Payload) {
					return flowBreak
				}
				if !rot.nextBackoff(r.req.Context()) {
					return flowBreak // ctx 取消：终止轮转（流内错误帧换号退避）
				}
				return flowContinue
			}
			// 非错误帧的聚合失败（断流 / 解析失败）：客户端零内容，罚号并换号。
			r.fail(acct.UID)
			log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 聚合失败（客户端零内容）换号: %s",
				logfmt.Label(acct.UID, acct.Nickname), bareModel, logfmt.Truncate(aerr.Error(), 200))
			if !rot.nextBackoff(r.req.Context()) {
				return flowBreak
			}
			return flowContinue
		}
		if upstream.EmptyCompletion(pseudoResp) {
			r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
			st.status = http.StatusServiceUnavailable
			st.outcome = reqlog.OutcomeStreamError
			r.lastErr = errors.New("empty upstream completion")
			r.fail(acct.UID)
			log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 空完成（零正文/零工具）换号",
				logfmt.Label(acct.UID, acct.Nickname), bareModel)
			if !rot.nextBackoff(r.req.Context()) {
				return flowBreak
			}
			return flowContinue
		}
		// 聚合期间 stats 看到的 usage.quota / thinking 与流式路径同口径；
		// quota 停车与下方成本记账合并为一次加锁（WB-08）。
		if _, pct, resetAt, ok := stats.Quota(); ok {
			pseudoQuotaPct, pseudoQuotaReset, pseudoQuotaOK = pct, resetAt, true
		}
		if n, ok := stats.Thinking(); ok {
			st.think = n
		}
		st.ttfb = stats.TTFB()
		// 聚合成功 = 这次尝试真的可用：清失败计数、清 11102 负缓存并把会话粘到该号
		// （流式路径靠 WithFirstFrameOK 做同一件事，非流式在分支入口做）。
		r.noteSuccess(acct)
	}
	resp := pseudoResp
	if !peek.Stream {
		var aerr error
		resp, aerr = upstream.Aggregate(rc)
		rc.Close()
		if aerr != nil {
			// 聚合被拒/解析失败不能当作「缓存形态可用」的证据。
			h.rescue.forget(r.rescueKeyOf())
			r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, r.attemptStarted, 0)
			// 调用方先走了（前置 CDN 回源超时、AsyncOpenAI 类客户端 timeout、用户点停止）：
			// 上游当时还在正常输出，网关也没出错。此前一律记 502 upstream_parse，把别人掐断
			// 报成上游故障——线上一天 11 次，全部恰好 total=15.0s、tok=-、do=1~3s（上游头已回、
			// 正文还在流），src 全是 43.174/43.175 的 EdgeOne 回源节点。
			// 实测（2026-10-29）：EdgeOne 回源默认 15s 超时，直连与非 EdgeOne 入口同请求 39.4s / 16.8s 均 200。
			// 499 = nginx 的 client closed request，与真 5xx 一眼可分；不写响应体（连接已关）。
			// 文案保留 err 原文（含 "context canceled"），错误汇总按「客户端中断/info」归类。
			if cerr := r.req.Context().Err(); cerr != nil {
				log.Printf("WARN: [server] sync acct=%s model=%s: 调用方断开（%v），上游输出已丢弃（CDN 回源超时常见于 EdgeOne 默认 15s）",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, cerr)
				st.status = 499
				st.outcome = reqlog.OutcomeInterrupted
				return flowReturn
			}
			// 流内业务/额度错误帧（HTTP 200 内嵌，见 upstream.StreamFrameError）：
			// 聚合体没有任何正文/推理/工具调用，客户端一个字节都没收到，这次尝试
			// 对客户端无痕——按首帧否决同口径处置账号并换号，而不是把 200 空成功
			// 写回去（修复前额度错误被静默吞掉，账号不罚也不换）。
			var fe *upstream.StreamFrameError
			if errors.As(aerr, &fe) {
				kind := fe.Kind()
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeStreamError
				if kind == upstream.ErrContentBlocked {
					h.rescue.forget(r.rescueKeyOf())
					r.rescueInvalidated = true
				}
				if _, requestLevel := requestErrorCodes[kind]; requestLevel {
					// 请求级错误与账号无关：只释放租约、不解绑会话，
					// 与 HTTP ≥400 / 首帧否决路径同口径。
					r.failKeepBinding(acct.UID)
				} else {
					r.fail(acct.UID)
				}
				if code, ok := requestErrorCodes[kind]; ok {
					log.Printf("WARN: [server] sync acct=%s model=%s: request-level error frame kind=%s payload=%s (not rotating)",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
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
				log.Printf("WARN: [server] sync acct=%s model=%s: upstream error frame kind=%s payload=%s (rotating)",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
				// 11140 风控限制与 HTTP / 首帧否决路径同口径：就地停手，
				// 不把下一个号也送进去。
				if h.noteRestriction(acct, kind, fe.Payload) {
					return flowBreak
				}
				if !rot.nextBackoff(r.req.Context()) {
					return flowBreak // ctx 取消：终止轮转（流内错误帧换号退避）
				}
				return flowContinue
			}
			// 上游流解析失败：客户端还没看到任何输出，回 502 并告知原因。
			// 与流式空流那条 WARN 对称——此前这条只写响应不落日志，运维侧只能看到
			// 一行 sync 502，无从判断是上游空体还是别的（同一失败在流式路径有 WARN）。
			log.Printf("WARN: [server] sync acct=%s model=%s: upstream parse failed: %v", logfmt.Label(acct.UID, acct.Nickname), bareModel, aerr)
			writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", aerr.Error())
			st.status = http.StatusBadGateway
			st.outcome = reqlog.OutcomeHTTPError
			return flowReturn
		}
	}
	// 空截断救援（见 starved.go）：额度被思考吃光、正文零字节。非流式这一侧
	// 没有 continueReader，救援在这里做——同预算关思考重发一次、重新聚合。
	// billUsage 救援重发成功时两次调用 usage 的纯求和（记账口径，与流式 continueReader.billed
	// 同理）：被丢弃的首个聚合体也是一次计费的上游调用。nil = 只有一次调用，按 resp 记。
	var billUsage map[string]any
	if aggregateStarved(resp) && bodyHasOutputLimit(r.body) {
		if rb, ok := starvedRetryBodyWithFloor(r.body, h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, r.hopTiming.Effort)); ok {
			if rc2, st2, _, e2 := r.chatStreamTry(acct, rb, clientIP, r.chatMeta, nil); e2 == nil && st2 < 400 && rc2 != nil {
				if resp2, e3 := upstream.Aggregate(rc2); e3 == nil {
					rc2.Close()
					// 客户端只收到救援这次的内容，看到的 usage 也只是这次的；记账两次相加。
					u1, _ := resp["usage"].(map[string]any)
					u2, _ := resp2["usage"].(map[string]any)
					if u1 != nil || u2 != nil {
						billUsage = sumUsage(sumUsage(nil, u1), u2)
					}
					resp = resp2
					log.Printf("INFO: [starved] non-stream acct=%s model=%s: 预算被思考吃光（正文 0B）→ 同额度关思考重发成功",
						logfmt.Label(acct.UID, acct.Nickname), bareModel)
				} else {
					rc2.Close()
					log.Printf("WARN: [starved] non-stream acct=%s model=%s: 重发聚合失败: %v",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, e3)
				}
			} else {
				if rc2 != nil {
					rc2.Close()
				}
				log.Printf("WARN: [starved] non-stream acct=%s model=%s: 关思考重发失败（status=%d err=%v）→ 保留原截断响应",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, st2, e2)
			}
		}
	}
	// 非流式路径不会经过 continueReader。浏览器完成控制标记如果被当成
	// 普通正文返回，Codex 会把回合直接判完成；这里做同样的单次续写保护。
	if marker := browserCompleteAggregateText(resp); marker != "" {
		declared, toolTurn := bodyToolShape(r.body)
		if declared || toolTurn {
			if rb, ok := browserCompleteRetryBody(r.body, resp,
				h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, r.hopTiming.Effort)); ok {
				if rc2, st2, _, e2 := r.chatStreamTry(acct, rb, clientIP, r.chatMeta, nil); e2 == nil && st2 < 400 && rc2 != nil {
					if resp2, e3 := upstream.Aggregate(rc2); e3 == nil {
						rc2.Close()
						u1, _ := resp["usage"].(map[string]any)
						u2, _ := resp2["usage"].(map[string]any)
						if u1 != nil || u2 != nil {
							billUsage = sumUsage(sumUsage(nil, u1), u2)
						}
						resp = resp2
						log.Printf("INFO: [browser-complete] non-stream acct=%s model=%s: 检测到独立浏览器完成控制标记 → 续写一次真正任务",
							logfmt.Label(acct.UID, acct.Nickname), bareModel)
					} else {
						rc2.Close()
						log.Printf("WARN: [browser-complete] non-stream acct=%s model=%s: 续写聚合失败: %v",
							logfmt.Label(acct.UID, acct.Nickname), bareModel, e3)
					}
				} else if rc2 != nil {
					rc2.Close()
					log.Printf("WARN: [browser-complete] non-stream acct=%s model=%s: 续写请求失败（status=%d err=%v）→ 保留原始响应",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, st2, e2)
				}
			}
		}
	}
	// 标记修复（非流式）：把正文里的原生工具调用标记还原成 message.tool_calls。
	// 只在「没有结构化 tool_calls」且「finish_reason 为 stop」时生效（见 dsml.go）；
	// 名单为空时走弱判定（tools 声明在中转环节丢失是常态）。
	// 响应身份还原（features.response_identity_restore，默认关）：把正文/思考里
	// 出站改写后的名字换回客户端期待的那个。放在工具标记修复之前——两件事互不
	// 影响，但还原是纯文本替换，先做能让后续日志看到最终文本。
	if h.cfg.Upstream != nil && h.cfg.Upstream.IdentityRestore.Load() {
		upstream.RestoreAggregatedIdentity(resp)
	}
	mrepair := upstream.RepairAggregatedResponse(resp, declaredTools, true)
	if mrepair.ResidueOnly() {
		// 与流式 IsOrphanMarkupError 同口径：上游只吐出整行孤立 DSML 闭标签，剥离后
		// 既无可见正文也无任何 tool_calls——非流式回 502 upstream_parse，记账照记、
		// 不罚账号（模型偶发长上下文幻觉，非账号故障）。
		ud := usageDeltaFromResponse(resp)
		credit, _, hasCredit := usageCreditTotal(resp)
		r.recordAttempt(acct.UID, ud, credit, hasCredit, r.attemptStarted, 0)
		if ud.HasCacheTokens {
			st.cacheHit, st.cacheMiss, st.hasCache = int(ud.CacheHitTokens), int(ud.CacheMissTokens), true
		}
		if hasCredit {
			st.credit = credit
			st.hasCredit = true
		}
		msg := "upstream returned orphan native tool call closing tag(s) without call body"
		log.Printf("WARN: [server] non-stream acct=%s model=%s: stripped %d orphan DSML closing tag line(s) with empty response (tool names known=%d)",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, mrepair.Residue(), len(declaredTools))
		writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", msg)
		st.status = http.StatusBadGateway
		st.outcome = reqlog.OutcomeHTTPError
		st.toks = completionTokens(resp)
		return flowReturn
	}
	if n := mrepair.Converted(); n > 0 {
		log.Printf("INFO: [server] non-stream model=%s: repaired %d native tool call(s) from assistant text (tool names known=%d)",
			bareModel, n, len(declaredTools))
	} else if m := mrepair.Seen(); m > 0 {
		log.Printf("WARN: [server] non-stream model=%s: saw %d native tool call block(s) but repaired none (tool names known=%d)",
			bareModel, m, len(declaredTools))
	} else if k := mrepair.Residue(); k > 0 {
		log.Printf("WARN: [server] non-stream acct=%s model=%s: stripped %d orphan DSML closing tag line(s) from assistant text (tool names known=%d)",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, k, len(declaredTools))
	}
	// issue #44 观测（非流式）：与流式同口径记下声明数与实际调用数。
	st.toolsDeclared = len(declaredTools)
	st.toolCalls = toolCallCount(resp)
	ud := usageDeltaFromResponse(resp)
	credit, total, hasCredit := usageCreditTotal(resp)
	if billUsage != nil {
		ud, credit, total, hasCredit = billedDelta(billUsage)
	}
	r.recordAttempt(acct.UID, ud, credit, hasCredit, r.attemptStarted, 0)
	// 模型名回显（issue #30，与流式 WithModelEcho 同语义）：聚合体的 model
	// 覆写回客户端原发名，严格校验客户端不当场报错。
	if modelEcho != "" {
		resp["model"] = modelEcho
	}
	r.learnRescue()
	if peek.Stream {
		if serr := upstream.SynthesizeStream(w, resp, upstream.WithModelEcho(modelEcho)); serr != nil {
			// 写失败基本是客户端已断开（CDN 回源超时/用户停止）；与流式路径同口径记 499。
			log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 合成 SSE 写出失败: %v",
				logfmt.Label(acct.UID, acct.Nickname), bareModel, serr)
			st.status = 499
			st.outcome = reqlog.OutcomeInterrupted
			return flowReturn
		}
	} else {
		writeJSON(w, http.StatusOK, resp)
	}
	st.status = http.StatusOK
	st.outcome = reqlog.OutcomeSuccess
	// 非流式（含伪流式聚合）同样要认异常终态：上游在聚合体里用 abort/error 收尾，
	// 此前这里无条件记 success（面板查不到失败请求，issue #432 / 上游 534f126）。
	st.finishReason = responseFinishReason(resp)
	if abnormalFinishReason(st.finishReason) {
		if r.req.Context().Err() != nil {
			st.outcome = reqlog.OutcomeInterrupted
		} else {
			st.outcome = reqlog.OutcomeStreamError
		}
	}
	st.toks = completionTokens(resp)
	if ud.HasCacheTokens {
		st.cacheHit, st.cacheMiss, st.hasCache = int(ud.CacheHitTokens), int(ud.CacheMissTokens), true
	}
	// WARN 信号（issue #92 同步）：与流式路径同口径（st.promptTokens 已由
	// recordAttempt 按本次观测填入）。
	served := attemptModel(r.curModel, bareModel, peek.Model)
	if st.hasCache {
		// 两处出口的参数必须完全一致，否则同一会话的流式/非流式交替会互相覆盖 prev。
		cacheMissWarn.noteCache(cacheObs{
			Model: served, UID: sessKey, Acct: acct.UID, ConvID: cacheKeyID, Msgs: msgCount,
			Prompt: st.promptTokens, Hit: int64(st.cacheHit), Miss: int64(st.cacheMiss),
		})
	}
	// 成本账本（非流式）：从聚合响应的 usage 取 credit 与 token 总数；与
	// 伪流式的 quota 停车合并为一次加锁（WB-08）。
	if hasCredit || pseudoQuotaOK {
		if hasCredit {
			st.credit, st.hasCredit = credit, true
		}
		acc := pool.AttemptAccounting{
			CostModel: served, HasCredit: hasCredit, Credit: credit, Tokens: total,
		}
		if pseudoQuotaOK {
			acc.QuotaModel, acc.QuotaPercent, acc.QuotaReset = r.curModel, pseudoQuotaPct, pseudoQuotaReset
		}
		h.cfg.Pool.ApplyAttemptAccounting(acct.UID, acc)
	}
	return flowReturn
}
