package server

import (
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/prompt"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
	"github.com/justin0406/workbuddy2api-hub/internal/usage"
)

// chatRun 收拢一次 /v1/chat/completions 请求的全部可变状态。
//
// 重构前这些状态是散落在 chatCompletions 两千行函数里、被 30+ 个闭包共同捕获的
// 局部变量，闭包之间的读写顺序只能靠通读全文推断。集中到 chatRun 后：
//   - 请求级状态成为显式字段，同名同义，跨阶段可见范围一目了然；
//   - 原先的闭包提升为方法（setBody / fallbackTo / fail / recordAttempt ...），
//     每个方法只碰自己需要的那几个字段；
//   - 阶段方法（intake / loop / stream / sync / fail）按职责分文件，只通过字段和
//     返回值（runFlow）交接，不再靠隐式共享局部变量。
//
// 只服务单请求主协程（续写层会在独立 goroutine 里使用其自身的 continueReader，
// 不触碰 chatRun），无需加锁。
type chatRun struct {
	h   *Handler
	w   http.ResponseWriter
	req *http.Request

	// 请求体与解析视图（WB-23）。
	body []byte
	bv   *bodyView
	peek chatPeek

	// 模型路由：realm/bareModel 是客户端请求（别名解析后）的模型；curModel 是
	// 本轮实际出站的模型（6004 降级 / 本地限流降级会改它）；routeModel 是选号/
	// 粘性/账本使用的模型名（映射后为真实名，可带 realm 前缀）；modelEcho 非空
	// 表示走了别名映射，响应侧（SSE 帧 / 聚合体）覆写回客户端原发名。
	declaredTools map[string]bool
	realm         string
	bareModel     string
	curModel      string
	routeModel    string
	modelEcho     string
	modelRate     string
	rot           *rotateState

	// 请求级统计与来源。
	st       *chatStat
	clientIP string
	msgCount int

	// 会话粘性与会话键。
	sessKey      string
	cacheKeyID   string
	bindKey      string
	stickyUID    string
	stickAllowed bool

	reqHasImage bool

	// 在途租约与流式续写层关闭闸。
	heldUID  string
	openCont *continueReader

	// 轮转循环的一次性状态与末端错误归因。
	// lastErr 携带最近一次上游/传输层错误（末端映射与冷却时长共用）。
	lastErr error
	// modelBlock 记录本次是否因「模型级冷却」而选不到号（acct==nil 分支填充）。
	// 默认零值 Blocked=false = 按既有的"没有可用账号"口径报错。
	modelBlock pool.ModelBlockStatus
	// noPick 选号失败的成因拆解（issue #276）：15 个号有余额却只看到
	// no_healthy_account 时，得能从响应本身看出是谁挡的（保留积分/保底/在途/冷却/已试过）。
	noPick pool.NoPick
	// noPickFailed 本请求是否在选号处失败过。日志等错误码定稿后再打：规则全量拒绝
	// 走的是 400 model_not_allowed，不是 503（issue #304）。
	noPickFailed bool
	// busyWaited 本次请求是否已经为「模型繁忙」等过一轮（issue #46，见 acct==nil 分支）。
	busyWaited bool
	// queueWaited 本次请求是否已经为 6020/6021 渠道排队等过一轮（见 ErrUpstreamBusy 分支）。
	queueWaited bool
	// slotWaited 本次请求是否已经为「号都在途占满」等过一轮名额（issue #117）。
	slotWaited bool
	// afterToolsApplied 本次请求是否已做过 11153 修复（工具结果与尾部 user 之间
	// 插空 assistant，见 upstream/aftertools.go）。只做一次：形态修过仍被拒就是
	// 同一形态的确定性拒绝，重复插只会改坏历史。
	afterToolsApplied bool
	// promptTooLongRetried 11115 降额重试只做一次（每请求）：同一份 body 只压一次
	// max_tokens 才有意义，压两次等于把输出上限反复砍半。
	promptTooLongRetried bool
	// badImageRetries 本次请求已按上游错误索引剥离坏图块的次数（同号重试，不耗轮转槽位）。
	badImageRetries int
	// limitOrder 本轮 6004 处理顺序（锚在原请求模型，见 selectAccount）。
	limitOrder string

	// 提示词改写与内容抢救记忆。
	origBody          []byte
	rescueModel       string
	rescueKeyCache    string
	rescueSteps       []int
	rescueStage       int
	rescueAttempts    int
	rescueRemembered  bool
	rescueInvalidated bool
	promptDeferred    bool

	chatMeta upstream.ChatMeta

	cur *rotationCursor

	// 当前一次上游尝试的时间与分段耗时（advisory 重发 / 11115 降额 / 卡死重开都会刷新）。
	attemptStarted time.Time
	hopTiming      upstream.ChatTiming
}

// chatPeek 入站 JSON 顶层只读字段（stream/model）。
type chatPeek struct {
	Stream bool   `json:"stream"`
	Model  string `json:"model"`
}

// runFlow 阶段方法的返回动作：主循环调用阶段方法后据此 continue / break / return。
type runFlow int

const (
	flowContinue runFlow = iota // 继续下一轮（调用方已设置 cur.action 或保持消耗槽位）
	flowBreak                   // 终止轮转，走末端错误透传
	flowReturn                  // 已写出最终响应，直接从 handler 返回
)

func newChatRun(h *Handler, w http.ResponseWriter, req *http.Request) *chatRun {
	return &chatRun{h: h, w: w, req: req}
}

// setBody 换入新的请求体字节并同步失效 bodyView 缓存；切片身份不变时零开销。
func (r *chatRun) setBody(nb []byte) []byte {
	if len(nb) == len(r.bv.raw) && (len(nb) == 0 || &nb[0] == &r.bv.raw[0]) {
		return nb
	}
	r.bv.Reset(nb)
	return nb
}

// modelObjOf 返回当前 body 的懒解析整树对象（与 prepareBody 共享，WB-23）。
func (r *chatRun) modelObjOf() (map[string]any, bool) {
	return r.bv.Obj()
}

// setBodyModel 只记「顶层 model 要改成 to」；真正序列化推迟到 flushBodyModel。
func (r *chatRun) setBodyModel(to string) bool {
	obj, ok := r.modelObjOf()
	if !ok {
		return false
	}
	obj["model"] = to
	r.bv.MarkDirty()
	return true
}

// flushBodyModel 把待定的 model 改写落到 body（无待定时零开销）。返回是否写成功。
func (r *chatRun) flushBodyModel() bool {
	if !r.bv.Dirty() {
		return true
	}
	nb, ok := r.bv.Flush()
	if !ok {
		return false
	}
	r.body = nb
	return true
}

// poolQuotaPair：deepseek-v4.1-flash → deepseek-v4-flash 这一对额外要求「本域账号
// 全部处于该模型的 6004 冷却中」才降级（issue #306）。v4.1 的免费窗口是按账号 24h
// 各算各的，一个号用完不等于全池用完——只为它降级会把别的号还留着的额度作废。
// 只认这一对、不推广：其它链的 6004 立刻降级是既有文档行为，动它等于改所有部署的路由。
func (r *chatRun) poolQuotaPair(to string) bool {
	return r.curModel == "deepseek-v4.1-flash" && to == "deepseek-v4-flash"
}

// fallbackTo 返回**原请求模型** bareModel 的等价模型（未配置 / 已试过 / 自指 → 空）。
// 链必须锚在 bareModel，而不是 curModel：多级降级后 curModel 已经是链上的目标，
// 再拿它查链会查不到（目标模型通常没有自己的链），于是“先换模型”走完一级就原地
// 打转。原模型 M 的链是整轮唯一的降级路线；activeFallbackTried 负责防环。
func (r *chatRun) fallbackTo() string {
	h := r.h
	// on_hit=hold 的语义是“全满直接 429，不使用备用模型”。这份策略必须同时约束
	// 上游 6004 的链，否则面板把备用模型置灰、后端却仍会偷偷改道，形成隐藏行为。
	if tr := h.cfg.ModelLimits; tr != nil {
		if row, ok := tr.RowOf(r.realm, r.bareModel); ok && row.OnHit == ratelimit.OnHitHold {
			return ""
		}
	}
	tried := r.rot.activeFallbackTried
	// 当前模型也算“已经走过”：B 第一次在 m2 上 6004 时，B 的去重表是空的，
	// 链的第一项正好是 m2；只有把 m2 放进查询用的临时表，NextChainTarget
	// 才会继续返回 m3，而不是被 to == curModel 判空后误以为链已走完。
	chainTried := tried
	if !chainTried[r.curModel] {
		chainTried = make(map[string]bool, len(tried)+1)
		for k := range tried {
			chainTried[k] = true
		}
		chainTried[r.curModel] = true
	}
	// 一、模型限流映射的策略链优先：它是运维在面板上对「这个模型额度用尽后该去哪」的
	// 显式声明，比全局 model_fallback 表更精确（可带域前缀、可写倍率备注）。
	// 白/黑名单过滤不因来源而放松 —— 链上指到禁用模型就当该环不成立，继续走老表，
	// 而不是把用户硬送到一个不许用的模型上。
	if tr := h.cfg.ModelLimits; tr != nil {
		if to := tr.NextChainTarget(r.realm, r.bareModel, chainTried); to != "" && to != r.curModel &&
			h.allowedModel(r.realm, to) && !h.hiddenModel(r.realm, to) {
			return to
		}
	}
	// 二、退回 pool.model_fallback 表（老机制，语义不变）。
	if h.cfg.ModelFallback == nil {
		return ""
	}
	m := h.cfg.ModelFallback()
	if m == nil {
		return ""
	}
	// 键查找：先试当前域前缀键（"cn:x"/"global:x"，只在该域生效），再回退裸名键
	// （两域共用）。配置端原样透传不做归一化（与 models.aliases 不同），带前缀的
	// 键必须由查找端解析 —— 只查裸名会让前缀键整表失效，而 Config.ModelFallback
	// 的注释与面板都承诺「裸名或带域前缀均可」（2026-10-25 实案：config.json 写
	// {"global:deepseek-v4.1-flash": "..."}，global 域 6004 后完全没有降级）。
	// 老表是逐级映射（M→T1→T2），从**当前出站模型**查才能走完多级；
	// 策略链则锚在 bareModel（见上）。两者语义不同，不能共用一个 key。
	to := m[r.realm+":"+r.curModel]
	if to == "" {
		to = m[r.curModel]
	}
	if to == "" || to == r.curModel || tried[to] || !h.allowedModel(r.realm, to) || h.hiddenModel(r.realm, to) {
		return ""
	}
	return to
}

// setOutboundModel 只切本轮模型并重写出站 body，不记「已试过」。
// 先换模型走到链尾时要回到原模型再换号；那一步不是一次 fallback，不能写
// fallbackTried（否则原模型会被当成已试过的目标）。
func (r *chatRun) setOutboundModel(to string) bool {
	if to == "" || to == r.curModel {
		return false
	}
	r.curModel = to
	// 出站 body 重写：上游必须收到等价模型名。与上方 models.aliases 同一手法
	// （解析 → 改顶层 model → 重序列化），保持单一路径、避免两套改写逻辑漂移。
	// 解析失败时不动 body —— 那说明请求体本就不是合法 JSON，后续会按原样失败。
	// 真正的序列化推迟到出站前（flushBodyModel），多次改写只 marshal 一次。
	r.setBodyModel(to)
	return true
}

// applyFallback 把本轮模型切到等价模型，并记下「这个账号已经试过这个目标」。
// 只改 curModel —— bareModel 保持原模型（日志里的「原模型 -> 等价模型」、提示语、
// 路由显示都用它）；记账与冷却都跟着 curModel，见上。
func (r *chatRun) applyFallback(to string) bool {
	if to == "" {
		return false
	}
	r.rot.markFallbackTried(to)
	// 这里不打日志：三个调用点的措辞不一样（6004 冷却、无号可接、本地配额降级），
	// 各自打自己的那行，免得这里写死一种原因把别的场景说错。
	return r.setOutboundModel(to)
}

// stickyModelFor 粘性分配用的模型名：裸名域偏好选出 global 时必须带上前缀——
// 粘性闭包（realmAwareAvailableForModel）按模型名前缀分池，裸名会被解析成 cn
// 而从 CN 集合里分配，和实际出站域不符，每个请求都会「解绑 → 重绑」空转。
func (r *chatRun) stickyModelFor(m string) string {
	if r.realm == "global" && !strings.Contains(m, ":") {
		return "global:" + m
	}
	return m
}

// resolveSticky 降级换模型后按新模型重解析粘性（issue #407）：全池原模型 6004 时
// 上面的 ResolveForModel 可用集合为空 → stickyUID 空，降级模型上每轮加权随机选号
// （报告实测：同一会话降级后 423 个请求切号 278 次）。降级真正改掉 curModel
// 的两个入口（tryPoolQuotaFallback / 无号降级分支）按新模型重解析：绑定号对
// 降级模型仍可用 → 原地保号；不可用 → 重新分配并重绑，与「一开始就请求
// 降级模型」的粘性语义一致。model-first 同账号重试路径刻意不调：那里的既定
// 语义是 sticky 保持、不重绑。到期硬路由仅在命中候选时绕过粘性。
func (r *chatRun) resolveSticky() {
	if !r.stickAllowed || r.h.cfg.Session == nil || r.bindKey == "" {
		return
	}
	r.stickyUID = ""
	// 降级换模型后按新模型判断硬路由候选：新模型上有今日到期候选时仍走硬路由，
	// 不解析粘性；没有时按新模型正常解析粘性（#407）。
	if r.h.cfg.Pool.HasExpiringFirstCandidate(r.curModel, r.realm) {
		return
	}
	if uid, ok := r.h.cfg.Session.ResolveForModel(r.bindKey, r.stickyModelFor(r.curModel)); ok {
		r.stickyUID = uid
	}
}

// closeStreamCont 流式续写层（continueReader）的唯一关闭闸：循环外单 defer + 变量持有。
func (r *chatRun) closeStreamCont() {
	if r.openCont != nil {
		_ = r.openCont.Close()
		r.openCont = nil
	}
}

// releaseHeld 释放在途租约（幂等）。
func (r *chatRun) releaseHeld() {
	if r.heldUID != "" {
		r.h.cfg.Pool.Release(r.heldUID)
		r.heldUID = ""
	}
}

// demoteSticky 把当前粘性号「降级」而不是删除：号只是此刻不可用（软冷却 /
// 在途占满 / 该模型 6004 限额 / realm 不符），冷却结束后它仍握着这段会话的上游
// 前缀缓存。直接 Unbind 会让下一轮哈希到一个从没见过这段前缀的号，整段 miss；
// Demote 只把它后移，等它恢复就能原地复用缓存（session.Demote）。
// 本请求内把 stickyUID 清空，避免本次轮转再撞同一个号。
// 幂等：stickyUID 已空则空操作；不会误解绑其他轮的绑定。
func (r *chatRun) demoteSticky() {
	if r.stickyUID != "" {
		r.h.cfg.Session.Demote(r.bindKey, r.stickyUID)
		r.stickyUID = ""
	}
}

// unbindSticky 彻底解绑（结构性不可用：本地日配额到线 / 账号已不在池中）。
func (r *chatRun) unbindSticky() {
	if r.stickyUID != "" {
		r.h.cfg.Session.Unbind(r.bindKey)
		r.stickyUID = ""
	}
}

// fail 在轮转失败分支统一：释放租约 + 若失败号正是粘性号则解绑（下次请求重新分配）。
func (r *chatRun) fail(uid string) {
	r.releaseHeld()
	if r.stickyUID != "" && uid == r.stickyUID {
		r.demoteSticky()
	}
}

// failKeepBinding 供**请求级错误**（内容拦截 / prompt 超长 / 图片无效 / 参数错）使用：
// 只释放租约，**不解绑会话**。
//
// 这些错误与账号无关（同一个 body 换任何号都会撞），账号仍然健康、它的前缀缓存也
// 还热着；一旦解绑，下一轮就会被分配到另一个号上，十万~几十万 token 的前缀从头
// 重算——用户看到的就是「报错一次之后缓存就一直不生效」，而且报错越密集（例如
// 上游 content_blocked 成片出现时）越会连环换号，每一跳都是全量 miss。
func (r *chatRun) failKeepBinding(uid string) {
	r.releaseHeld()
}

// recordAttempt 记录一次上游尝试（含失败/重试）的用量与延迟。
// ttfb 首 token 等待（仅流式有观测；非流式传 0 = 无观测，速率不扣减）。
// 显式入参而不是读 st.ttfb：后者在流式分支里是**调用之后**才赋值的，
// 靠顺序传递会让将来重排代码时静默把速率算回旧的错口径（吸收上游 8b18ab8）。
func (r *chatRun) recordAttempt(uid string, delta pool.TokenUsageDelta, credit float64, hasCredit bool, started time.Time, ttfb time.Duration) {
	h := r.h
	// 请求指标（PR #71）：每次尝试累加 retry 次数与 token 口径。
	r.st.attempts++
	if delta.HasPromptTokens {
		r.st.promptTokens = delta.PromptTokens
	}
	if delta.HasCompletionTokens {
		r.st.completionTokens = delta.CompletionTokens
	}
	if delta.HasTotalTokens {
		r.st.totalTokens = delta.TotalTokens
	} else if delta.HasPromptTokens || delta.HasCompletionTokens {
		r.st.totalTokens = r.st.promptTokens + r.st.completionTokens
	}
	// 归属口径 = **本轮实际出站的模型**（curModel），不是请求的原模型：
	// 6004 降级 / 本地限流降级会把本轮换成等价模型，而上游按「账号 × 模型」发配额，
	// 记到原模型上会让原模型虚高（限流页出现 941.9M / 600M 这类超额）、兜底模型虚低。
	delta.Model = attemptModel(r.curModel, r.bareModel, r.peek.Model)
	latency := time.Since(started)
	latencyMs := latency.Milliseconds()
	if latencyMs < 1 {
		latencyMs = 1
	}
	delta.HasLatencyMs = true
	delta.LatencyMs = latencyMs

	// HasCompletionTokens 是「本次有没有 token 观测」的独立判断，与速率怎么算
	// 无关，所以留在调用点；速率本身的边界（TTFB 缺失/超界）收在 tokensPerSecond。
	if delta.HasCompletionTokens {
		if tps, ok := tokensPerSecond(delta.CompletionTokens,
			time.Duration(latencyMs)*time.Millisecond, ttfb); ok {
			delta.HasTokensPerSecond = true
			delta.TokensPerSecond = tps
		}
	}
	// WB-08：用量/延迟合并为一次加锁。延迟感知路由把流式首字节耗时喂给账号级
	// EWMA，供选号降权慢号；ttfb<=0 时内部跳过延迟项 —— 非流式天然没有首帧观测，
	// 其"TTFB"是全部生成耗时，量纲不同不能混进同一信号。
	h.cfg.Pool.ApplyAttemptAccounting(uid, pool.AttemptAccounting{
		RecordUsage: true,
		Delta:       delta,
		TTFBMs:      ttfb.Milliseconds(),
	})

	// 用量时序记录。ok 以「上游是否给了 usage」判定：空 delta 意味着这次尝试
	// 没拿到任何 token 统计（传输错误 / >=400 / 解析失败），计为失败尝试。
	// 失败也计入请求数——否则重试放大在「用量」视图里看不见。
	if h.cfg.Usage != nil {
		realm := "cn"
		if a, ok := h.cfg.Pool.Status(uid); ok && a.Realm != "" {
			realm = a.Realm
		}
		// 倍率维度同样跟着本轮模型走：降级后实际模型倍率不同，沿用请求原模型的倍率
		// 会让 /panel/api/usage 的按倍率聚合与成本视图对不上真实出站模型。
		rate := r.modelRate
		if h.cfg.Upstream != nil && delta.Model != r.bareModel {
			rate = h.cfg.Upstream.ModelRate(realm, delta.Model)
		}
		h.cfg.Usage.Add(time.Now(), realm, uid, delta.Model, usage.Delta{
			PromptTokens:     delta.PromptTokens,
			HasPromptTokens:  delta.HasPromptTokens,
			CompletionTokens: delta.CompletionTokens,
			HasCompletion:    delta.HasCompletionTokens,
			TotalTokens:      delta.TotalTokens,
			HasTotal:         delta.HasTotalTokens,
			Credit:           credit,
			HasCredit:        hasCredit,
			ModelRate:        rate,
			LatencyMs:        delta.LatencyMs,
			HasLatency:       delta.HasLatencyMs,
			TokensPerSecond:  delta.TokensPerSecond,
			HasTPS:           delta.HasTokensPerSecond,
			CacheHitTokens:   delta.CacheHitTokens,
			CacheMissTokens:  delta.CacheMissTokens,
			HasCache:         delta.HasCacheTokens,
		}, delta.HasTotalTokens || delta.HasCompletionTokens || delta.HasPromptTokens)
	}
}

// rescueKeyOf 返回本条输入的内容抢救记忆表 key（整段解码 body，只在真用得上时才算）。
// key 必须落在改写前的原文上（改写后哈希对不上查表值）。
func (r *chatRun) rescueKeyOf() string {
	if r.rescueKeyCache == "" {
		r.rescueKeyCache = rescueKey(r.origBody, r.realm, r.rescueModel, r.h.cfg.PromptMode, r.h.cfg.PromptText)
	}
	return r.rescueKeyCache
}

// applyPromptBody 在 body 字节上应用系统提示词改写（rescue 表非空或中途触发 rescue
// 阶梯时先 materialize 提示词改写再走旧路径，顺序与旧实现一致）。
//   - custom：用自有提示词替换客户端 system/developer（从源头消灭 system 指纹误报）。
//   - append：开头连续 system/developer 块后插自有提示词，既有消息逐字不动
//     （客户端项目规范/工具约定与网关提示词并用，issue #129）。
//   - passthrough：透传客户端原始 system。
func (r *chatRun) applyPromptBody(b []byte) []byte {
	h := r.h
	if h.cfg.PromptMode == "custom" && h.cfg.PromptText != "" {
		b = prompt.Rewrite(b, h.cfg.PromptText)
	} else if h.cfg.PromptMode == "append" && h.cfg.PromptText != "" {
		b = prompt.Append(b, h.cfg.PromptText)
	}
	// 渠道校验兜底：上游要求 messages[0] 必须是 system（首条 user 直接 400「first message
	// is not system prompt」，首条 developer 报 unapproved channel）——2026-10-20 真机实测
	// 三条对照。custom/append 天然以 system 开头，passthrough 透传客户端消息时可能首条就是
	// user，故这里统一兜一次。只补首条缺失这一种情况，其余消息逐字不动。
	return prompt.EnsureSystemFirst(b, h.cfg.PromptText)
}

// materializePrompt 把挂到 ChatMeta.PromptTransform 的延迟提示词改写落回 body 字节
// （rescue 阶梯需要 body 级改写时调用；未延迟时为空操作）。
func (r *chatRun) materializePrompt() {
	if !r.promptDeferred {
		return
	}
	r.body = r.setBody(r.applyPromptBody(r.body))
	r.promptDeferred = false
	r.chatMeta.PromptTransform = nil
}

// learnRescue 只在「本条输入、同一 model、没被判失效」且确实抢救过时落盘。
func (r *chatRun) learnRescue() {
	if !r.rescueInvalidated && r.curModel == r.rescueModel && len(r.rescueSteps) > 0 {
		r.h.rescue.remember(r.rescueKeyOf(), r.rescueSteps, time.Now())
	}
}

// rescueBlocked 抢救阶梯：从改动最小到改动最大走下一层，每请求最多 3 次。
//
//	① SplitSystemMessages：按句界把 system 拆成多条，仍在 system 里，文本一字不改；
//	② MoveSystemToUser：拆不动（单句 system）时把原文搬进首条 user；
//	③ Rewrite(Degraded)：中性提示词整体替换，保证不再命中。
//
// 记忆命中的形态若也被拦，说明缓存已失效：丢弃并从头走阶梯。
func (r *chatRun) rescueBlocked() bool {
	r.materializePrompt()
	if r.rescueRemembered {
		r.h.rescue.forget(r.rescueKeyOf())
		r.rescueInvalidated = true
	}
	if r.rescueKeyOf() == "" || r.rescueAttempts >= 3 {
		return false
	}
	for r.rescueStage < 3 {
		r.rescueStage++
		if transformed, ok := applyRescueStep(r.body, r.rescueStage); ok {
			r.body = r.setBody(transformed)
			r.rescueSteps = append(r.rescueSteps, r.rescueStage)
			r.rescueAttempts++
			log.Printf("content rescue: retry stage=%d attempt=%d", r.rescueStage, r.rescueAttempts)
			return true
		}
	}
	return false
}

// tryPoolQuotaFallback v4.1→v4 特殊对：只有全池该模型都处于 6004 冷却中才改道。
func (r *chatRun) tryPoolQuotaFallback(to string) bool {
	h := r.h
	if !r.poolQuotaPair(to) || !modelBlockAllQuota(h.cfg.Pool.ModelBlockedForRealm(r.curModel, r.realm)) {
		return false
	}
	log.Printf("model fallback: %s -> %s (all accounts model quota limited, realm=%s)", r.curModel, to, r.realm)
	r.applyFallback(to)
	r.st.modelEff = to
	r.rot.clearTried()
	r.resolveSticky()
	return true
}

// settleModelRateLimit 统一处置 6004（模型级限流）之后的路由决策。
//
// 为什么必须共用：同一个上游错误有两种信封——HTTP ≥400，以及「HTTP 200 + 首帧
// error 帧」（upstream.HeadVetoError）。此前只有前者走 limit_order / model_fallback
// 链 / accountBudget / RecordQuotaReset，后者只实现 v4.1→v4 一个特例就换号，于是
// 同一个 6004 因传输形态不同得到不同结果：流式首帧否决可能烧完整池才失败，而
// HTTP 429 形态本可一次降级成功。
//
// 调用方职责：已完成 applyErrorPolicy（按本轮**实际出站模型**罚号/记冷却）与
// lastErr 赋值。本函数回答「下一步动作」（attemptAction 枚举）：model-first 改道
// 返回 actionNextModel、account-first 返回 actionNextAcct（均不消耗 MaxRotate
// 槽位）；调用方把返回值写入 cur.action 后 continue。
func (r *chatRun) settleModelRateLimit(a *auth.Auth, payload string, retryAfter time.Duration, order string) attemptAction {
	h := r.h
	// 上游重置时刻回写本地额度账本：本地 24h 窗口与上游冷却窗口不一定同长，
	// 短冷却结束后旧账本会把已恢复的号继续挡住。记录后 Build 从 resetAt 起算。
	if tr := h.cfg.ModelLimits; tr != nil {
		resetAt := time.Time{}
		if at, ok := upstream.ParseRateReset(payload); ok {
			resetAt = at
		} else if retryAfter > 0 {
			resetAt = time.Now().Add(retryAfter)
		} else if ast, ok := h.cfg.Pool.Status(a.UID); ok {
			for _, rl := range ast.RateLimitedModels {
				if !strings.EqualFold(rl.Model, r.curModel) {
					continue
				}
				resetAt = rl.ResetAt
				if resetAt.IsZero() {
					resetAt = rl.Until
				}
				break
			}
		}
		if !resetAt.IsZero() {
			tr.RecordQuotaReset(r.realm, a.UID, r.curModel, resetAt)
		}
	}
	from := r.curModel
	if order == ratelimit.OrderModelFirst {
		// 先换模型：同账号沿链换 T1/T2。v4.1→v4 这一对要先等全池 6004 冷却
		// （poolQuotaPair），否则别的号还有免费窗口时不能把整个请求提前改到付费模型。
		if to := r.fallbackTo(); to != "" {
			if !r.poolQuotaPair(to) {
				if r.applyFallback(to) {
					r.st.modelEff = to
					// 同账号重试：把该账号从（新模型的）tried 移除，并用 pinUID 保证
					// 下一轮先试回同一个号——否则「先换模型」会退化成随机换号。
					r.rot.untry(a.UID, r.curModel)
					r.releaseHeld()
					r.rot.pinUID = a.UID
					log.Printf("model fallback: %s -> %s (6004 model rate limit, model-first, uid=%s)", from, to, a.UID)
					return actionNextModel
				}
			} else {
				r.fail(a.UID)
				if r.tryPoolQuotaFallback(to) {
					return actionNextModel
				}
			}
		}
		// 链走完 / 无链 / 特殊对未全冷却：回到原请求模型 M，换下一个账号继续试。
		// 不把原模型写进 fallbackTried——它不是本次的降级目标。
		r.fail(a.UID)
		if r.setOutboundModel(r.bareModel) {
			r.st.modelEff = r.bareModel
			log.Printf("model fallback: %s -> %s (chain exhausted, retry original model on next account, uid=%s)", from, r.bareModel, a.UID)
		}
		return actionNextModel
	}

	// 先换号（默认）：保持模型，把 A 记入 tried 后直接下一轮。
	r.fail(a.UID)
	// v4.1→v4 特殊对：只有全池都进入 6004 冷却时才允许换模型；
	// 否则继续换号，把其他号还没用完的免费窗口吃干净。
	if to := r.fallbackTo(); to != "" && r.tryPoolQuotaFallback(to) {
		return actionNextModel
	}
	// 预算用完也必须再进一轮：让 acct==nil 的 fallback/429 分支有机会执行。
	// 否则最后一个号 6004 会直接退出 for 循环，备用模型永远走不到。
	// bumpAccountTry 会置 accountBudgetSpent，阻止下一轮再选新号。
	tries := r.rot.bumpAccountTry()
	log.Printf("model rate limit: %s (6004, account-first, uid=%s, account_try=%d/%d)", from, a.UID, tries, r.rot.accountBudget)
	return actionNextAcct
}

// chatStreamTry 与直接调用等价，只多记一次上游尝试计数（硬闸用）。
func (r *chatRun) chatStreamTry(acct *auth.Auth, body []byte, ip string, meta upstream.ChatMeta, timing *upstream.ChatTiming) (io.ReadCloser, int, []byte, error) {
	r.rot.bumpUpstreamTry()
	// 会话/链路头族按本次尝试账号隔离：同账号稳定，换号不沿用上一账号的
	// X-Conversation-ID / X-Conversation-Request-ID / X-Root-Request-ID / X-Trace-ID
	// 与 baggage/body 里的同一组 ID（见 upstream/scope_meta.go）。
	if acct != nil {
		meta = meta.ForAccount(acct.UID)
	}
	return r.h.cfg.Upstream.ChatStreamContext(r.req.Context(), acct, body, ip, meta, timing)
}

// noteSuccess 成功记账：NoteSuccess 会清零失败/熔断/软限流连续数、401 连续计数，并清
// 11102 模型负缓存、把会话粘到这个号。**流式必须等首帧确认可用**——只拿到
// 200 响应头不等于成功：首帧否决（upstream.HeadVetoError）会换号重试，那时
// 清零已经把本次要记的失败抹掉，反复发生就让 401 计数永远到不了禁用阈值。
func (r *chatRun) noteSuccess(acct *auth.Auth) {
	h := r.h
	// WB-08：NoteSuccess + BlockModelClear 合并为一次加锁；BlockModelClear 按
	// "11102" reason 前缀识别，只清 11102/11158 条目、不碰 6004 独立冷却。
	h.cfg.Pool.ApplyAttemptAccounting(acct.UID, pool.AttemptAccounting{
		Success:    true,
		ClearModel: r.curModel,
	})
	// 粘性跟随最终成功号：本轮成功的账号成为该会话的粘性绑定（覆盖旧绑定）。
	// 若 sticky 号失败、轮换到别的号成功，这里把会话重绑到新号，多轮对话下一跳不再随机抽。
	// 到期硬路由绕过粘性解析期间也照常记录（不影响硬路由选号；今日桶烧完后粘性可
	// 直接接回最近成功的暖号，且面板「粘性会话」计数反映真实绑定）。
	if r.stickAllowed && r.bindKey != "" && h.cfg.Session != nil {
		// 按模型绑定：entry 记录本会话最近成功的模型，过期判定用该模型的粘性 TTL。
		h.cfg.Session.BindForModel(r.bindKey, acct.UID, r.stickyModelFor(r.curModel))
	}
}
