package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

func onlyInFlightFull(n pool.NoPick) bool {
	return n.InFlightFull > 0 && n.Healthy == 0 && n.Cooling == 0 && n.Paused == 0 &&
		n.Disabled == 0 && n.RulesBlocked == 0 && n.Reserve == 0 && n.Floor == 0
}

// modelBlockIsTransient 判断模型级冷却的原因是「暂时忙/被限流」还是「确定性拒绝」。
//
// 依据是写冷却时存下的 Reason 原文（pool.CooldownModelBusy / CooldownSoftForModel
// 写入，来源就是上游 body）：
//   - 瞬时（可重试）：14003「模型繁忙」、6004「模型限流」；
//   - 确定性（换模型才有效）：11102「该后端无此模型」、11158「号型不允许」。
//
// 6004/6000 的用量配额在调用点已先被 modelBlockAllQuota 判成不可重试，这里保留
// 6004 标记只作兜底（如 6004 与 11102 混锁）。
//
// 两者此前都回 400 model_unavailable，等于把高峰期的一次忙判成「模型永久不可用」，
// 客户端据此不重试——官方客户端同一时刻还在 /v2/chat/queue/status 排队（issue #24）。
func modelBlockIsTransient(reason string) bool {
	s := strings.ToLower(reason)
	if s == "" {
		return false
	}
	for _, marker := range []string{"14003", "6004", "model busy", "model rate limit", "rate limit"} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// modelBlockAllSoftRate 将普通模型限流与模型不存在、无权限和瞬时繁忙区分。
func modelBlockAllSoftRate(blk pool.ModelBlockStatus) bool {
	if !blk.Blocked || len(blk.Reasons) == 0 {
		return false
	}
	for _, reason := range blk.Reasons {
		if !strings.HasPrefix(reason, "429 model rate limit") &&
			(!upstream.IsModelRateLimit(reason) || upstream.IsModelBusy(reason)) {
			return false
		}
	}
	return true
}

// quotaWindowNotRetryableAfter 是「这一轮对话等不到」的门槛：剩余不足 10 分钟的
// 窗口按普通可重试处理——客户端睡一会儿就能继续，标 retryable:false 反而会让它
// 放弃本可恢复的那一轮。
const quotaWindowNotRetryableAfter = 10 * time.Minute

// modelQuotaWindowFields 组装「长时间额度窗口」的结构化字段：reset_at 是最早解封
// 时刻（Unix 秒，与上游 unavailable_pool 同口径）；notRetryable 时另带 retryable:false。
//
// retryable:false 只给「我们自己按窗口百分比停的车」（modelBlockAllWindowQuota）：
// 那是这个模型的额度真的到顶、只能等窗口过去。上游 6000/6004 是模型级限流，换模型
// 就能继续跑，标成不可重试会把客户端整轮打死——它们只带 reset_at，重试语义交给
// 429 本身（codebuddy CLI 对 6004 本来就不在重试白名单里）。
//
// Until 零值（上游没给重置时刻）或剩余不足 quotaWindowNotRetryableAfter 时返回 nil：
// 宁可让客户端按普通可重试处理，也不谎报一个它其实等得到的窗口。
func modelQuotaWindowFields(until time.Time, notRetryable bool) map[string]any {
	if until.IsZero() || time.Until(until) <= quotaWindowNotRetryableAfter {
		return nil
	}
	fields := map[string]any{"reset_at": until.Unix()}
	if notRetryable {
		fields["retryable"] = false
	}
	return fields
}

// modelBlockAllWindowQuota 报告「全池该模型被挡」是否清一色是 pool.NoteModelQuota 提前
// 停的车（Reason 带 QuotaWindowReasonPrefix）。与 modelBlockAllQuota 分开是因为那个
// 函数认的是上游业务码原文；我们自己的停车没有上游 code，只能靠自己的前缀识别。
func modelBlockAllWindowQuota(blk pool.ModelBlockStatus) bool {
	if !blk.Blocked || len(blk.Reasons) == 0 {
		return false
	}
	for _, r := range blk.Reasons {
		if !strings.HasPrefix(r, pool.QuotaWindowReasonPrefix) {
			return false
		}
	}
	return true
}

// modelBlockAllQuota 报告「全池该模型被挡」是否清一色是「用量配额」型：上游 6004/6000
// 明说用量已超出频率限制、将在某时刻重置。这类锁在重置前重试必然同样失败，客户端
// 该立刻报错（换模型/等额度），而不是像 14003 那样等着重试。
//
// 判据复用 upstream 既有分类：IsModelRateLimit 命中 6004/14003/6000，IsModelBusy
// 只认 14003——「是模型级限流、但不是瞬时繁忙」即用量配额。锁因不是上游原文
// （如本地标记串）时不认，保持旧的兜底行为。
func modelBlockAllQuota(blk pool.ModelBlockStatus) bool {
	if !blk.Blocked || len(blk.Reasons) == 0 {
		return false
	}
	for _, r := range blk.Reasons {
		if !upstream.IsModelRateLimit(r) || upstream.IsModelBusy(r) {
			return false
		}
	}
	return true
}

// modelQuotaCode 返回锁因里的用量配额业务码：6000（kimi 系「用量频率限制」，
// 带换模型提示）与 6004（「使用量已超出频率限制」）同族不同码，按原文区分。
// 两者都是 modelBlockAllQuota 认可的形态，识别不到时按 6004 兜底。
func modelQuotaCode(reason string) int {
	if upstream.HasCodeMarker(reason, "6000") {
		return 6000
	}
	return 6004
}

// tokensPerSecond 计算吐字速率（token/s），返回 (速率, 是否有意义)。（吸收上游 8b18ab8）
//
// 分母用「生成耗时」= 端到端耗时 - 首 token 等待（TTFB），不是端到端耗时。
//
// 为什么要减：不减的话，首 token 等待越长、报告速率被压得越低。同一模型换个
// 上游或网络，TTFB 从 0.3s 涨到 2s，速率能凭空掉一半——读起来像"模型变慢了"，
// 其实只是排队久了（issue #34，维护者也确认速率计算没减首 token 到达时间）。
//
// ttfb<=0 表示没有观测：非流式回复天然没有「首个 data 帧」（日志里那一列记的是
// "-"），也因此拿不到「生成段」。此时**不报速率**（ok=false）：总时长里混着预填
// （实测 RikkaHub 那种 35 万 token 提示、60 个输出 token 的请求，端到端口径只有
// 16~90 tok/s，读起来像模型慢，其实全是在处理提示）。不报比报一个不可比的数诚实。
//
// 同理，ttfb 不小于总耗时时（时钟粒度、或 TTFB 落在计时终点之后）退回端到端耗时，
// 避免零/负分母。token 数为负哨兵值（-1 = 观测缺失）时返回 false。
//
// 扣除后不足 minGenWindow 也退回端到端（吸收上游 e05edb7，issue #127）：ttfb 量的是
// 「首个 SSE 帧到达」，当上游把整个响应攒到最后一次性下发（假流式/中间层攒批刷新——
// 首帧与末帧几乎同时到）时，total−ttfb 只剩几毫秒，拿它当分母会把几百 token 除成
// 上万 tok/s 的幻数。这种形态下「生成时长」根本不可测，诚实的分母只有端到端。
//
// 用量账本（handler）与控制台流水行（logging.go）都走这一个函数：两处各算一遍时
// 口径漂移过一次（流水行漏扣 TTFB、与面板数字对不上），共用是防再次分叉的唯一办法。
func tokensPerSecond(completionTokens int64, total, ttfb time.Duration) (float64, bool) {
	if completionTokens < 0 || total <= 0 || ttfb <= 0 {
		return 0, false
	}
	gen := total
	if g := total - ttfb; g >= minGenWindow {
		rate := float64(completionTokens) / g.Seconds()
		// 可信度守卫（吸收上游 PR #446，issue #445）：速率或 TTFB/生成窗口比超出
		// 合理范围 → 长 TTFB 后一次回吐的窗口不代表真实生成段，退回端到端分母。
		if ttfb <= maxTTFBGenRatio*g && rate <= maxPlausibleTPS {
			gen = g
		}
	}
	return float64(completionTokens) / gen.Seconds(), true
}

// minGenWindow 可信生成窗口的下限：扣除 TTFB 后剩余窗口不足该值即视为「生成时长
// 不可测」，退回端到端耗时（见 tokensPerSecond 注释，issue #127）。真流式下首帧到
// 末帧通常铺满剩余窗口，200ms 远低于正常生成时长，不影响真实快速输出（缓存命中后的
// 爆发）被如实报告。
const minGenWindow = 200 * time.Millisecond

// 生成窗口可信度上限（issue #445）：正常样本峰顶约 500 tok/s，攒批回吐多在
// 850+ tok/s 或 TTFB 为窗口 10–200 倍；600 tok/s 与 20 倍给真实输出留足余量。
const (
	maxPlausibleTPS = 600.0
	maxTTFBGenRatio = 20
)

// promptTooLongMessage 11115 透传 message：上游 body 原文（含真实 token 数/
// 上限值/requestId，客户端自行排查）；空 body 兜底为可读分类短文案（不编造原文）。
func promptTooLongMessage(body string) string {
	if strings.TrimSpace(body) == "" {
		return "prompt is too long"
	}
	return body
}

// billedDelta 把一份记账口径的 usage（多次上游调用的纯求和；nil = 没有观测）转成记账入参，
// 与非流式聚合体同一套解析与合法性闸门。
func billedDelta(u map[string]any) (delta pool.TokenUsageDelta, credit float64, total int, hasCredit bool) {
	if u == nil {
		return
	}
	resp := map[string]any{"usage": u}
	credit, total, hasCredit = usageCreditTotal(resp)
	return usageDeltaFromResponse(resp), credit, total, hasCredit
}

// usageCreditTotal 从聚合响应取 usage.credit 与 total_tokens（成本台账非流式入口）。
// 任一字段缺失/非法 → ok=false（不记录）。移植上游 PR #104。
func usageCreditTotal(resp map[string]any) (credit float64, total int, ok bool) {
	usage, _ := resp["usage"].(map[string]any)
	if usage == nil {
		return 0, 0, false
	}
	c, hasCredit := usage["credit"].(float64)
	t, hasTotal := usage["total_tokens"].(float64)
	parsedTotal, validTotal := parseUsageTotalTokens(t)
	if !validTotal {
		return 0, 0, false
	}
	if !validUsageCost(c, hasCredit, parsedTotal, hasTotal) {
		return 0, 0, false
	}
	return c, parsedTotal, true
}

// validUsageCredit 只接受「显式存在、有限、非负」的 credit：0 合法（= 上游确认免费）。
func validUsageCredit(credit float64, present bool) bool {
	return present && !math.IsNaN(credit) && !math.IsInf(credit, 0) && credit >= 0
}

// parseUsageTotalTokens 只接受落在 int 范围的有限正整数（小数/越界/NaN 一律拒绝）。
func parseUsageTotalTokens(total float64) (int, bool) {
	if math.IsNaN(total) || math.IsInf(total, 0) || total <= 0 || math.Trunc(total) != total {
		return 0, false
	}
	// 越界判定必须在 int 转换之前用 float 比较：arm64 的 float→int 越界转换饱和
	// （2^63 变成 MaxInt64），下面 float64(parsed) 的反向校验会被舍入等价骗过，
	// 越界入参被放行（x86 上绕回负数能被 parsed<=0 拦住，故 Linux CI 复现不了，
	// out_of_range_total 用例在 Apple Silicon 上必红）。token 数永远不会逼近 2^63，
	// 前置拒绝零误伤。
	if total >= float64(math.MaxInt64) {
		return 0, false
	}
	parsed := int(total)
	if parsed <= 0 || float64(parsed) != total {
		return 0, false
	}
	return parsed, true
}

// validUsageCost 计费闸门（流式与聚合共用）：credit 合法且 total 为有效正整数。
func validUsageCost(credit float64, hasCredit bool, total int, hasTotal bool) bool {
	return validUsageCredit(credit, hasCredit) && hasTotal && total > 0
}

// rotateBackoff 轮转间指数退避 + 抖动（WAF 403 修复 P0-2）：第 i 次轮转失败
// （continue 换号前）等待 backoffAfter(i)（500ms·2^i 封顶 8s，±25% 抖动），
// ctx 取消（客户端断连/优雅停机）返回 false——调用方立即终止轮转（客户端已走，
// 换号重试无意义）。退避是「换号前歇一下」让上游频控窗口滑过；正常单号请求
// （首次成功）不经过本函数，零开销。
func rotateBackoff(i int, ctx context.Context) bool {
	d := backoffAfter(i)
	if d <= 0 {
		return ctx.Err() == nil
	}
	if !sleepCtx(ctx, d) {
		log.Printf("WARN: [server] rotate backoff aborted: ctx cancelled")
		return false
	}
	return true
}

// egressKey 这次传输层失败该记到哪个出口上。
//
// 键 = "direct:" + 域：cn 与 global 是不同的上游域名与网络环境，共用一条阶梯会让
// 一个域的抖动压住另一个域刚恢复的那几秒。经代理的失败走不到这里（proxypool.Error
// 在上游分支已终止轮转），所以不需要节点身份；真要按节点分级，应取
// proxypool.Error.ProxyID，而不是在账号上猜。
func egressKey(a *auth.Auth) string {
	realm := "cn"
	if a != nil && a.Realm() != "" {
		realm = a.Realm()
	}
	return "direct:" + realm
}

// requestErrorCodes 请求级上游错误 → 400 的 error.code：错在请求本身，同一 body 换任何账号
// 都是同一个拒绝，回 503 会被中转站当成可重试。首帧 error 帧的即刻 400 与托管工具探测的
// 止损共用这张表；码值与轮转循环里 HTTP ≥400 分支的即刻 400 一致。
var requestErrorCodes = map[upstream.ErrKind]string{
	upstream.ErrContentBlocked:    "content_blocked",
	upstream.ErrPromptTooLong:     "prompt_too_long",
	upstream.ErrImageInvalid:      "image_invalid",
	upstream.ErrToolMismatch:      "tool_call_mismatch",
	upstream.ErrBadParams:         "bad_params",
	upstream.ErrModelParamInvalid: "model_param_invalid",
	upstream.ErrEmptyContent:      "empty_content",
	upstream.ErrModelMissing:      "model_unavailable",
}

// applyErrorPolicy 按错误分类对账号施加冷却/禁用/熔断策略（最终版状态机）。
// kind 是唯一权威分类（来自 upstream.Classify / ChatStreamContext 的 *Error 信封），
// 此处不再按原始 status 二次判断。仅在 chatCompletions 轮转循环内调用：内容拦截
// 会立即 400 返回，其余种类 continue 换号（continue 前由 rotateBackoff 退避）。
//
// 十条路径，各司其职：
//   - ErrHardCredit → CooldownUntilTomorrow4AM：即时硬冷却到次日 04:00（等签到恢复）。
//   - ErrSoftRate → 聊天限流均按模型隔离；优先对齐上游重置墙钟，无时间才走有界退避。冷却时长优先采信
//     Retry-After 头（uerr.RetryAfter，body 文案墙钟之外的头形态来源）。
//   - ErrWafBlock → 账号级软冷却：**不 Disable**——WAF 403 是 IP/指纹维频控信号，
//     罚过即走、到期自愈。时长优先 Retry-After 头；缺失按 wafCooldownBase(60s)
//     起 · softStreak 指数、封顶 soft_rate_max 的既有 CooldownSoftRate 有界退避。
//     基数经 jitterDur 抖动（防多账号同相位冷却到期再聚团）。
//   - ErrNotFound → Cooldown(CoolSoft, notFoundCooldown 固定 60s)：短冷却防雪崩。
//   - ErrSessionDead → 分层处置：明确 revoked/invalid_grant 铁证 → Disable；
//     网关 HTML 401 与非明确文案的 12153 → 先 refresh 求证 + 软退避，不再一击禁用。
//   - ErrContentBlocked → 不罚账号；passthrough 首遇触发降级重试，最终仍拦则回 400。
//   - ErrPromptTooLong → 11115：请求的问题不是账号的问题。零动作（不冷却/不熔断/
//     不 NoteError、不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrImageInvalid → 图片格式/数据无效：请求的问题不是账号的问题（同一 body
//     换任何号都会得到相同的解析错误）。零动作（不冷却/不熔断/不 NoteError、
//     不喂连败），chatCompletions 已直接透传原文返回不轮转。
//   - ErrBadParams → 11101：不罚账号，且与 ErrPromptTooLong/ErrImageInvalid 同待遇：
//     不冷却/不熔断/不 NoteError/不喂连败；换号必然同样失败，故 chatCompletions
//     在轮转循环内即刻 400 透传上游原文终止（吸收上游 fd5c5a6）。
//   - ErrModelParamInvalid → 11133：同上（请求级），零动作 + 循环内即刻 400 终止。
//   - ErrModelMissing → 零动作：11102/14401「该模型 id 上游不存在」是模型级（换遍全池同一句），
//     循环内即刻 400 终止。
//   - ErrModelBlocked → BlockModelBackoff：(账号, 模型) 11158 负缓存避让（换到有权限的号仍可成功）。
//   - ErrServer → NoteError：喂单一连续失败计数器 fails + 累计错误 errTotal，
//     达到 breakerThreshold 触发熔断（指数退避）。
//   - 其他（default：ErrClient/ErrNone）→ 只换号不罚（防雪崩），不喂熔断；ErrClient
//     额外喂连败计数（NoteFailures，issue #114）：未知 4xx 连败 N 次临时出池。
//
// body 仅在 ErrSoftRate/ErrAccountFault 分支用于解析重置时间/分野；model 为请求
// 携带的模型名。uerr 是 ChatStreamContext 返回的分类信封（可携带 RetryAfter）；
// 零值/防御路径下为 nil，冷却时长回落既有计算。
//
// 11140 账号限制的「停止换号 + 连坐计数」不在这里：由调用方随后调 noteRestriction（见 restrict.go）。
// recordUpstreamLimitEvent 把一次真实的 6004/429 命中冻结成账本事件。
// 事件里的 token/积分是本地窗口账本在触发时刻的累计，不是上游内部计数器：
// 6004 响应通常没有 usage，这次失败请求本身也不能当成一次成功 token 消耗。
func (h *Handler) recordUpstreamLimitEvent(realm, uid, model, source string, code int, body string, resetAt time.Time) {
	if h == nil || h.cfg.ModelLimits == nil {
		return
	}
	snap := h.cfg.ModelLimits.UsageSnapshot(realm, uid, model)
	h.cfg.ModelLimits.RecordLimitEvent(ratelimit.LimitEvent{
		At: time.Now(), Realm: realm, UID: uid, Model: model, Source: source,
		Scope:  ratelimit.LimitEventScopeAccount,
		Tokens: snap.Tokens, Credits: snap.Credits, CreditSamples: snap.CreditSamples,
		Requests: snap.Requests, UpstreamCode: code, ResetAt: resetAt, Reason: body,
		RequestID: rateLimitRequestID(body),
	})
}

// rateLimitRequestID 只从结构化 requestId 字段取值；错误体里的其它数字
// （例如 request_id 中恰好含 6004）不能被当成业务 code。
func rateLimitRequestID(body string) string {
	var env struct {
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal([]byte(body), &env) == nil {
		return strings.TrimSpace(env.RequestID)
	}
	return ""
}

func (h *Handler) applyErrorPolicy(uid string, kind upstream.ErrKind, body, model string, uerr *upstream.Error) {
	switch kind {
	case upstream.ErrHardCredit:
		// 402 + 余额关键词即积分耗尽：同步冷却到次日 04:00（签到任务 09/21 点恢复），
		// 不需要异步核查（冗余）。立即换号。
		h.cfg.Pool.CooldownUntilTomorrow4AM(uid, "余额不足")
	case upstream.ErrSoftRate:
		// 聊天限流按账号+模型隔离，无模型上下文时仍由池退回账号级冷却。
		_, model = upstream.SplitRealmPrefix(model)
		// 统一对齐上游重置时间：只要 body 带「将在 … 重置」，就精确冷却到该墙钟、绝不
		// 指数堆加。
		//   - 模型级（6004 / 14003）→ CooldownSoftForModel：写 modelCooldowns[model]，
		//     切模型豁免。**无论有没有解析时间都走这条**——模型忙不是账号坏，按账号冷却
		//     会把一个模型的抖动放大成整池停摆（实测同号换模型立刻可用）。
		// 其余普通 429 同样只停当前模型，不扩大为整号冷却。
		modelRateLimited := upstream.IsModelRateLimit(body)
		// 模型级冷却的 reason 直接存上游原文（不是固定串）：面板要能看出「为什么锁」，
		// 锁池命中时客户端也要拿到上游话术（6004「使用量已超出频率限制，将在 … 重置」）。
		// 普通 429 增加模型级标记，保证冷却期间的本地响应仍是 429。
		modelReason := "model rate limit"
		if s := strings.TrimSpace(body); s != "" {
			modelReason = s
		}
		if resetAt, ok := upstream.ParseRateReset(body); ok {
			// 额度窗口登记（pool/window.go）：上游按**首次请求**起算新一轮配额窗口，
			// 到点没有请求进来窗口就不开始——额度一直空转，下一条真实请求来的时候
			// 起点才被动落到那一刻。冷却只做到「允许请求进来」，不做「让窗口开始」。
			// 登记后由 scheduler 的窗口探针在重置时刻发一个最小请求把起点钉住。
			//
			// 只在 model != "" 时登记：没有模型名（账号级 429）时窗口键无从构造，而
			// 账号级冷却的语义本来就与配额窗口无关。
			if modelRateLimited && model != "" {
				quota := !upstream.IsModelBusy(body)
				h.cfg.Pool.ScheduleModelWindow(uid, model, resetAt, quota, time.Now())
				// 6004（quota=true）撞线喂给预测层（internal/predict）：撞线历史反推
				// 预算、按剩余占比降权。14003（模型繁忙）没有窗口语义，不进预算账。
				if quota {
					h.cfg.Pool.NoteQuotaCap(uid, model, resetAt, time.Now())
				}
			}
			if modelRateLimited {
				h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), resetAt, model, modelReason)
				return
			}
			h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), resetAt, model, "429 model rate limit: "+body)
			return
		}
		// body 无重置文案但带 Retry-After 头 → 冷却到该时刻（不做指数堆加）。
		// 头优先于「有界退避」，但低于 body 重置文案（文案是上游更权威的口径）。
		retryAfter := time.Time{}
		if uerr != nil && uerr.RetryAfter > 0 {
			retryAfter = time.Now().Add(uerr.RetryAfter)
		}
		if modelRateLimited {
			// 14003 是「模型繁忙」：没有恢复时刻，上游文案就是让客户端换模型/稍后
			// 重试，不是这个号被限流。给独立短窗口（10s 起、封顶 1m），不套 soft_rate
			// 的 600s→2h 阶梯，否则一次抖动就是十分钟不可用。
			if model != "" && retryAfter.IsZero() && upstream.IsModelBusy(body) {
				h.cfg.Pool.CooldownModelBusy(uid, model, "14003 model busy")
				return
			}
			h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), retryAfter, model, modelReason)
			return
		}
		// 无重置时间时使用模型级有界退避；重复失败不延长当前冷却。
		reason := "429 model rate limit: " + body
		if !retryAfter.IsZero() {
			reason += " (retry-after)"
		}
		h.cfg.Pool.CooldownSoftForModel(uid, h.softCooldown(), retryAfter, model, reason)
	case upstream.ErrWafBlock:
		// WAF 403（无业务信封拦截形态）。软冷却复用 CooldownSoftRate 家族：基数
		// wafCooldownBase（60s，抖动后落 [45s,75s]）、softStreak 指数升级、封顶
		// soft_rate_max、冷却中兜底探测不翻倍——全部继承既有语义。
		// Retry-After 头优先（WAF 拦截页可能带该头）。不 Disable。
		if uerr != nil && uerr.RetryAfter > 0 {
			h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Now().Add(uerr.RetryAfter), "waf 403 block (retry-after)")
			return
		}
		h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "waf 403 block")
	case upstream.ErrSessionDead:
		wasDisabled := h.accountDisabled(uid)
		realm := h.realmOfUID(uid)
		// 只有 12153 分支（排除网关 HTML 401）且经 refresh 未被证伪时，才计入域级止损门。
		shouldNote := false
		defer func() {
			if shouldNote {
				h.sessionDead.note(realm, uid, wasDisabled)
			}
		}()
		// 两种形态同属「session 已死，只能重登」，但成因不同、处置强度也不同：
		//   - 业务码 12153（refresh 端点/应用层明说 offline session 失效）→ 一次即禁。
		//   - 网关 401 invalid_token（APISIX HTML 页，无业务信封）→ **连续阈值** 才禁。
		//     理由同 pool.NoteSessionDead 的误杀复盘：边缘节点抖动也会回 401 HTML，
		//     一次就禁会在上游抖一下时把整池打光（这个坑本项目踩过一次）。死号在阈值
		//     内仍会被选中重试，但最多 3 次即出池，不再每请求刷 401。
		if uerr != nil && upstream.IsGatewayUnauthorized(uerr.Status, body) {
			// 并发在途的多个请求会同时吃到同一个 401（#438）：窗口内只让一个进入
			// refresh 求证与计数，其余按同一次事件跳过，避免瞬间打满 3 次阈值。
			if !h.gw401.claim(uid, time.Now()) {
				return
			}
			// 先 refresh 求证再计死：网关 401 有两种成因，响应体完全一样（APISIX/
			// openresty 的 HTML 页，无业务信封），单看 401 分不出来——
			//   a) token 真失效 → refresh 被拒 → 该计死；
			//   b) 网关瞬时拦截（风控/边缘抖动）→ refresh 仍成功 → 不该罚。
			// 实测（2026-10-24 issue #66）：两号各累计 3 次 401 被禁，revive 后立刻
			// 全 200，即情形 b。不清零计数，多次瞬时拦截会累积到阈值误杀健康号。
			// 与 balance_401.go 同一套求证逻辑（那里已验证过）。
			//
			// 代价：每个网关 401 多一次 refresh 往返；refresh 轻量且 401 低频，另由下面
			// 的软冷却兜住「同一账号每请求都来问一次」。
			if acct := h.cfg.Pool.AuthByUID(uid); acct != nil && h.cfg.Upstream != nil {
				switch h.cfg.Upstream.VerifySessionByRefresh(acct) {
				case upstream.VerifyAlive:
					// 上游已轮换 RT：必须落盘，否则重启拿旧 RT 刷新 = 账号真死。
					if serr := acct.SaveAtomicRetry(); serr != nil {
						log.Printf("ERR: [server] 网关 401 后 refresh 成功但落盘失败: %v", serr)
					}
					h.cfg.Pool.ClearSessionDead(uid)
					// 用 CooldownSoftRate 而非固定 Cooldown：60s 起按 softStreak 翻倍
					// （封顶 soft_rate_max），任何一次成功即清零。防「chat 恒 401 但
					// refresh 恒成功」的降级 token 每 60s 轮换一次 RT（1440 次/天）。
					h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "gateway 401 (refresh ok, transient)")
					log.Printf("INFO: [server] 账号 %s 网关 401 但 refresh 成功 → 瞬时拦截，不计 session dead",
						logfmt.Label(uid, ""))
					return
				case upstream.VerifyInconclusive:
					// refresh 未给出明确判词（网络/5xx/429/refresh 端点自身被拦）：
					// 既不能判活也不能判死，只短退避。判死会在同一层再误杀一次。
					h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "gateway 401 (refresh inconclusive)")
					log.Printf("INFO: [server] 账号 %s 网关 401，refresh 未给出明确判词 → 不计 session dead",
						logfmt.Label(uid, ""))
					return
				}
				// VerifyDead：落到下面的计死逻辑。
			}
			// reason 带上「次数 + 已 refresh 验证」两个事实：面板只显示这一行，
			// 运维要能一眼判断是「刚发生」还是「反复出现」，以及「是否已排除网关抖动」。
			if h.cfg.Pool.NoteSessionDeadWith(uid, fmt.Sprintf(
				"网关 401 × %d 且 refresh 验证失败（token 已确认失效）", pool.SessionDeadThreshold())) {
				log.Printf("WARN: [server] 账号 %s 连续 %d 次网关 401 且 refresh 失败（token 确实失效）→ 禁用，需重新登录",
					logfmt.Label(uid, ""), pool.SessionDeadThreshold())
			}
			return
		}
		shouldNote = true
		// 业务码 12153（非网关 HTML 401）不再无条件一击禁用。
		// 借鉴 Magpie 0.2.89/0.2.90（free-llm-router PR #7）复盘：上游对临时会话冲突/
		// 并发 refresh 落败也会回 12153 信封；只有文案明确带 revoked / invalid_grant /
		// refresh_token_expired 才是当场铁证，其余必须先 refresh 求证 + 软退避。
		lowerBody := strings.ToLower(body)
		if strings.Contains(lowerBody, "revoked") || strings.Contains(lowerBody, "invalid_grant") ||
			strings.Contains(lowerBody, "refresh_token_expired") || strings.Contains(lowerBody, "refresh token expired") {
			h.cfg.Pool.Disable(uid, "上游 12153 明确吊销（refresh token revoked/invalid_grant）")
			return
		}
		// 并发在途同一波 12153 只让一条进入 refresh 求证（复用 gateway401Gate 窗口合并语义）。
		if !h.sd12153.claim(uid, time.Now()) {
			shouldNote = false // 同一波并发重复进入，不重复记账
			return
		}
		acct := h.cfg.Pool.AuthByUID(uid)
		if acct == nil || h.cfg.Upstream == nil || acct.RefreshTokenValue() == "" {
			// 无 RT 可求证时退回连续阈值计数，不做一次即禁。
			h.cfg.Pool.NoteSessionDeadWith(uid, "上游 12153（无 RT 可求证，阈值计次）")
			return
		}
		switch verdict, kind := h.cfg.Upstream.VerifySessionStrict(acct); verdict {
		case upstream.VerifyAlive:
			shouldNote = false // refresh 证明会话仍活，是瞬时拦截而非吊销潮
			if serr := acct.SaveAtomicRetry(); serr != nil {
				log.Printf("ERR: [server] chat 12153 后 refresh 成功但落盘失败: %v", serr)
			}
			h.cfg.Pool.ClearSessionDead(uid)
			h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "chat 12153 (refresh ok, transient)")
			log.Printf("INFO: [server] 账号 %s chat 12153 但 refresh 成功 → 瞬时拦截，软冷却退避不禁用", logfmt.Label(uid, ""))
		case upstream.VerifyDead:
			// refresh 给出 revoked/invalid_grant/expired 铁证；若 AT 仍未过期，按 issue #83
			// 口径只标 renew_dead（下次仍可用现有 AT 尝试），不直接禁用。
			if upstream.SessionDeadButUsable(acct) {
				h.cfg.Pool.MarkRenewDead(uid, kind)
				h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "chat 12153, refresh "+kind+" (AT valid)")
				log.Printf("INFO: [server] 账号 %s chat 12153 且 refresh 判 %s，但 AT 未过期 → 标 renew_dead + 软冷却，不禁用", logfmt.Label(uid, ""), kind)
				return
			}
			h.cfg.Pool.Disable(uid, "上游 12153 且 refresh 明确 "+kind+"（AT 已过期，token 确认失效）")
		default: // VerifyInconclusive
			if kind != "" {
				// refresh 明确拒绝但非吊销铁证（如裸 12153）：走软冷却指数退避（60s 起按
				// softStreak 翻倍，与 Magpie 1/2/4/8/16 退避同构），不累计禁用阈值。
				if upstream.SessionDeadButUsable(acct) {
					h.cfg.Pool.MarkRenewDead(uid, kind)
				}
				h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "chat 12153 (refresh unsure "+kind+")")
				log.Printf("INFO: [server] 账号 %s chat 12153，refresh 未给出吊销铁证（%s）→ 软冷却退避，不禁用", logfmt.Label(uid, ""), kind)
			} else {
				h.cfg.Pool.CooldownSoftRate(uid, jitterDur(wafCooldownBase), time.Time{}, "chat 12153 (refresh inconclusive)")
				log.Printf("INFO: [server] 账号 %s chat 12153，refresh 未给出明确判词 → 软冷却退避，不禁用", logfmt.Label(uid, ""))
			}
		}
	case upstream.ErrNotFound:
		// 404 短冷却（软冷却），防雪崩。固定 notFoundCooldown，不随 soft_rate 退避：
		// 偶发路径缺失不是限流信号，不该按限流惩罚升级。
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, notFoundCooldown, "upstream 404")
	case upstream.ErrAccountFault:
		// 账号级授权/配额故障按 msg 分野（口径与 Classify 的 accountFaultMarkers 一致）：
		//   - "request illegal" + code "11-128"（**渠道校验**）→ 上游自己的 displayTips 写着
		//     「请求被拦截，请重新发送」「渠道校验失败，可能不是从官方客户端发出的」：请求级
		//     可重试信号（实测凭证/余额/JWT 全正常、换模型换头不改结果、同号在别的客户端可用）。
		//     永久禁用等于把好号踢出池子还要人工解冻 → 软冷却，上游解除后自愈。
		//   - "request illegal" + code 11140（数字）→ auth_forbidden 账号级授权风控：硬禁用。
		//   - 14017（trial not activated）→ register 未完成，补完 register 后可能自愈，
		//     **保持软冷却**（禁用会让用户补完 register 后仍无法用）。
		// 大小写不敏感（与 Classify 的 marker 匹配同口径）。
		if strings.Contains(strings.ToLower(body), "request illegal") {
			if upstream.HasCodeMarker(body, "11-128") {
				h.cfg.Pool.CooldownSoftRate(uid, h.softCooldown(), time.Time{},
					"channel verification blocked (11-128 request illegal)")
				return
			}
			h.cfg.Pool.Disable(uid, "account restricted by upstream (11140 request illegal); appeal in WorkBuddy (submit feedback) to lift the restriction")
			return
		}
		// 11140 的中文风控文书（"账号存在异常行为，已被限制使用" / "unusual activity"）：
		// 与上面的英文形态同一个判据、同一处置——禁用该号 + 通知调用方停手（restrict.go）。
		if upstream.IsRestricted(body) {
			h.cfg.Pool.Disable(uid, "account restricted by upstream (11140 unusual activity); appeal in WorkBuddy (submit feedback) to lift the restriction")
			return
		}
		h.cfg.Pool.Cooldown(uid, pool.CoolSoft, h.softCooldown(), "account fault (14017)")
	case upstream.ErrServer:
		// 5xx 上游故障：Classify 已把 ≥500 判为 ErrServer，在此喂熔断计数（不再手写 status>=500）。
		h.cfg.Pool.NoteError(uid)
	case upstream.ErrContentBlocked:
		// 内容策略拦截（误报）：内容问题非账号问题，不罚账号（无冷却/熔断/NoteError）。
		// passthrough 模式由 chatCompletions 内降级重试处理；custom 模式本不会到此分支。
	case upstream.ErrPromptTooLong:
		// 11115「prompt is too long」：请求的问题不是账号的问题（同一 body 换任何
		// 号都超限）。零动作（不冷却/不熔断/不 NoteError，同 ErrContentBlocked 待遇），
		// chatCompletions 已直接透传原文返回不轮转——该分支只为文档完备。
	case upstream.ErrImageInvalid:
		// 图片格式/数据无效：请求的问题不是账号的问题（同一 body 换任何号都会
		// 得到相同解析错误）。零动作，chatCompletions 已 fail-fast 透传。
	case upstream.ErrUpstreamBusy:
		// 6020「queue.waiting.title」/6021「queue.full.title」渠道级排队/容量满载：
		// 账号余额健康、未限流、session 未死，换号也撞同一堵墙。零动作（不冷却/
		// 不熔断/不 NoteError/不喂连败，同 ErrContentBlocked 待遇）——一旦按
		// ErrSoftRate 罚号，会与全冷却兜底互相喂成整池停摆（2026-10-15 实案）。
		// chatCompletions 轮转耗尽后走末端 ErrUpstreamBusy 分支回 429 + Retry-After，
		// 不罚号原则在此保持不变。
	case upstream.ErrEmptyContent:
		// 11151 空 text 段：请求内容的问题（历史里某个 text 段是空串/缺失），同一 body
		// 换任何账号都是同样的拒绝。零动作（不冷却/不熔断/不 NoteError/不喂连败，同
		// ErrToolMismatch 待遇）；出站前 empty_text_part.go 已补位，走到这里说明补位
		// 没覆盖该端点，chatCompletions 已 fail-fast 400 透传原文、终止轮转。
	case upstream.ErrToolMismatch:
		// 11148 工具配对断裂：请求内容的问题（会话历史里的 tool_calls / tool 结果对不上），
		// 同一 body 换任何账号都是同样的拒绝。零动作（不冷却/不熔断/不 NoteError/不喂
		// 连败，同 ErrBadParams 待遇）；chatCompletions 已 fail-fast 400 透传原文、
		// 终止轮转——该分支只为文档完备。
	case upstream.ErrBadParams:
		// 请求体解析失败（400 + Unmarshal chat params failed / 11101）：发给上游的 body
		// 有问题（网关侧不再截断，均为客户端畸形 JSON）。换上任何账号照样 400，
		// 故零动作（无冷却/熔断/NoteError/连败喂养）；终止轮转与 400 透传原文由
		// chatCompletions 的 ErrBadParams 分支负责（吸收上游 fd5c5a6）。
	case upstream.ErrModelParamInvalid:
		// 11133「参数被模型供应商拒绝」（缺/空 messages、模型不支持图片等）：请求级
		// 错误，与 ErrBadParams/ErrPromptTooLong/ErrImageInvalid 同待遇——零动作
		// （不冷却/不熔断/不 NoteError/**不喂连败计数**：连败降权是 ErrClient 这种
		// 「不知道原因的失败」的兜底，有权威分类的请求级错误不该重复计罚）。
		// 终止轮转与 400 透传原文由 chatCompletions 的请求级参数分支负责。
	case upstream.ErrModelMissing:
		// 11102/14401「该模型 id 在上游不存在」：模型级而非账号级——换遍全池是同一句
		// （issue #280 实测三号一字不差），轮转只会白打号、并把该号该模型刷进负缓存。
		// 零动作（不冷却/不熔断/不 NoteError/不喂连败），终止轮转与 400 透传原文由
		// chatCompletions 的请求级分支负责。
	case upstream.ErrModelBlocked:
		// 11158「该账号类型无此模型权限」（不是 11102——那个走上面的请求级分支）：
		// (账号, 模型) 负缓存避让。复用 modelCooldowns 机制（与 6004 同域），
		// 选号侧 healthyForModel 对该账号自动避开该模型。
		// 立即换号（本轮 continue），该账号该模型冷却，下次选号避开——换到有权限的
		// 账号（如 Pro 号）真能成功，故这里保留轮转。
		h.cfg.Pool.BlockModelBackoff(uid, model, upstream.ModelBlockReasonFor(body))
	default:
		// 其余（ErrClient/ErrNone）：只换号不罚（防雪崩），不喂熔断。
		// ErrClient（未知 4xx）喂连败计数（issue #114）：连续 N 次该形态失败 →
		// 账号临时出池（NoteFailures 达阈降权），单次/偶发不罚（不误伤）。ErrNone
		// 到这里属防御路径（status>=400 但分类成功），语义不明不喂。
		if kind == upstream.ErrClient {
			// 15021 = edgebrowser 的**域名路由策略**拒绝（"domain rejected by via
			// routing policy"），15022 = 上游浏览器连不上目标站（ERR_CONNECTION_REFUSED）：
			// 两者都是域名/边缘级判定，同一 URL 的所有账号返回完全一致的报文，与账号
			// 健康无关。喂连败会让「连续抓几个 Google 文档」把整个 CN 池逐个降到出池
			// （5 次达阈）——这不是账号的问题，故与 ErrContentBlocked 同待遇：
			// 零动作（/v1/fetch 另有换域兜底，见 fetch.go）。
			if upstream.HasCodeMarker(body, "15021") || upstream.HasCodeMarker(body, "15022") {
				return
			}
			h.cfg.Pool.NoteFailures(uid)
		}
	}
	return
}
