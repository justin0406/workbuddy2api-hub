// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"

	"sync"
	"sync/atomic"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/proxypool"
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
	// restrict 11140 风控连坐保护（restrict.go）：同一域、同一窗口内多个账号被限制就暂停该域派发。
	restrict    restrictionGate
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
	newChatRun(h, w, r).execute()
}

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
	r.cur = newRotationCursor(r.h.cfg.MaxRotate)
	h, w := r.h, r.w
	st := r.st
	rot := r.rot
	cur := r.cur
	// 以下为请求级只读/共享字段的局部别名，便于阶段代码保持原样可读。
	realm := r.realm
	bareModel := r.bareModel
	modelEcho := r.modelEcho
	routeModel := r.routeModel
	clientIP := r.clientIP
	declaredTools := r.declaredTools
	reqHasImage := r.reqHasImage
	peek := r.peek
	sessKey := r.sessKey
	cacheKeyID := r.cacheKeyID
	msgCount := r.msgCount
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
				continue
			} else if to != "" && !r.poolQuotaPair(to) {
				log.Printf("model fallback: %s -> %s (no account for model, 6004 blocked)", r.curModel, to)
				if r.applyFallback(to) {
					st.modelEff = to
					r.resolveSticky()
					// 新模型有自己的一张 tried 表；原模型上试过的账号不会带过去。
					rot.resetAccountTries()
					cur.action = actionNextModel // fallback 不消耗 MaxRotate：下一轮要能真正选到新模型
					continue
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
					continue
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
				return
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
						return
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
							break // 客户端已断连：不必再等
						}
						r.busyWaited = true
						r.modelBlock = blk
						cur.action = actionWaitAndRetry // 等待不算一次换号：槽位留给真正的尝试
						continue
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
					break // 客户端已断连：不必再等
				}
				cur.action = actionWaitAndRetry // 等待不算一次换号：槽位留给真正的尝试
				continue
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
			break
		}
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
				break
			}
			continue // 最后一个名额被并发抢走 → 换号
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
						break
					}
					if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
						h.cfg.Pool.Disable(acct.UID, "refresh session dead")
					} else {
						h.cfg.Pool.NoteError(acct.UID)
					}
					r.fail(acct.UID)
					if !rot.nextBackoff(r.req.Context()) {
						break // ctx 取消：终止轮转（refresh 失败换号退避）
					}
					continue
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
		attemptStarted := time.Now()
		var hopTiming upstream.ChatTiming
		// 11153 记忆：该模型拒过「工具结果后直接跟 user」的历史 → 出站前先补空
		// assistant（aftertools.go），不必每条都先吃一次 400 再重试。
		r.body = r.setBody(upstream.ReplyAfterToolsIfKnown(bareModel, r.body))
		rc, status, respBody, terr := r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &hopTiming)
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
			r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			delay := advisoryResendBase * time.Duration(resend+1)
			log.Printf("WARN: [server] chat acct=%s model=%s: upstream advisory block (11-128), resend %d/%d in %s",
				logfmt.Label(acct.UID, acct.Nickname), bareModel, resend+1, advisoryResendMax, delay)
			if !sleepCtx(r.req.Context(), delay) {
				resendAborted = true // 客户端已断连：别再拿这份 11-128 去罚号
				break
			}
			attemptStarted = time.Now()
			rc, status, respBody, terr = r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &hopTiming)
		}
		st.prep, st.do = hopTiming.Prep, hopTiming.Do
		st.effort = hopTiming.Effort
		st.effortReq = hopTiming.RequestedEffort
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
				r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				log.Printf("WARN: [server] chat acct=%s model=%s: 11115 prompt too long, retry once with max_tokens=%d",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, promptTooLongRetryMaxTokens)
				r.body = r.setBody(nb)
				attemptStarted = time.Now()
				rc, status, respBody, terr = r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &hopTiming)
				st.prep, st.do = hopTiming.Prep, hopTiming.Do
				st.effort, st.effortReq = hopTiming.Effort, hopTiming.RequestedEffort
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
			break
		}
		if uerr == nil && terr != nil {
			// 网络层抖动：只换号，不喂熔断计数（传输层错误对连续失败连坐熔断过于严苛）。
			// 连败兜底（issue #114）：喂连败计数——连不上上游是「不知道原因的失败」，
			// 连败 N 次临时出池，单次/偶发不罚（NoteFailures 内部达阈才动作）。
			// 上游 client 已打 transport error 日志。
			r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
			st.status = http.StatusServiceUnavailable
			r.lastErr = terr
			if proxypool.IsError(terr) {
				break
			}
			// 客户端已断连（人走了）例外：传输错误是断连的**结果**，不是这个号的
			// 错——喂连败会把每次断连都记到当时被选中的号上，几次之后整池逐个被
			// 降权、且边降边被后续重试刷新，表现为「账号永远解不了封」；换号也只是
			// 白打上游。真传输抖动（ctx 未取消）照旧计罚。
			if r.req.Context().Err() != nil {
				st.outcome = reqlog.OutcomeInterrupted
				r.fail(acct.UID)
				break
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
				break
			}
			if !sleepCtx(r.req.Context(), egressBackoff(streak, egressBackoffBase)) {
				break // ctx 取消：终止轮转（传输层错误换路退避）
			}
			continue
		}
		if status >= 400 {
			r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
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
				return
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
					continue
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
				continue
			}
			// 内容拦截误报（passthrough/append 模式）：走抢救阶梯。抢救有自己的 3 次预算，
			// 不占 MaxRotate 名额（actionNextSameAcct 退掉本轮槽位），所以外层总调用上限是 MaxRotate+3。
			// 每一层都只在本来就会失败的请求上多花一次上游调用，正常流量零影响。
			// 内容问题非账号问题：applyErrorPolicy 不罚账号（见 ErrContentBlocked 分支）。
			if kind == upstream.ErrContentBlocked && r.rescueBlocked() {
				rot.untry(acct.UID, r.curModel)
				r.releaseHeld()
				cur.action = actionNextSameAcct
				continue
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
				return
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
				return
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
				return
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
							break // 客户端已断连：不必再等
						}
						r.queueWaited = true
						rot.untry(acct.UID, r.curModel) // 排队不是账号过错：等完允许再试同一个号
						cur.action = actionWaitAndRetry // 等待不算一次换号：槽位留给真正的尝试
						continue
					}
					break
				}
				if !rot.nextBackoff(r.req.Context()) {
					break // ctx 取消：终止轮转（排队满载换号退避）
				}
				continue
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
				return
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
						break // 客户端已断连：不必再试
					}
					r.failKeepBinding(acct.UID)
					rot.paramInvalidRetryUID = acct.UID // 下一轮钉死同号（保住前缀缓存）
					cur.action = actionNextSameAcct     // 重试不消耗 MaxRotate 槽位
					continue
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
				return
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
				continue
			}
			// 11140 风控连坐（restrict.go）：上游判的是设备/出口而不是单个账号，换号等于
			// 把下一个号也送进去 → 就地停手，并把这次限制喂给所属域的暂停判定。
			if h.noteRestriction(acct, kind, string(respBody)) {
				break
			}
			// WAF IP 级 fail-fast（优先于 rotateBackoff 退避——IP 级拦截时退避无意义）：
			// 该次 WAF 403 喂入 IP 级状态机，若激活（短窗多号命中，IP 被拦而非账号）
			// 则立即终止轮转——继续换号只会把请求放大 MaxRotate 倍打同一出口 IP，
			// 加重风控。账号级软冷却已在上方 applyErrorPolicy 照常记账。
			if kind == upstream.ErrWafBlock && h.wafIP.noteWaf(acct.UID) {
				break
			}
			if !rot.nextBackoff(r.req.Context()) {
				break // ctx 取消：终止轮转（分类错误换号退避）
			}
			continue
		}
		// 成功才带头。uid 是十六进制，昵称可能非 ASCII，不入头。
		w.Header().Set("X-Wb-Account", acct.UID)
		if !peek.Stream {
			r.noteSuccess(acct)
		}
		if peek.Stream && !h.cfg.PseudoStream {
			// 流式：透传结束后立即关闭上游 body，避免 defer 在轮转场景下堆积 fd。
			st.status = http.StatusOK
			// 截断自动续写（见 continue.go）：上游 finish_reason=length 且为纯文本/推理
			// 段时，同账号同模型补发「已输出内容+续写指令」，多段拼成一条客户端可见流。
			// 显式限额 / 工具参数截断 / 续写请求失败 → 自动降级为今天的截断终态。
			// 本轮生效档位对应的输出预算下限：续写/救援段从原始 body 重建，靠它把
			// max_tokens 补回可用值（与出站抬额度同一口径、按目录封顶，见 upstream.OutputBudgetFloor）。
			cont := newContinueReaderWithFloor(r.req.Context(), h.cfg.Upstream, acct, r.body, clientIP, r.chatMeta.ForAccount(acct.UID), rc,
				h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, hopTiming.Effort))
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
				r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				log.Printf("WARN: [server] stream acct=%s model=%s: 上游在正文前卡死（%v），同号重开一次",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, stall)
				cont.Close()
				if rc != nil {
					rc.Close()
				}
				attemptStarted = time.Now()
				rc2, status2, _, terr2 := r.chatStreamTry(acct, r.body, clientIP, r.chatMeta, &hopTiming)
				if terr2 == nil && status2 < 400 && rc2 != nil {
					rc = rc2
					st.prep, st.do = hopTiming.Prep, hopTiming.Do
					st.effort, st.effortReq = hopTiming.Effort, hopTiming.RequestedEffort
					cont = newContinueReaderWithFloor(r.req.Context(), h.cfg.Upstream, acct, r.body, clientIP, r.chatMeta.ForAccount(acct.UID), rc,
						h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, hopTiming.Effort))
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
				r.recordAttempt(acct.UID, bd, bc, bhc, attemptStarted, 0)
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
						continue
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
							continue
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
						return
					}
					r.lastErr = &upstream.Error{Kind: kind, Msg: hv.Payload}
					log.Printf("WARN: [server] stream acct=%s model=%s: upstream error frame before first byte kind=%s payload=%s (rotating)",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(hv.Payload, 200))
					// 11140 风控限制与 HTTP 路径同口径：就地停手，不把下一个号也送进去。
					if h.noteRestriction(acct, kind, hv.Payload) {
						break
					}
				}
				if !rot.nextBackoff(r.req.Context()) {
					break // ctx 取消：终止轮转（首帧否决换号退避）
				}
				continue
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
			r.recordAttempt(acct.UID, bill, credit, hasCredit, attemptStarted, stats.TTFB())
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
			return
		}
		// 伪流式：先聚合、成功后再合成 SSE。断流/空完成发生在客户端零内容阶段，
		// 因此可以按账号轮转换号；聚合期间只写 SSE 注释帧保活。
		var pseudoResp map[string]any
		var pseudoQuotaPct int
		var pseudoQuotaReset time.Time
		pseudoQuotaOK := false
		if peek.Stream {
			st.status = http.StatusOK
			cont := newContinueReaderWithFloor(r.req.Context(), h.cfg.Upstream, acct, r.body, clientIP, r.chatMeta.ForAccount(acct.UID), rc,
				h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, hopTiming.Effort))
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
				r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				// 调用方先走了（前置 CDN 回源超时、AsyncOpenAI 类客户端 timeout、用户点停止）：
				// 上游当时还在正常输出，网关也没出错——与同步路径同口径先判 ctx 再决定处置，
				// 不罚号、不换号（此前 fail() 在 ctx 判定之前，EdgeOne 15s 回源超时那类
				// 客户端中断会把账号记成失败）。
				if cerr := r.req.Context().Err(); cerr != nil {
					log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 调用方断开（%v），上游输出已丢弃",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, cerr)
					st.status = 499
					st.outcome = reqlog.OutcomeInterrupted
					break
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
						return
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
							continue
						}
					}
					r.lastErr = &upstream.Error{Kind: kind, Msg: fe.Payload}
					log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: upstream error frame kind=%s payload=%s (rotating)",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
					// 11140 风控限制与 HTTP / 首帧否决路径同口径：就地停手，
					// 不把下一个号也送进去。
					if h.noteRestriction(acct, kind, fe.Payload) {
						break
					}
					if !rot.nextBackoff(r.req.Context()) {
						break // ctx 取消：终止轮转（流内错误帧换号退避）
					}
					continue
				}
				// 非错误帧的聚合失败（断流 / 解析失败）：客户端零内容，罚号并换号。
				r.fail(acct.UID)
				log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 聚合失败（客户端零内容）换号: %s",
					logfmt.Label(acct.UID, acct.Nickname), bareModel, logfmt.Truncate(aerr.Error(), 200))
				if !rot.nextBackoff(r.req.Context()) {
					break
				}
				continue
			}
			if upstream.EmptyCompletion(pseudoResp) {
				r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
				st.status = http.StatusServiceUnavailable
				st.outcome = reqlog.OutcomeStreamError
				r.lastErr = errors.New("empty upstream completion")
				r.fail(acct.UID)
				log.Printf("WARN: [server] pseudo-stream acct=%s model=%s: 空完成（零正文/零工具）换号",
					logfmt.Label(acct.UID, acct.Nickname), bareModel)
				if !rot.nextBackoff(r.req.Context()) {
					break
				}
				continue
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
				r.recordAttempt(acct.UID, pool.TokenUsageDelta{}, 0, false, attemptStarted, 0)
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
					return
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
						return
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
							continue
						}
					}
					r.lastErr = &upstream.Error{Kind: kind, Msg: fe.Payload}
					log.Printf("WARN: [server] sync acct=%s model=%s: upstream error frame kind=%s payload=%s (rotating)",
						logfmt.Label(acct.UID, acct.Nickname), bareModel, kind, logfmt.Truncate(fe.Payload, 200))
					// 11140 风控限制与 HTTP / 首帧否决路径同口径：就地停手，
					// 不把下一个号也送进去。
					if h.noteRestriction(acct, kind, fe.Payload) {
						break
					}
					if !rot.nextBackoff(r.req.Context()) {
						break // ctx 取消：终止轮转（流内错误帧换号退避）
					}
					continue
				}
				// 上游流解析失败：客户端还没看到任何输出，回 502 并告知原因。
				// 与流式空流那条 WARN 对称——此前这条只写响应不落日志，运维侧只能看到
				// 一行 sync 502，无从判断是上游空体还是别的（同一失败在流式路径有 WARN）。
				log.Printf("WARN: [server] sync acct=%s model=%s: upstream parse failed: %v", logfmt.Label(acct.UID, acct.Nickname), bareModel, aerr)
				writeOpenAIError(w, http.StatusBadGateway, "upstream_parse", aerr.Error())
				st.status = http.StatusBadGateway
				st.outcome = reqlog.OutcomeHTTPError
				return
			}
		}
		// 空截断救援（见 starved.go）：额度被思考吃光、正文零字节。非流式这一侧
		// 没有 continueReader，救援在这里做——同预算关思考重发一次、重新聚合。
		// billUsage 救援重发成功时两次调用 usage 的纯求和（记账口径，与流式 continueReader.billed
		// 同理）：被丢弃的首个聚合体也是一次计费的上游调用。nil = 只有一次调用，按 resp 记。
		var billUsage map[string]any
		if aggregateStarved(resp) && bodyHasOutputLimit(r.body) {
			if rb, ok := starvedRetryBodyWithFloor(r.body, h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, hopTiming.Effort)); ok {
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
					h.cfg.Upstream.OutputBudgetFloor(acct.Realm(), r.curModel, hopTiming.Effort)); ok {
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
			r.recordAttempt(acct.UID, ud, credit, hasCredit, attemptStarted, 0)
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
			return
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
		r.recordAttempt(acct.UID, ud, credit, hasCredit, attemptStarted, 0)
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
				return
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
		return
	}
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
