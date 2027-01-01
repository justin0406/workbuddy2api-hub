package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/prompt"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/session"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// prepare 入站准备：读请求体（安全上限）→ 大请求体图片整形 → bodyView 统一持有
// 形态扫描/派生/整树解析缓存 → JSON 校验与 peek → 模型别名/auto 兜底/域偏好/降级
// 模型初值 → 请求级统计对象与 head_keepalive 提交记录包装 → trace 绑定。
// 返回 false 表示已写出错误响应（或预算不足），调用方直接返回。
func (r *chatRun) prepare() bool {
	h := r.h
	// 客户端 IP 提取（按请求传递到 ChatStream，不透传时 upstream 侧忽略）；
	// 消除早年共享字段方案的并发交叉污染（issue：ClientIP 竞态）。
	r.clientIP = upstream.ExtractClientIP(r.req)
	// 请求体安全上限（server.max_payload_bytes）：超限回 413，其余读错误 400。
	// 不做「大请求预拦截」——紧上限曾因多图长会话被移除，见 bodylimit.go 文件头。
	body, berr := h.readBody(r.w, r.req)
	if berr != nil {
		h.writeBodyError(r.w, berr, false)
		return false
	}
	// 大请求体图片整形（默认关闭，见 shape.go）：客户端每轮重发全部 base64 图时，
	// 去重/限量/按字节预算丢最旧的图，避免这段会话每轮都撞上游请求体上限。
	// 图丢光仍超预算才回 413——那是真该由人开新会话，网关不再硬塞。
	if h.cfg.Shape.enabled() {
		shaped, sres := shapeChatBody(body, h.cfg.Shape)
		if sres.changed() {
			log.Printf("INFO: [server] shaped body: %d -> %d bytes, images %d -> %d (deduped=%d dropped=%d evicted=%d)",
				sres.BytesBefore, sres.BytesAfter, sres.ImagesBefore, sres.ImagesAfter,
				sres.Deduped, sres.Dropped, sres.Evicted)
		}
		if sres.OverBudget {
			writeOpenAIErrorHint(r.w, http.StatusRequestEntityTooLarge, "payload_too_large",
				fmt.Sprintf("request body is %d bytes even after dropping every image; the shaping budget is %d bytes (WB2A_SHAPE_MAX_BYTES) — start a new conversation or send fewer/smaller images", sres.BytesAfter, h.cfg.Shape.MaxBytes),
				"history accumulates on the client and is resent every turn; a new conversation resets it, and raising WB2A_SHAPE_MAX_BYTES widens the budget")
			return false
		}
		body = shaped
	}
	r.body = body
	// WB-23：请求级 bodyView 统一持有本次入站 body 的形态扫描/派生/整树解析缓存。
	r.bv = newBodyView(r.body)
	// 入站必须是 JSON。上游对畸形体只回「invalid character 'P' looking for beginning of
	// value」+ code 11101——从这句话看不出是谁把 body 发坏的，而网关此前会原样转发
	// （2026-11-27 真机实测：body 以 "POST " 开头也照转）。这里提前拦住，并把开头片段
	// 回给客户端：报的人一眼就能看到自己的客户端到底发了什么，不用等服务端抓包。
	//
	// 快路径：只读 stream/model 两个顶层字段，不整树解析（body 常 100~500KB）。
	// ChatPeek 内部已做一次整包 json.Valid；它 ok=false 时既可能是「形态歧义但合法」
	// 也可能是「坏 JSON」——只有后者才 400，前者回落整树解析。不再在外层先扫一遍
	// json.Valid（否则 300KB body 仅校验就被扫 2–4 遍）。
	if sc := r.bv.Scan(); sc.PeekOK {
		r.peek.Stream, r.peek.Model = sc.Stream, sc.Model
	} else {
		if !sc.Valid {
			trimmed := bytes.TrimSpace(bytes.TrimPrefix(r.body, []byte("\xef\xbb\xbf")))
			writeOpenAIError(r.w, http.StatusBadRequest, "invalid_request",
				fmt.Sprintf("request body is not valid JSON; it starts with %q", logfmt.Truncate(string(trimmed), 48)))
			return false
		}
		_ = json.Unmarshal(r.body, &r.peek)
	}
	// 顶层 model 改写收敛成「解析一次 obj → 改 → 最后 marshal 一次」：auto 兜底 /
	// 别名 / 每次降级原本各做一遍整树 Unmarshal + Marshal（body 常 100~500KB）。
	// 缓存按 body 切片身份失效：任何其它改写（提示词注入、11115 降额、aftertools…）
	// 换了 body，缓存自动作废并重新解析——绝不会拿旧 obj 序列化出去盖掉别人的修改。
	// WB-23：整树对象缓存统一由 bodyView 持有；model 改写与 prepareBody 共用同一次
	// 解析（flushBodyModel 的 Marshal 结果落回 bv.raw，对象缓存仍与 raw 同源）。
	//
	// 缓存告警的「按对话归因」需要一个跨轮可比的维度：消息条数。只多一次轻量解析
	// （不 unmarshal 成结构体，只数 messages 数组的元素个数），失败返回 0 时仅让
	// 「条数变少」那条归因分支失效，其余归因照常（见 logging.go 的 noteCache）。
	r.msgCount = r.bv.MsgCount()
	if strings.TrimSpace(r.peek.Model) == "" {
		// OpenAI-compatible clients sometimes omit model when only one model is
		// configured. Fall back to the upstream "auto" router instead of sending
		// an empty model id and turning a harmless omission into 400
		// model_unavailable. Requests that name a model are untouched.
		r.peek.Model = "auto"
		r.setBodyModel("auto")
		r.flushBodyModel()
	}
	// 会话上下文（面板「请求事件日志」展开看）：/messages 与 /responses 都先转成
	// chat 体再进来，所以这一处就覆盖三条入站协议。开关关时为零值 nil，不落盘。
	if h.loadLive().RecordContext {
		if tr := requestTraceFrom(r.req); tr != nil {
			tr.context = archiveContext(r.body)
		}
	}

	// 工具名名单：上游在没有 tools 的请求里会把工具调用吐成原生标记文本（见
	// upstream/dsml.go），修复层用它做严格判定。名单来自「本请求声明的 tools」与
	// 「会话历史里出现过的工具名」两个来源——实测 tools 声明会在中转环节丢失，
	// 只认前者会让修复层在最需要它的场景下失效。
	// 在提示词/模型名改写之前取（那些改写不动 tools / messages[].tool_calls 子树）。
	r.declaredTools = toolNamesIfPresentValidated(r.body)

	// realm 前缀解析（D6）：model 名可能带 "[realm:]" 前缀。剥出 realm + bareModel，
	// bareModel 用于选号/粘性/出站 body 重写（前缀是网关侧路由协议，上游只认裸名）。
	// 裸名 → ("cn", 原串)，CN 现状零回归。
	realm, bareModel := resolveModel(r.peek.Model)
	// bareFromClient 客户端原发名不带前缀：裸名域偏好（models.bare_realm，issue #320）
	// 只对这类请求生效——客户端明确点名 cn:/global: 的不改写（点名就是意图）。
	bareFromClient := bareModel == r.peek.Model
	// models.routes 是否命中（与上游 !routed 同口径）：规则明确改道的裸名请求不参与
	// 下方的「目标域无号回退到另一域」——规则命中即意图，不能被容量兜底改写。
	bareRouteHit := false
	if bareFromClient {
		_, bareRouteHit = h.modelRouteRealms(bareModel)
	}

	// models.aliases 映射（issue #30）：客户端名命中映射 → 出站/选号/effort 全部
	// 改用目标名，realm 也按目标重解析（别名值可带前缀跨域指向）。
	// 放在 hidden 检查**之前**：被映射到的目标仍受黑名单约束，别名不能绕过隐藏。
	// 出站 body 同步重写顶层 model（prepareBody 的 normalizeModelName 只剥前缀，
	// 不认识别名——名字必须在这里就换掉）。未命中 → body 一个字节不动（现状零回归）。
	// modelEcho 非空 = 本请求走了映射，响应侧（SSE 帧 / 聚合体）把 model 覆写回
	// 客户端原发名——严格校验「响应 model == 请求 model」的客户端不会当场报错。
	// routeModel = 选号/粘性/账本使用的模型名（映射后为真实名，可带 realm 前缀）。
	modelEcho := ""
	routeModel := r.peek.Model
	if aliasTarget, aliased := h.modelAlias(realm, bareModel); aliased && aliasTarget != "" {
		if obj, ok := r.modelObjOf(); ok {
			if cur, isStr := obj["model"].(string); isStr && cur == r.peek.Model {
				r.setBodyModel(aliasTarget)
				if r.flushBodyModel() {
					realm, bareModel = resolveModel(aliasTarget)
					modelEcho = r.peek.Model
					routeModel = aliasTarget
					log.Printf("INFO: [server] model alias applied: %s -> %s", r.peek.Model, aliasTarget)
				}
			}
		}
	}
	// 模型降级（pool.model_fallback）：curModel 是**本轮实际使用**的模型，初值 = 客户端
	// 请求的 bareModel；某账号在本轮模型上被 6004 模型级限流、且配置了等价模型时，
	// 本账号换用等价模型重试（curModel 改指向等价模型），随后重置回 bareModel。
	//
	// ⚠️ 为什么必须与 bareModel 分开：降级后二者指向**不同模型**，而它们要喂给不同用途 ——
	//   - **实际用途**（选号 / 出站 body 重写 / 用量与成本记账 / 提示语）→ curModel
	//   - **冷却记账**（applyErrorPolicy 的 6004 分支）→ 也是 curModel：6004 是**本次**
	//     出站的那个模型撞墙的，记到它名下才对；记 bareModel 会在多级降级时把「已经
	//     放弃的模型」反复记一遍、把真正被限流的等价模型当成健康（下一条请求立刻再撞
	//     一次 6004，限流页也把额度记在错模型上）。降级目标本身没被上游拒绝前不会被
	//     冷却——applyErrorPolicy 只在**收到错误之后**才调用。
	curModel := bareModel
	// 裸名域偏好（issue #320）：客户端发的是裸名、别名也没接管时，按
	// models.bare_realm 重选域。默认档（空/cn）bareRealmRoute 原样返回 cn，行为零变化；
	// 选出 global 时 realm 与粘性键都要跟上（见下方 stickyModel），出站 body 剥前缀后
	// 上游只认裸名，不受影响。别名接管的目标自带域指向，偏好不再介入。
	if bareFromClient && modelEcho == "" {
		realm = h.bareRealmRoute(bareModel)
	}
	// 别名接管的目标自带域指向（如 deepseek-v4-flash=cn:deepseek-v4.1-flash）时，
	// 若客户端原发裸名且目标域已无可用号，回退到另一域。这样 CN 全灭时托管搜索与
	// 主对话都能继续走健康的 global 号（与 auxiliaryRealms 同口径）；显式域前缀
	// 与 models.routes 规则命中不受影响（本仓 models.routes 由 bareRealmRoute 处理）。
	if bareFromClient && !bareRouteHit && h.cfg.GlobalEnabled && h.cfg.Pool != nil {
		if capCN, _ := h.cfg.Pool.CapacityForModel(curModel, realm); capCN == 0 {
			other := "global"
			if realm == "global" {
				other = "cn"
			}
			if capOther, _ := h.cfg.Pool.CapacityForModel(curModel, other); capOther > 0 {
				log.Printf("INFO: [server] domain fallback for bare model: %s (%s -> %s, no account in %s)",
					r.peek.Model, realm, other, realm)
				realm = other
				routeModel = other + ":" + bareModel
			}
		}
	}
	// 轮转状态集中到 rotateState（见 rotate_state.go）：已试账号 tried、已试降级
	// 目标 fallbackTried / activeFallbackTried、pinUID / paramInvalidRetryUID、
	// 先换号预算、上游尝试硬闸与退避序号都由 rot 持有。fallbackTried 按账号记录
	// 本请求**已试过的降级目标**，防 A→B→A 循环；key 为空串表示“还没选中账号”的
	// 预检查/无号 fallback 路径。
	rot := newRotateState(h.cfg.MaxRotate)
	modelRate := ""
	if h.cfg.Upstream != nil {
		modelRate = h.cfg.Upstream.ModelRate(realm, bareModel)
	}

	// 请求级统计：出口即打一行表格日志（任何路径都会走到）。
	// routeModel：映射请求显示真实路由名（别名 INFO 行已记录 客户端名 -> 真实名，
	// 两行合看即全链路；流水行与账本/上游口径一致，运维排查不用做心算翻译）。
	st := newChatStat(time.Now(), routeModel, r.peek.Stream, h.budget, h.callers)
	st.caller = callerOf(r.req) // per-key 额度归因：真实扣费按这个 key 记账
	// 等上游首帧期间向客户端补 SSE 注释帧（见 upstream/headkeepalive.go）：大上下文 TTFB
	// 可达 3~6 秒，而 StreamHint 首帧否决窗口内一个字节都不写，客户端会把它当
	// 「连接僵死」自行放弃（线上实测四次零内容中断全落在 3.46~4.09s）。
	// 心跳只在本账号上游已回 200 之后由 StreamHint 写（不能在选号之前起：一写就提交了
	// 200，之后的 429/503/400 与 Retry-After、X-Wb-Account 全部失效）。这里只套一层
	// 提交记录：心跳提交 200 后若首帧否决、换号又全部失败，末端错误由 writeOpenAIError*
	// 的「已提交」分支降级成协议内 error 帧。
	if h.cfg.HeadKeepalive > 0 && r.peek.Stream {
		r.w = &sseCommitWriter{ResponseWriter: r.w}
	}
	if tr := requestTraceFrom(r.req); tr != nil {
		tr.stat = st
		// 来源在 ServeHTTP 入口采集（此时才知道开关与请求头），此处转交给统计对象，
		// 让 stdout 流水行与归档事件共用同一份来源值，两处不会漂移。
		st.clientIP, st.userAgent = tr.clientIP, tr.userAgent
		// request_id 也要同步：此前只有 images 路径设过，chat 行因此永远缺
		// `rid= | out= | try= | credit= ` 这一段 —— 上游末帧 usage.credit（本次真实
		// 扣费）与付费/免费判断在流水里完全看不到，只能翻归档对 rid。
		st.requestID = tr.id
	}
	r.realm = realm
	r.bareModel = bareModel
	r.curModel = curModel
	r.routeModel = routeModel
	r.modelEcho = modelEcho
	r.modelRate = modelRate
	r.rot = rot
	r.st = st
	return true
}

// checkGates 本地闸：每 key 模型白名单 → 全局 allowed/hidden → 11140 风控暂停 →
// 模型限流映射的本地强制（hold 直接 429，degrade 走降级链）。任一拦截已写出响应
// 并设置统计口径，返回 false。
func (r *chatRun) checkGates() bool {
	h := r.h
	// 每 key 模型白名单：在全局白名单之前判，理由与它相反——这是「你这个 key 能看什么」，
	// 不是「网关有没有这个模型」。两条都要过，所以先后不影响结果，但先把 key 的越权
	// 拦掉能让全局白名单的拒绝计数只反映真·配置问题。
	if caller := callerOf(r.req); caller != "" && !h.callers.allowsModel(caller, r.realm, r.bareModel) {
		writeOpenAIError(r.w, http.StatusForbidden, "model_not_allowed",
			"model is not allowed for this API key")
		r.st.status = http.StatusForbidden
		r.st.outcome = reqlog.OutcomeHTTPError
		return false
	}

	// models.allowed 白名单（issue #68）：别名映射之后、黑名单检查之前——
	// 别名解析出的真实目标同样受检，不能绕过白名单（与 hidden 同一条不变量）。
	// 白名单外一律 400 拒绝，不打上游、不占选号；文案不区分「不存在」与
	// 「未在白名单」，避免枚举探测。
	if !h.allowedModel(r.realm, r.bareModel) {
		writeOpenAIErrorHint(r.w, http.StatusBadRequest, "model_unavailable",
			"model is not in the gateway allowlist, try another model", "")
		r.st.status = http.StatusBadRequest
		r.st.outcome = reqlog.OutcomeHTTPError
		return false
	}

	// models.hidden 黑名单：点名调用直接拒绝，不打上游、不占选号。
	// 与 /v1/models 的列表过滤对称（只藏列表不够，知道名字仍可硬调）。
	if h.hiddenModel(r.realm, r.bareModel) {
		writeOpenAIErrorHint(r.w, http.StatusBadRequest, "model_unavailable",
			"model is hidden by gateway configuration, try another model", "")
		r.st.status = http.StatusBadRequest
		r.st.outcome = reqlog.OutcomeHTTPError
		return false
	}

	// 11140 风控连坐暂停（restrict.go）：本域同一窗口里已经有多个账号被上游判「异常行为」，
	// 说明这轮扫荡是冲设备/出口来的。此时再拿账号去试只会扩大损失，直接快速失败。
	if d := h.restrict.remaining(r.realm); d > 0 {
		secs := int(d.Seconds() + 0.999)
		r.w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeOpenAIErrorHint(r.w, http.StatusServiceUnavailable, "account_restricted_hold",
			fmt.Sprintf("upstream restricted several accounts recently (403 / code 11140); dispatch paused for %ds to avoid further bans — do not rotate accounts or retry in a loop", secs),
			"wait for the restriction hold to expire or appeal to WorkBuddy; rotating accounts during a restriction wave gets more of them banned")
		r.st.status = http.StatusServiceUnavailable
		r.st.outcome = reqlog.OutcomeHTTPError
		return false
	}

	// 12153 短窗多号止损熔断（session_dead_gate.go）：同域刚连续多个号被上游吊销，
	// 拿到号也不再发请求（换号只会把剩余健康号逐个送走），503 + Retry-After 快速失败。
	if until, paused := h.sessionDead.paused(r.realm); paused {
		msg, hint, secs := sessionDeadCircuitError(until)
		r.w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeOpenAIErrorHint(r.w, http.StatusServiceUnavailable, sessionDeadCircuitCode, msg, hint)
		r.st.status = http.StatusServiceUnavailable
		r.st.outcome = reqlog.OutcomeHTTPError
		return false
	}

	// 模型限流映射的本地强制（model limits）：在选号之前按 (域, 模型) 的配额判一次，该拦就拦、
	// 该降就降。为什么不等到撞上游再靠 6004 兜底：本地已经知道超额时还发出去，白烧一次
	// 上游调用，还可能把账号推进冷却，反而更慢更贵。
	// tracker 为 nil（未装配）时整段跳过 —— 未启用该功能时行为逐字节不变。
	if tr := h.cfg.ModelLimits; tr != nil {
		if d := tr.Decide(r.realm, r.curModel); d.Action != "" {
			if row, ok := tr.RowOf(r.realm, r.curModel); ok {
				source := ratelimit.LimitSourceLocalHold
				switch d.Kind {
				case "tokens":
					source = ratelimit.LimitSourceLocalQuota
				case "pool_credit":
					source = ratelimit.LimitSourcePoolCredit
				}
				resetAt, _ := time.Parse(time.RFC3339, row.QuotaResetAt)
				tr.RecordLimitEvent(ratelimit.LimitEvent{
					At: time.Now(), Realm: r.realm, Model: r.curModel, Source: source,
					Scope:  ratelimit.LimitEventScopePool,
					Tokens: row.Pool.UsedTokens, Credits: row.Pool.UsedCredits,
					Requests: row.Usage.Requests, ResetAt: resetAt, Reason: d.Reason,
				})
			}
			switch d.Action {
			case ratelimit.ActionHold:
				msg := fmt.Sprintf("model %s hit its token/credit quota on realm %s", r.curModel, r.realm)
				if d.Reason != "" {
					msg = fmt.Sprintf("model %s hit its token/credit quota on realm %s: %s", r.curModel, r.realm, d.Reason)
				}
				// Retry-After：给客户端一个「最早什么时候有额度滚出窗口」的提示（近似值，
				// 口径见 internal/ratelimit/README.md）。不给重试时刻的 429 会让客户端按指数退避
				// 空转，不如直接告诉它窗口什么时候翻篇。
				if d.RetryAfterSec > 0 {
					r.w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSec))
				}
				writeOpenAIErrorHint(r.w, http.StatusTooManyRequests, "model_limit_hold", msg,
					"this is a local quota policy, not an upstream rate limit: retrying the same model keeps failing until the window rolls over; pick another model or ask the operator to raise the quota")
				r.st.status = http.StatusTooManyRequests
				r.st.outcome = reqlog.OutcomeHTTPError
				return false
			case ratelimit.ActionDegrade:
				// 降级目标仍要过白/黑名单：策略链是运维建议，禁用的是运维决定，后者更硬。
				//
				// 允许再降一级：配额是**按模型各算的**，目标模型自己也可能已经吃紧。
				// 不复查就往下走，等于「明知道目标也会超额还照样发出去」，本地限流就成了
				// 摆设。每换一次模型都重新判一次，最多降 modelLimitDegradeHops 级；
				// fallbackTried 保证不会在 A→B→A 之间打转。此处还没选中账号，用空 UID
				// 的预检查去重表。
				//
				// 这里**不**套 6004 的「全池额度冷却」门控：这条链是运维在面板上写下的
				// 显式意图（本地配额吃紧就换模型），跟上游有没有 6004 无关；套上去会让
				// 「本地配额超了但还没人撞过 6004」的部署彻底不降级，等于把这条链关掉。
				for hop := 0; hop < modelLimitDegradeHops; hop++ {
					if d.Target == "" || r.rot.activeFallbackTried[d.Target] ||
						!h.allowedModel(r.realm, d.Target) || h.hiddenModel(r.realm, d.Target) {
						break
					}
					log.Printf("model limit degrade: %s -> %s (realm %s): %s", r.curModel, d.Target, r.realm, d.Reason)
					r.applyFallback(d.Target)
					// 记下本轮实际用的模型：请求日志/归档要看到降级后的模型，
					// 否则日志里会写着原模型，排查时对不上。
					r.st.modelEff = r.curModel
					d = tr.Decide(r.realm, r.curModel)
					if d.Action != ratelimit.ActionDegrade {
						break
					}
				}
			}
		}
	}
	return true
}

// setup 请求级状态准备（本地闸之后、轮转循环之前）：会话键/粘性绑定 → 轮级聚合键
// → 提示词改写与内容抢救记忆 → 出站元信息（chatMeta）与会话头族。
func (r *chatRun) setup() {
	h := r.h
	// 会话粘性：从请求体提取会话键并解析绑定号（找不到/无效则 stickyUID 为空，走普通轮换）。
	// ExtractKey 与粘性开关解耦（issue #35 侧）：关闭粘性时会话头族的聚合主键仍按
	// 会话级（RequestIDForKey(sessKey)），不悄悄退化成轮级——提取本身与粘性无关。
	// 会话头优先：客户端（Hermes 等）压缩上下文后 system / 首条 user 会被改写，内容
	// 派生键随之漂移、压缩前后落到不同账号，上游前缀缓存整段 miss。显式声明的会话 ID
	// 不随压缩变化，是唯一的稳定来源；头存在时优先于 body 里的任何键。
	r.sessKey = r.bv.SessionKey(r.req.Header.Get(session.SessionHeader))
	// 台账的会话归集：同一场对话的多轮请求落到同一个哈希键（面板按它收时间线）。
	// 存哈希不存原值——body 里的 conversation_id 可能是客户端自选的任意串。
	if r.st != nil {
		r.st.session = session.LogKey(r.sessKey)
	}
	// 缓存槽会话段：sessKey 优先；sessKey 为空（典型是只发 user_id 的客户端，见
	// session.ExtractKey 的 anti-monopoly 闸）时用内容派生键——否则这些客户端的
	// prompt_cache_key 退化成每账号一个常量槽，同账号上多段对话互相覆盖前缀缓存
	// （issue #5：glm-5.3 大上下文周期性命中率掉到 0.2%）。
	r.cacheKeyID = r.sessKey
	if r.cacheKeyID == "" {
		r.cacheKeyID = r.bv.DeriveCacheKey()
	}
	// 账号粘性也认这个派生键：上游前缀缓存按账号隔离（cache_key 里掺 uid），
	// 账号一换就是全量 miss。只发 user_id 的客户端（ExtractKey 的 anti-monopoly
	// 闸返回空）此前每轮都被轮换到新号——实测同一份 3.6k body 连发两次，落两个
	// 不同账号、miss 3634/3634；带 conversation_id 或什么都不带时第二轮命中
	// 3456/3634（95%）。派生键是 system+首条 user 的内容哈希，天然是**对话级**
	// 而非用户级：同一用户的并行对话首条 user 不同 → 键不同 → 照旧分散，原契约
	// 想避免的「一个 user 全钉在同一号」不会发生；相对的是每条 8k 前缀从 0.02
	// credit 涨到 0.34（cache_key.go 实测，17×）。
	r.bindKey = r.sessKey
	if r.bindKey == "" {
		r.bindKey = r.cacheKeyID
	}
	// 超长请求不参与粘性绑定：超长 body 在长连接上更易断连，钉死同号会让重试重演
	// 失败（session.TooLongForStick 的注释里有取舍说明）。默认关闭（0 = 不限）。
	// 注意只跳过「粘性」，sessKey/bindKey 本身照常算出——请求头族的聚合键与
	// prompt_cache_key 仍需要会话身份。
	r.stickAllowed = !r.bv.TooLongForStick(h.cfg.StickyMaxMessages)
	// stickyModel 粘性分配用的模型名：裸名域偏好选出 global 时必须带上前缀——
	// 粘性闭包（realmAwareAvailableForModel）按模型名前缀分池，裸名会被解析成 cn
	// 而从 CN 集合里分配，和实际出站域不符，每个请求都会「解绑 → 重绑」空转。
	stickyModel := r.routeModel
	if r.realm == "global" && stickyModel == r.bareModel {
		stickyModel = "global:" + r.bareModel
	}
	r.stickyUID = ""
	// 到期积分优先清仓（硬路由）：仅当本次确实存在今日到期候选、选号会走硬路由时
	// 才绕过会话粘性；今日无候选时会回退普通加权/策略路由，粘性照常解析/生效
	// （不再因为开关开启就全程禁用粘性）。请求成功仍照常 Bind（粘性跟随最终成功号），
	// 硬路由结束后可直接接回最近暖号。
	if r.stickAllowed && h.cfg.Session != nil && r.bindKey != "" && !h.cfg.Pool.HasExpiringFirstCandidate(r.curModel, r.realm) {
		// 按模型解析：绑定号在**当前模型**被 6004 限额时视为不可用 → 重新分配，
		// 而不是钉在限额号上反复失败（"限额后换不动号"的正解）。
		// 用 routeModel 而非 peek.Model（issue #30）：映射后必须按真实模型的
		// 可用性口径判绑定，别名名不在任何账本里。
		if uid, ok := h.cfg.Session.ResolveForModel(r.bindKey, stickyModel); ok {
			r.stickyUID = uid
		}
	}

	// 轮级聚合键：按 body 里最后一条 user 消息派生（同轮内所有上游调用同键，
	// 换 user 消息换键）。#170 起带会话键的客户端也统一走轮级（对齐官方桌面 CLI
	// 的 X-Conversation-Request-ID 轮级语义——TraceStartHook 每次 USER_PROMPT_SUBMIT
	// 清空重生成），故不再限 sessKey=="" 才计算；sessKey 由下方派生处以复合键方式
	// 入键（防不同会话同轮文本互撞）。
	// 必须在下方 prompt.Rewrite 之前取——改写会动 messages 内容，之后取会让键漂移。
	turnKey := r.bv.TurnKey()

	// gateway_hint 判定所需的请求形态（image_url part）：在改写前取（与 turnKey
	// 同理）。11133「模型不支持图片」指向的前提。
	r.reqHasImage = imagePartIfPresentValidated(r.body)

	// 内容抢救记忆表（替代旧的进程级 degradeGate，issue #270）：旧实现一旦有客户端触发
	// 降级，全局所有客户端下一请求都被改写（拆句/搬家/替换），误伤完全无关的请求；且降级
	// 三层与换号共用 MaxRotate 名额，默认 3 次里装不下全部四形态。现在只记「哪条输入 +
	// 哪几步抢救成功过」，不同输入互不影响，抢救额外占 3 次预算、不挤占换号名额。
	//
	// key 要整段解码 body，只在真用得上时才算：表空（绝大多数请求从没撞过墙）就免掉这次
	// 全量解析。key 必须落在改写前的原文上（改写后哈希对不上查表值）。
	r.origBody, r.rescueModel = r.body, r.curModel
	// 系统提示词改写（出站前、轮转前；每个请求一次）。
	//   - custom：用自有提示词替换客户端 system/developer（从源头消灭 system 指纹误报）。
	//   - append：开头连续 system/developer 块后插自有提示词，既有消息逐字不动
	//     （客户端项目规范/工具约定与网关提示词并用，issue #129）。
	//   - passthrough：透传客户端原始 system。
	// 轮转前的 model 改写（auto 兜底 / 别名）先落到 body：后面的提示词改写要在
	// 已改写的 body 上做，且它们的产物会让缓存失效——先落一次只 marshal 一遍。
	r.flushBodyModel()
	// WB-03：prompt 改写并入出站 prepareBody 的同一次 map 解析（chatMeta.PromptTransform），
	// 这里不再整树往返一次。rescue 记忆表非空、或请求中途触发 rescue 阶梯时需要在
	// body 字节上改写，先 materialize 提示词改写再走旧路径（顺序与旧实现一致）。
	r.promptDeferred = h.rescue.empty()
	if !r.promptDeferred {
		r.body = r.setBody(r.applyPromptBody(r.body))
	}
	// 命中记忆条目：按记录的步骤序列**原序**重放（先拆后搬 ≠ 直接搬原文，顺序不能换）。
	if !h.rescue.empty() {
		for _, step := range h.rescue.lookup(r.rescueKeyOf(), time.Now()) {
			if transformed, ok := applyRescueStep(r.body, step); ok {
				r.body = r.setBody(transformed)
				r.rescueSteps = append(r.rescueSteps, step)
				r.rescueStage = step
			}
		}
	}
	if len(r.rescueSteps) > 0 {
		r.rescueAttempts = 1
		r.rescueRemembered = true
		log.Printf("content rescue: replaying confirmed stage=%d", r.rescueStage)
	}

	// outbound model 名由 upstream.prepareBody 在同一次 JSON 解析里剥成裸名
	// （realm 前缀是网关侧路由协议，上游不认前缀）。这里不再提前做整段
	// parse+marshal，body 保留客户端原始模型名供日志/续写帧使用。

	// 会话头族（issue #35）：后台按 X-Conversation-Request-ID（对话轮级）聚合请求，
	// 官方客户端一次 user send 内所有 tool call/重试/换号复用同一个 ID。此处**轮转
	// 循环外**生成一次，循环内每次出站原样复用 → 换号/重试/降级全部同 ID，后台不再
	// 碎片化（此前网关一个都不发，上游按 HTTP 请求逐条记账，同一对话几十上百个
	// RequestID）。
	//   - conversationID：body 提取（透传客户端原值，缺省空串——不伪造）；
	//   - conversationRequestID：入站 X-Conversation-Request-ID 透传优先，否则按
	//     粘性 key 进程内稳定生成；粘性 key 也空时走轮级兜底（TurnKey/TurnRequestID），
	//     无 user 消息时退化成本请求级随机——轮转内捕获一次即共享；
	//   - messageID 在 ChatHeaders 内每条消息生成（消息级独立，无需外部可见）。
	// conversationID：body 提取（透传客户端原值，缺省空串——不伪造）；
	// CacheKeyID：网关派生的粘性会话键，仅用于 prompt_cache_key 的会话段（无
	// conversation_id 的客户端也能各占一个前缀缓存槽，不再全账号共用一个）。
	r.chatMeta = upstream.ChatMeta{
		ConversationID: r.bv.ConversationID(),
		CacheKeyID:     r.cacheKeyID,
	}
	if v := r.req.Header.Get("X-Conversation-Request-ID"); v != "" {
		r.chatMeta.ConversationRequestID = v
	} else if turnKey != "" && r.sessKey != "" {
		// 轮级复合键：sessKey 入键防跨会话同轮文本互撞（#170 统一轮级）。
		r.chatMeta.ConversationRequestID = session.TurnRequestID(r.sessKey + ":" + turnKey)
	} else if turnKey != "" {
		// 无会话键客户端：纯轮级键（既有兜底语义不变，存量会话键值零漂移）。
		r.chatMeta.ConversationRequestID = session.TurnRequestID(turnKey)
	} else if r.sessKey != "" {
		// 残留空态兜底（无 user 消息/无可签名内容）：会话级聚合，好于请求级随机。
		r.chatMeta.ConversationRequestID = session.RequestIDForKey(r.sessKey)
	} else {
		// 无会话键也无轮级键：请求级随机（轮转内捕获一次即共享）。
		r.chatMeta.ConversationRequestID = session.TurnRequestID("")
	}
	r.chatMeta.TraceID = r.req.Header.Get("X-Trace-ID")
	// X-Root-Request-ID：真机语义是「会话根请求 ID」（整会话复用），不是轮级聚合主键。
	// 网关的会话级稳定值就是 sessKey 派生的 ID —— 有粘性会话键时用它当根，
	// 否则留空（injectConversationHeaders 回落轮级值，头不丢）。
	if r.sessKey != "" {
		r.chatMeta.RootRequestID = session.RequestIDForKey("root:" + r.sessKey)
	}
	// WB-17：请求级出站体 memo（同账号同 body 的重试/重开复用 prepareBody+gzip）。
	r.chatMeta.Memo = &upstream.PreparedBodyMemo{}
	// WB-23：把 bodyView 懒解析的整树对象交给 prepareBody（memo miss 时取用），
	// 省掉出站前对同一份 body 的第二次整树 Unmarshal。
	r.chatMeta.BodyObj = &upstream.BodyObjProvider{Take: r.bv.TakeObj}
	// WB-03：未走 body 级提示词改写时，把改写钩子挂到 ChatMeta，由出站 prepareBody
	// 在同一次 map 解析里应用（续写段与普通尝试同口径，均基于未改写的 body 派生）。
	if r.promptDeferred {
		pt := upstream.PromptTransform(func(obj map[string]any) {
			prompt.ApplyOutboundObj(obj, h.cfg.PromptMode, h.cfg.PromptText)
		})
		r.chatMeta.PromptTransform = &pt
	}
}
