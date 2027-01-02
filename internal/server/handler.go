// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"sync"
	"sync/atomic"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/session"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
	"github.com/justin0406/workbuddy2api-hub/internal/usage"
)

// modelLimitDegradeHops 是本地配额降级最多连降几级。
//
// 三级足够覆盖「A 配额用尽 → B 也用尽 → C 还有余量」这种常见形态，又不至于让一次
// 请求连改三次模型把请求体里的顶层 model 改得面目全非。链上真正的模型由策略链决定
// （人工链 > pool.model_fallback > 自动链），这里只限制「一路降到底」的深度。
const modelLimitDegradeHops = 3

// Config handler 依赖。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	APIKey    string // 空 = 不鉴权（静态值；与 Live 同时给出时 Live 优先）
	MaxRotate int    // 单请求最多换号次数，默认 3
	// Session 会话粘性路由器（可选；nil = 关闭粘性，纯 Pick 轮换）。
	Session *session.Router
	// StickyCount 返回当前粘性会话绑定数（供 /status）；nil 时报告 0。
	StickyCount func() int
	// StickyCap 会话表条数硬上限（供 /status 透出）；nil 时报告 0。
	StickyCap func() int
	// StickyMaxMessages 消息条数超过该值的请求不参与粘性绑定（0 = 不限，默认）。
	// 见 session.TooLongForStick：超长 body 在长连接上更易断连，钉死同号会让重试
	// 重演失败。默认关闭——开启后这类对话每轮 miss 前缀缓存。
	StickyMaxMessages int
	// RedisMode 观测字段（"upstash" / "noop"），供 /status 透出。
	RedisMode    string
	SoftCooldown time.Duration // 429/限流文案软冷却基数，默认 600s（连续触发指数退避，封顶 soft_rate_max）
	RefreshSkew  time.Duration // token 提前刷新窗口，默认 10m

	// ModelFallback 模型降级路由表（pool.model_fallback）：key = 请求模型（裸名或带域
	// 前缀均可），value = 6004 限流时改用的等价模型。空/nil = 不降级（老行为）。
	// 只对 6004 模型级限流生效；降级不写持久状态，冷却到期自动回原模型。
	ModelFallback func() map[string]string

	// ModelLimits 模型限流映射 tracker（可选；nil = 未启用，全部判定与降级链跳过，
	// 老行为逐字节不变）。与面板注入的是同一个实例：本地强制用的策略就是面板上
	// 那份，否则会出现「面板显示超额、请求照样放行」。
	ModelLimits *ratelimit.Tracker

	// Panel 管理面板 handler（可选；nil = 不挂载）。挂载在 PanelPath 前缀下（缺省
	// /panel/），面板自带 Bearer 鉴权（同一 api_key）与内嵌静态资源，主路由只做转发。
	Panel http.Handler
	// PanelPath 面板对外访问路径（config panel.path，如 "/secret-x"）。空 / 非法值
	// 回落 "/panel"；只影响外层挂载与豁免判定，面板内部路由恒为 /panel/*。
	PanelPath string

	// Live 运行期可变配置（面板在线改 api_key / soft_rate / 脱敏开关时立即生效）。
	// nil 时回退静态字段（测试与裸用场景）。
	Live *livecfg.Holder

	// PromptMode "custom"（网关用自有提示词替换 system）/ "passthrough"（透传）。
	PromptMode string
	// PromptText custom 模式下注入的系统提示词文本（来自 config.PromptText）。
	PromptText string

	// GlobalEnabled global realm 路由开关（config global.enabled，缺省 true）。
	// handler 侧第三道闸（与 main 注入 auth 开关、upstream.GlobalEnabled 呼应）：
	// false（显式逃生门）时即便 auth realm=global 也不提供 global: 模型名
	// （modelList 不列 global 名单）。
	GlobalEnabled bool

	// ModelsHidden 模型黑名单原始条目（config models.hidden；Live 为 nil 的
	// 裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsHidden []string

	// ModelsAllowed 模型白名单原始条目（config models.allowed，issue #68；
	// Live 为 nil 的裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsAllowed []string

	// ModelsAliases 模型映射原始条目（config models.aliases，"客户端名=真实名"；
	// issue #30；Live 为 nil 的裸用/测试路径经 loadLive() 归一化后使用）。
	ModelsAliases []string

	// IPBlacklist 入站 IP 黑名单原始条目（config security.ip_blacklist，issue #244；
	// Live 为 nil 的裸用/测试路径经 loadLive() 归一化后使用）。
	IPBlacklist []string

	// Usage 逐请求用量记录器（可选；nil = 不记录）。
	Usage *usage.Recorder

	// AdminEnabled 为 true 才注册 POST /admin/tasks/{name}/run。缺省关闭。
	AdminEnabled bool
	// MetricsEnabled 为 true 才注册 GET /metrics。缺省关闭。
	MetricsEnabled bool
	// Tasks 手动补跑。nil 时开了 admin 也回 503。
	Tasks TaskRunner
	// Audit 非 nil 时 /admin 操作追加 JSONL。
	Audit *AuditLog
	// BudgetLimit <=0 不拦。按 CST 日累计观测到的 credit。
	BudgetLimit float64
	// BudgetShadow 启动时的试运行开关（运行中可热改，见 SetBudgetShadow）。
	BudgetShadow bool
	// Callers 具名调用方（多 key）；空表时鉴权只认 APIKey，行为与未加这一层前相同。
	Callers []CallerLimit
	// BurstCreditLimit <=0 不拦：5 分钟窗口内累计 credit 达此值即拒（issue #229）。
	BurstCreditLimit float64
	// InboundChatLimit 可选入站 chat 令牌桶 + 并发闸（全 0 = 关闭）。
	InboundChatLimit InboundChatLimitConfig
	// CacheLowRate <=0 不拦：连续 5 轮命中率低于此百分比即冷却 60s（issue #229）。
	CacheLowRate float64
	// RequestLog 请求指标与脱敏 JSONL 归档（可选；nil = 不记录）。
	RequestLog *reqlog.Recorder

	// HeadKeepalive 等上游首帧期间的 SSE 注释帧间隔（server.head_keepalive）。
	// 0 = 关闭（回到「首帧否决窗口内零字节」的旧行为）。见 headkeepalive.go。
	HeadKeepalive time.Duration

	// PseudoStream 伪流式开关（server.pseudo_stream）。见 chatCompletions 流式分支。
	PseudoStream bool

	// BusyRetry 6020/6021 渠道排队时，先在网关内按上游 retry_after 等一轮再试一次
	// （features.busy_retry，默认开）。见 chatCompletions 的 ErrUpstreamBusy 分支。
	BusyRetry bool

	// BusyWaitMax 单次排队等待上限（features.busy_wait_seconds，默认 60s）。
	// <=0 = 不等，直接把排队交给客户端按 Retry-After 退避。
	BusyWaitMax time.Duration

	// RecordClientInfo 是否在请求日志里记录调用来源（客户端 IP / User-Agent）。
	// 来自 logging.request_client_info（缺省 true）；关闭时 reqlog 事件的来源字段
	// 保持为空，归档与面板都不出现来源信息。
	RecordClientInfo bool

	// RecordContext 是否把会话上下文（system + messages）记入请求事件。
	// 来自 logging.request_archive_context（缺省 false）：提示词是用户数据，
	// 默认不落盘。热生效，经 livecfg 快照。
	RecordContext bool

	// TTSEnabled / ASREnabled 官方语音端点的静态回退（features.tts_enabled / asr_enabled）。
	TTSEnabled bool
	ASREnabled bool
	// EmbeddingsEnabled 实验特性 /v1/embeddings 开关的静态回退（features.embeddings_enabled）。
	// Live 非 nil 时以热快照为准；裸用/单测路径用本字段。
	EmbeddingsEnabled bool

	// WatermarkStripEnabled 实验特性「水印裁切」开关的静态回退
	// （features.watermark_strip_enabled，默认关闭）。同上：Live 非 nil 时以热快照为准。
	WatermarkStripEnabled bool

	// ThreeDEnabled 混元 3D 生成开关的静态回退（features.three_d_enabled，默认关闭）。
	// 同上：Live 非 nil 时以热快照为准。
	ThreeDEnabled bool

	// ResponsesStoreMaxBytes /v1/responses 进程内档案总字节上限
	// （server.responses_store_max_bytes，0 = 默认 16MiB）。改动需重启进程。
	ResponsesStoreMaxBytes int64
	// MaxPayloadBytes 入站请求体安全上限（字节，server.max_payload_bytes，默认 8MiB）。
	// 只挡「大到能把进程读死」的上传，不做大请求预拦截（见 bodylimit.go）。启动时读取。
	MaxPayloadBytes int64
	// MaxInflightBodyBytes 全局在途请求体字节预算（server.max_inflight_body_bytes）。
	// 0 = 自动（4×MaxPayloadBytes，封顶 64MiB）。超预算的请求回 503，不静默排队到 OOM。
	MaxInflightBodyBytes int64
	// MaxConcurrentRequests 全局在途请求数上限（server.max_concurrent_requests）。
	// 0 = 默认 256。SSE 写超时之外的第二道兜底：慢客户端/挂死上游不再无限占 goroutine。
	MaxConcurrentRequests int
	// RestrictionHold 11140 风控连坐的全池暂停时长（upstream.restriction_hold_seconds，
	// 默认 1800s；0 = 只保留「命中即停手」）。见 restrict.go。启动时读取。
	RestrictionHold time.Duration
	// Shape 大请求体图片整形（去重/限量/按预算丢最旧，见 shape.go）。
	// 零值 = 关闭；启动时从 WB2A_SHAPE_* 读取（默认不设 = 完全维持现状）。
	Shape ShapeOptions
}

// loadLive 返回当前运行期快照；Live 为 nil 时用静态字段合成。
func (h *Handler) loadLive() livecfg.Snapshot {
	if h.cfg.Live != nil {
		return h.cfg.Live.Load()
	}
	// 白名单静态回退（issue #68）：裸用/单测路径不依赖 Live，与 Hidden 对称。
	allowed, enabled := livecfg.NormalizeAllowedModels(h.cfg.ModelsAllowed)
	return livecfg.Snapshot{
		APIKey:                h.cfg.APIKey,
		SoftCooldown:          h.cfg.SoftCooldown,
		EmbeddingsEnabled:     h.cfg.EmbeddingsEnabled,
		TTSEnabled:            h.cfg.TTSEnabled,
		ASREnabled:            h.cfg.ASREnabled,
		WatermarkStripEnabled: h.cfg.WatermarkStripEnabled,
		ThreeDEnabled:         h.cfg.ThreeDEnabled,
		RecordClientInfo:      h.cfg.RecordClientInfo,
		RecordContext:         h.cfg.RecordContext,
		HiddenModels:          livecfg.NormalizeHiddenModels(h.cfg.ModelsHidden),
		AllowedModels:         allowed,
		AllowlistEnabled:      enabled,
		ModelAliases:          livecfg.NormalizeModelAliases(h.cfg.ModelsAliases),
		IPBlacklist:           livecfg.NormalizeIPBlacklist(h.cfg.IPBlacklist),
	}
}

// ipBlocked 报告入站请求是否命中 security.ip_blacklist（issue #244）。
func (h *Handler) ipBlocked(r *http.Request) bool {
	return h.loadLive().IPBlacklist.Blocks(requestClientIP(r))
}

// modelAlias 查 aliases 映射（issue #30）：客户端名（剥 realm 前缀后的裸名，
// 大小写不敏感）命中映射 → 返回真实模型名（原样，可再带 realm 前缀跨域指向）；
// 未命中 → ("", false)。查找键与 livecfg.NormalizeModelAliases 的归一化口径配对：
// realm+":"+小写裸名。
func (h *Handler) modelAlias(realm, bare string) (string, bool) {
	if bare == "" {
		return "", false
	}
	live := h.loadLive()
	// WB-20：生产路径（livecfg.Holder）带预计算匹配器：精确查表 + 已小写化排序的通配表，
	// 热路径零 ToLower 分配。
	if live.ModelAliasMatcher != nil {
		return live.ModelAliasMatcher.Lookup(realm, bare)
	}
	// 静态配置/测试裸用路径（未经 Holder.Store）：保持原查找语义。
	aliases := live.ModelAliases
	key := strings.ToLower(realm) + ":" + strings.ToLower(bare)
	if target, ok := aliases[key]; ok {
		return target, true
	}
	// 精确键没中再看通配键（`claude-*` 这类）。map 无序，命中多个时按模式更长优先、
	// 同长取字典序，保证 `cn:claude-*` 稳定压过 `*`。
	bestKey, bestTarget := "", ""
	for pattern, target := range aliases {
		if target == "" || !strings.ContainsAny(pattern, "*?") || !wildcardMatch(pattern, key) {
			continue
		}
		if bestKey == "" || len(pattern) > len(bestKey) ||
			(len(pattern) == len(bestKey) && pattern < bestKey) {
			bestKey, bestTarget = pattern, target
		}
	}
	return bestTarget, bestKey != ""
}

// wildcardMatch 大小写不敏感通配：`*` 任意串（含空）、`?` 单字节。
// 双指针 + 单回溯点，零分配；模型名是 ASCII，够用。
func wildcardMatch(pattern, s string) bool {
	p, t := strings.ToLower(pattern), strings.ToLower(s)
	pi, ti, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi, ti = pi+1, ti+1
		case pi < len(p) && p[pi] == '*':
			star, pi, mark = pi, pi+1, ti
		case star != -1:
			pi, mark = star+1, mark+1
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// softCooldown 返回当前生效的软冷却基数（热改优先，<=0 回退默认）。
func (h *Handler) softCooldown() time.Duration {
	if d := h.loadLive().SoftCooldown; d > 0 {
		return d
	}
	if h.cfg.SoftCooldown > 0 {
		return h.cfg.SoftCooldown
	}
	return 600 * time.Second
}

// notFoundCooldown 上游 404 的固定短冷却时长。
// 与 SoftCooldown 分流的原因：404 是上游**偶发**路径缺失，不是"本账号在限流"，
// 若共用 soft_rate（600s 起 + 指数升级），一次偶发 404 会把好账号罚 10 分钟并逐次加倍。
// 故固定 60s 防雪崩即可，不随 soft_rate 配置、也不参与软退避指数。
const notFoundCooldown = 60 * time.Second

// gatewayUnauthorizedReason 网关 401（无效 token）达阈禁用时写入 state.json 的 reason。
// 与 12153 分开写：面板的「禁用原因」是运维第一手线索——看到 12153 会去查 refresh
// 链路，而网关 401 是 token 被边缘直接判无效，只能重新登录。
const gatewayUnauthorizedReason = "401 invalid token (re-login required)"

// ServiceName 网关身份标识。经 /healthz 响应体 service 字段与 X-Service 头同时透出：
// 宿主（如 workbuddy-switch 托管网关子进程）探测同端口的旧服务/其他服务时，对方即使
// 返回 2xx 也不带本标识，宿主据此可识别"假成功"。
const ServiceName = "workbuddy2api"

// Handler 主路由。
type Handler struct {
	cfg Config
	mux *http.ServeMux
	// rescue 内容抢救记忆表：只存「这条输入被哪几步抢救成功过」的哈希与步骤序列，
	// 按 realm/model/模式/提示词/system 文本/tools 隔离，进程内存、重启清零（rescue.go）。
	rescue rescueMemory
	// wafIP WAF IP 级拦截状态机（fail-fast，wafip.go）：短窗多号 WAF 403 →
	// 激活期轮转遇 WAF 403 直接终止（不放大请求量）。进程内状态、重启清零。
	wafIP wafIPGate
	// gw401 并发网关 401 合并（gateway401.go）：同账号并发在途请求同时吃 401 时
	// 只做一次 refresh 求证、只计一次 session dead（issue #438）。进程内状态。
	gw401 gateway401Gate
	// sd12153 业务码 12153（非网关 HTML 401）的并发求证合并：同一在途波次只 refresh
	// 求证一次，避免多并发各刷一次 RT 放大轮换风控。
	sd12153 gateway401Gate
	// restrict 11140 风控连坐保护（restrict.go）：同一域、同一窗口内多个账号被限制就暂停该域派发。
	restrict restrictionGate
	// inboundLimiter 可选入站 chat 限流；nil 指针表示关闭（默认）。
	inboundLimiter atomic.Pointer[inboundChatLimiter]
	// sessionDead 12153 短窗连续多号止损熔断门（session_dead_gate.go）：同域 60s 内
	// 连续 2 个不同且原未禁用账号返回 12153 会话吊销 → 暂停该域派发 2 分钟；任意同域
	// 请求成功提前解除。进程内状态、重启清零。
	sessionDead sessionDeadGate
	taskMu      sync.Mutex
	taskRunning map[string]bool
	// videos 视频任务台账：上游任务只对提交它的账号可见，查询必须回到同一账号；
	// 进程内（重启清空，查询时有界探测自愈），见 videos.go 文件头。
	videoLedger *videoTaskStore
	// videoProbe 台账里没有的任务的探测状态（负缓存 / 全局限速 / 暂停），见 videos_probe.go。
	videoProbe taskProber
	// threeDLedger / threeDProbe 3D 任务台账与探测状态，语义同视频（见 three_d.go / probe.go）。
	threeDLedger *threeDTaskStore
	threeDProbe  taskProber
	budget       *dailyBudget
	callers      *callerGates
	// respStore Responses 有状态档案（store=true / previous_response_id / 子资源
	// GET,DELETE,cancel,input_items）。进程内 TTL 表，重启即丢、不跨副本，语义见
	// responses.go 末尾 responses_store 段落。
	respStore *responsesStore
	// panelBase 面板对外路径前缀（无尾斜杠，cfg.Panel 为 nil 时为空）：外层挂载与
	// IP 黑名单豁免都按它判。面板内部路由仍是 /panel/*。
	panelBase string
	// inflightBody 全局在途请求体字节数（原子预算，见 bodylimit.go）。
	inflightBody atomic.Int64
	// inflightReq 全局在途请求数（上限兜底，见 ServeHTTP）。
	inflightReq atomic.Int64
	// tracePaths 需要挂 requestTrace 的入站路径集合（WB-18：由 routes.go 路由表派生，
	// 替代手抄 isChatEntry——口径见 routes.go 注释）。
	tracePaths map[string]bool
}

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 600 * time.Second // 软限流基数（连续触发按指数退避放大）
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 10 * time.Minute
	}
	if cfg.PromptMode == "" {
		cfg.PromptMode = "custom" // 缺省 custom：网关自有提示词
	}
	h := &Handler{
		cfg:          cfg,
		mux:          http.NewServeMux(),
		taskRunning:  map[string]bool{},
		videoLedger:  newVideoTaskStore(),
		videoProbe:   newTaskProber(videoProbeConfig),
		threeDLedger: newThreeDTaskStore(),
		threeDProbe:  newTaskProber(threeDProbeConfig),
		budget:       newDailyBudget(cfg.BudgetLimit).withShadow(cfg.BudgetShadow),
		callers:      newCallerGates(cfg.Callers),
		respStore:    newResponsesStoreSized(cfg.ResponsesStoreMaxBytes),
	}
	h.budget.setGuards(cfg.BurstCreditLimit, cfg.CacheLowRate)
	h.SetInboundChatLimit(cfg.InboundChatLimit)
	// WB-18：路由表驱动注册 + 同一张表派生 trace 路径集合与面板保留根。
	h.tracePaths = make(map[string]bool)
	for _, rt := range handlerRoutes {
		if rt.enabled != nil && !rt.enabled(h) {
			continue
		}
		h.mux.HandleFunc(rt.pattern, rt.build(h))
		if rt.trace {
			h.tracePaths[routePath(rt.pattern)] = true
		}
	}
	if cfg.Panel != nil {
		base, perr := NormalizePanelPath(cfg.PanelPath)
		if perr != nil {
			base = "/panel" // 配置层已校验；测试/裸用传了非法值就回落缺省
		}
		h.panelBase = base
		// 自定义路径时面板看到的仍是 /panel/*（内部路由与白名单按它写死）。
		h.mux.Handle(base+"/", panelAt(base, cfg.Panel))
	}
	return h
}

// isChatEntry 需要挂 requestTrace 的入站路径（/v1/responses 与 /v1/messages（含 /messages
// 别名）经 r.Clone 转进 chatCompletions 内核，与直连的 /v1/chat/completions 共用同一套
// 行日志/归档/来源采集/X-Request-Id——一视同仁，别再按单路径放行（Codex 走
// /v1/responses，曾因此整类请求无来源、不入归档）。
//
// 进表的标准是「**任何被代理到上游的 POST**」，不是「会不会扣积分」：出图/出视频/3D
// 按上游回执扣积分，不进台账等于面板拿不到这笔钱（issue #249）；检索/抓取/嵌入不扣
// 积分，但同样是一次真实的出网调用，不进台账就成了「出问题面板零痕迹」的盲区
// （issue #275：8 天 22573 条归档里 /v1/search 与 /v1/fetch 一条都没有，免费检索
// 的调用量、失败率、耗时、来源 IP/UA 全部不可见）。这两类只是 credit 记 0，不影响
// 任何记账口径。DeepSeek 形状的别名（/v1/tools/search、/v1/tools/fetch）打的是同一
// 份实现，同样在表内——漏掉它们等于给同一能力留一个「查不到」的后门。
//
// GET 的查询路径（/v1/videos/{id}、/content）刻意不在表里：ServeHTTP 只对 POST 挂
// trace，轮询不扣费，进归档只会把一次生成摊成 N 条 0 积分记录。
// admitBudget 过积分闸并预留额度，拒绝时已写出错误响应并返回 false。chatCompletions
// 与「出图先于对话」的 Responses 入口共用，两处的拒绝形状必须一致。
//
// 放行时返回的 ticket **必须**由调用方无条件释放（defer settle(t,0,false)）：
// 真正的 credit 到请求结束才由 chatStat.done() 走 add 记账，这里只负责把预留退掉；
// 漏掉任何一条返回路径，pending 就永远占着额度，闸会自己锁死自己。
func (h *Handler) admitBudget(w http.ResponseWriter, r *http.Request) (*budgetTicket, bool) {
	t, ok, why := h.budget.admit()
	if ok {
		// 全局闸过了才轮到 per-key 额度：全局都烧不动了，区分是谁在烧没有意义。
		// 超额时把刚发的预留退掉（这张票没被用上），再回 429 + 次日零点。
		if caller := callerOf(r); caller != "" {
			if err := h.callers.checkCredit(caller); err != nil {
				h.budget.settle(t, 0, false)
				var ge *callerGateError
				if errors.As(err, &ge) && ge.retry != "" {
					w.Header().Set("Retry-After", ge.retry)
				}
				writeOpenAIError(w, http.StatusTooManyRequests, "key_quota_exceeded", err.Error())
				return nil, false
			}
		}
		return t, true
	}
	used, limit, _, _ := h.budget.snapshot()
	// 带在途预留：预留也算额度，只报 used 会出现「used 80.00 of 100.00 却被拒」的
	// 假故障——那 20 分正被并发中的请求占着。
	pending, _ := h.budget.budgetInflight()
	code, msg := "daily_budget_exceeded", fmt.Sprintf(
		"daily credit budget exhausted (used %.2f of %.2f, %.2f reserved in flight, resets at 00:00 CST)",
		used, limit, pending)
	if why != "" {
		// 快速闸的拒因自带可读说明，别和「当日用光」混成一句话
		code, msg = "credit_guard_tripped", why
	}
	writeOpenAIError(w, http.StatusTooManyRequests, code, msg)
	return nil, false
}

// budgetAdmittedKey 上游入口（/v1/responses 的托管出图）已经过了积分闸：同一请求后面的对话环节不再判。
// 否则出图入账后累计越过上限，对话一步就会被拒——图扣了钱却交不出去。代价是最多超支一次对话。
type budgetAdmittedKey struct{}

// 模型降级后的「实际模型」按**线协议原值**记：to 就是 applyFallback 写进出站 body 的
// 那个字符串（带不带域前缀都以它为准）。不要在这里自造 realm 前缀——请求侧的 st.model 取
// 客户端/别名解析后的原值（通常是裸名），单边补前缀会让流水行与面板变成
// 「deepseek-v4.1-flash->cn:deepseek-v4-flash」这种两端对不上的写法；域前缀在模型目录、
// 模型锁、请求记录里本来就另有各存的字段，不属于 model_eff 的职责。

func (h *Handler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	// 已 admitted 的请求不再预留第二次（上游入口为出图已经放过一次，见 budgetAdmittedKey）：
	// 同一请求预留两份，等于凭空吃掉一个并发坑位。
	if admitted, _ := r.Context().Value(budgetAdmittedKey{}).(bool); !admitted {
		t, ok := h.admitBudget(w, r)
		if !ok {
			return
		}
		// 兜底释放预留：credit 由 chatStat.done() 的 add 记账，这里只保证任何返回
		// 路径（早退、写响应失败、panic 展开）都不会把 ticket 漏还。
		defer h.budget.settle(t, 0, false)
	}
	// 可选入站限流：超限回 429 + Retry-After，默认关闭不影响吞吐。
	if release, ok := h.admitInboundChat(w); !ok {
		return
	} else {
		defer release()
	}
	newChatRun(h, w, r).execute()
}

// hardCreditMessage 池内无号可试、原因全是积分耗尽时的自有文案（无上游原文可
// 透传的场合；与 gateway_hint 并列，不重复 hint 的「等签到恢复」指向）。
const hardCreditMessage = "all accounts have exhausted upstream credits; retry after credits are restored (daily check-in or add-on packs)"

// maxRetryAfterSec Retry-After 上报上限（秒，10 分钟）。客户端普遍把该头当成
// 「睡多久」的指令（codebuddy CLI 直接 delayMs = retry-after×1000，不设上限），
// 把几十分钟的冷却原样报出去等于让客户端静默挂起；超过上限按上限报，到点重试
// 再拿一次 503 即可（只是选号失败，不打上游）。
const maxRetryAfterSec = 600

// poolBusyRetryAfterSec 全池在途占满时的 Retry-After（秒）。固定值：名额是随请求收尾
// 释放的，无法预估何时空出来；5s 与 upstream_busy 缺省口径一致，够一次对话收尾。
const poolBusyRetryAfterSec = 5

// onlyInFlightFull 本域账号只是「在途名额占满」，没有任何别的拦路成因。
// tried 不在判据里：本轮已试过的号同样是「正在忙」，不该把结论拉回 no_healthy_account。
// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------
