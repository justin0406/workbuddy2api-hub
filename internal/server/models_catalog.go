package server

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// dynamicModelsCache 动态模型缓存。
var dynamicModelsCache struct {
	sync.RWMutex
	ids      []upstream.ModelInfo
	fetched  time.Time // 最近一次成功拉取时间
	lastFail time.Time // 最近一次拉取失败时间（负缓存）
}

const (
	// dynamicModelsTTL 模型目录缓存时长。曾是 1h；缩到 10min 对齐「面板实时、
	// API 缓存」的漂移痛点（PR #38 报告）：目录新增模型时面板立即可见，公开
	// /v1/models 最多滞后一个 TTL。再短就不值得——每次失效都是 2 次上游探测。
	dynamicModelsTTL        = 10 * time.Minute
	modelsFetchFailCooldown = 5 * time.Minute
)

// models 返回模型列表：纯动态（缓存 10min），失败/无号返回空列表（无静态兜底——
// 拉不出目录即意味着上游不可用，假名单只会让客户端选到 11102 的模型）。
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	entries := h.modelList()
	// 双协议共用端点：Anthropic SDK 要的是 {data:[{type,id,display_name,created_at}]}，
	// OpenAI 系要 {object:"list",data:[...]}。按原始凭据/版本头分派（见 wantsAnthropicShape）。
	if wantsAnthropicShape(r) {
		writeJSON(w, http.StatusOK, anthropicModelList(entries, r))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   entries,
	})
}

// fmtCreditsPrefix 从上游 credits 原文提取倍率并格式化为 "[x0.05 credit]"。
// 上游格式不统一："x0.05 credits" / "x0.29" / "x0.00 credits" 等，
// 统一提取 x数字 部分，去 "credits" 后缀。
func fmtCreditsPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "credits")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return "[" + s + " credit]"
}

// applyModelInfoFields 把上游模型对象全字段（ModelInfo）按「空值省略」写出规则
// 合入 /v1/models 条目：name/description/credits/tags/vendor/能力旗标/
// max_allowed_size/reasoning_effort/reasoning_summary。CN 动态分支与 global
// 探测命中分支共用（两域模型对象同构），保证输出字段集一致。
// 不覆盖 id/object/created/owned_by 及调用方先前写好的基础字段；上游未下发的
// 字段（零值）整体省略——不编造。
func applyModelInfoFields(entry map[string]any, mi upstream.ModelInfo) map[string]any {
	if mi.Name != "" {
		entry["name"] = mi.Name
	}
	if mi.Description != "" {
		// 积分倍率前缀：从 "x0.05 credits" / "x0.29" 等格式提取纯数字，
		// 统一为 "[x0.05 credit]" 前缀拼入 description，方便下游面板直接展示。
		if mi.Credits != "" {
			entry["description"] = fmtCreditsPrefix(mi.Credits) + " " + mi.Description
		} else {
			entry["description"] = mi.Description // descriptionZh 中文描述
		}
	}
	if mi.Credits != "" {
		entry["credits"] = mi.Credits // 积分倍率原文（如 "x0.05"），仅展示
	}
	if len(mi.Tags) > 0 {
		entry["tags"] = mi.Tags
	}
	// 付费层级（issue #235）：官方 badge 原文，如 global「Pro Only」/ CN「订阅优先」。
	// 只标注不过滤——层级是账号级属性，列表是全池共享的。
	if mi.Tier != "" {
		entry["tier"] = mi.Tier
	}
	if mi.Vendor != "" {
		entry["vendor"] = mi.Vendor
	}
	if mi.IsDefault {
		entry["is_default"] = true
	}
	// 限时优惠（上游 modelPromotions）：credits 是**牌价**，promo_* 是当前生效折扣。
	// 这两个字段原先只在 /panel/api/models 里透出，OpenAI 兼容端点看不到——而第三方
	// 启动器/客户端恰恰只读 /v1/models 来判断「这个模型现在是不是免费」（issue #203）。
	// 口径与面板一致：PromoFactor 为 nil 表示上游没给可计算的折扣（例如「错峰使用」
	// 只有标签没有系数），此时不写 promo_factor，但仍写标签。
	if mi.PromoFactor != nil {
		entry["promo_factor"] = *mi.PromoFactor
		entry["promo_credits"] = mi.PromoCredits
	}
	if mi.PromoLabel != "" {
		entry["promo_label"] = mi.PromoLabel
	}
	if mi.SupportsImages {
		entry["supports_images"] = true // 多模态能力透出
	}
	if mi.SupportsReasoning {
		entry["supports_reasoning"] = true
		if mi.CanDisableThinking {
			entry["can_disable_thinking"] = true
		}
	}
	if mi.SupportsToolCall {
		entry["supports_tool_call"] = true
	}
	if mi.OnlyReasoning {
		entry["only_reasoning"] = true
	}
	if mi.MaxAllowedSize > 0 {
		entry["max_allowed_size"] = mi.MaxAllowedSize
	}
	if mi.ReasoningEffort != "" {
		entry["reasoning_effort"] = mi.ReasoningEffort
	}
	if mi.ReasoningSummary != "" {
		entry["reasoning_summary"] = mi.ReasoningSummary
	}
	// context_window 上游 5.9.3 的上下文档位可选项（contextWindow.defaultLength /
	// supportedLengths）。与 max_allowed_size / max_input_tokens 是不同口径：后两者是
	// 当前生效上限，这里列的是客户端**可切换**的档位（如 gpt-6-astra 400000/1000000）。
	// 上游没声明（两域多数模型都没有）就整体省略——不输出空数组冒充"不支持长上下文"。
	if len(mi.ContextWindowSupported) > 0 {
		cw := map[string]any{"supported": mi.ContextWindowSupported}
		if mi.ContextWindowDefault > 0 {
			cw["default"] = mi.ContextWindowDefault
		}
		entry["context_window"] = cw
	}
	return entry
}

// hiddenModel 报告 (realm, 裸模型名) 是否被 config models.hidden 隐藏。
//
// 黑名单语义是「这个模型对本网关不存在」：列表不列、点名调用直接拒绝。四个生效点
// （cn 对话列表 / global 对话列表 / 出图单列 / chat 与出图入口）共用本判据，避免
// 各写一份 map 查表而漏掉某一处——漏一处就等于黑名单可被绕过。
// callerNameKey 具名调用方名字在请求 ctx 里的键（只有配了 callers 且认出身份才有）。
type callerNameKey struct{}

// callerOf 取当前请求的具名调用方；空串表示全局 key（不受 per-key 白名单与额度约束）。
func callerOf(r *http.Request) string {
	if r == nil {
		return ""
	}
	if v := r.Context().Value(callerNameKey{}); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func (h *Handler) hiddenModel(realm, bare string) bool {
	if bare == "" {
		return false
	}
	_, hide := h.loadLive().HiddenModels[realm+":"+bare]
	return hide
}

// allowedModel 报告 (realm, 裸模型名) 是否被 config models.allowed 白名单放行（issue #68）。
//
// 白名单语义是「不在白名单 = 对本网关不存在」：未启用（空配置/全空条目）恒为
// true（默认放行全部，向后兼容）；启用时非白名单条目一律 false。四个生效点
// （cn 对话列表 / global 对话列表 / 出图单列 / chat 与出图入口点名）全部只经由
// 本谓词——与 hiddenModel 同一单点收敛教训：漏一处判据就等于白名单可被绕过。
func (h *Handler) allowedModel(realm, bare string) bool {
	snap := h.loadLive()
	if !snap.AllowlistEnabled {
		return true
	}
	if bare == "" {
		return false
	}
	_, ok := snap.AllowedModels[realm+":"+bare]
	return ok
}

// modelList 模型列表：CN 模型输出统一加 "cn:" 前缀（gateway 路由协议，与 resolveModel
// 对称）；global.enabled=true 时追加 global: 前缀的国际版名单。
// 纯动态：动态拉取失败/无号 → 该域空列表，无静态兜底。
func (h *Handler) modelList() []map[string]any {
	out := make([]map[string]any, 0)
	for _, mi := range h.fetchDynamicModels() {
		// 白名单过滤（issue #68）：启用时不在白名单的模型不进 cn 对话列表。
		if !h.allowedModel("cn", mi.ID) {
			continue
		}
		if h.hiddenModel("cn", mi.ID) {
			continue
		}
		entry := map[string]any{
			"id":       "cn:" + mi.ID,
			"object":   "model",
			"created":  1753600000,
			"owned_by": "workbuddy",
		}
		// context_length / max_output_tokens 四级查找（upstream.model_catalog）：
		// 上游动态值（maxInputTokens/maxOutputTokens）权威 → 静态种子表 →
		// model.json 本地缓存 → models.dev 按需拉取（异步不阻塞本次响应，拉到后
		// 写 model.json 供下次命中）→ 1M 兜底 / max_output_tokens 省略。
		// 上游零值不再透出假 131072（误导 Codex/ZCode 等按 context_length 提前
		// 截断、白白丢上下文）。
		entry["context_length"] = upstream.ContextWindowListingV4(mi.ID, mi.ContextWindow, h.cfg.Upstream.HTTP)
		if mo, ok := upstream.MaxOutputTokensListingV4(mi.ID, mi.MaxTokens, h.cfg.Upstream.HTTP); ok {
			entry["max_output_tokens"] = mo
		}
		// 上游模型对象全字段透出（name/描述/标签/倍率/能力旗标等，空值省略）。
		entry = applyModelInfoFields(entry, mi)
		// effort 能力透出——远端 supportedEfforts 权威，缺失落到 CN 静态兜底表
		// （客户端可发现档位，不再盲传）。无档位 → 省略字段。
		// 固定档模型（上游只报 default_effort、没有 supportedEfforts，如
		// mimo-v2.6-pro）：把该默认档当唯一支持档声明出去，客户端看到「只有这一档」
		// 而不是空列表——面板侧同一口径（单档下拉）。
		efforts, def := upstream.EffortListing("cn", mi.ID, mi.Efforts, mi.DefaultEffort)
		if efforts == nil && mi.SupportsReasoning && mi.DefaultEffort != "" {
			efforts, def = []string{mi.DefaultEffort}, mi.DefaultEffort
		}
		if efforts != nil {
			entry["reasoning_supported_efforts"] = efforts
			if def != "" {
				entry["reasoning_default_effort"] = def
			}
			h.declareReasoning(entry, "cn", mi.ID, efforts)
		}
		// models.dev 形状的能力声明（modalities/limit/tool_call/reasoning/
		// reasoning_options）：纯追加，原有字段一个不动；给只认 models.dev 词表的
		// 下游（magpie 等）一份读得懂的声明。同源派生见 applyModelsDevShape 注释。
		applyModelsDevShape(entry, mi, efforts, false)
		out = append(out, entry)
	}
	// global 模型名单：仅 GlobalEnabled=true 时列出（逃生门）。
	// 名单 = 纯动态探测结果（fetchGlobalModels，失败/无号 → 空）。
	if h.cfg.GlobalEnabled {
		// global 域 effort 能力三级查找：探测下发桶（权威）→ 静态兜底表 → 省略。
		// 先 fetchGlobalModels（内部探测并落 effort 桶），再按 id 取快照。
		globalIDs, globalAccount := h.fetchGlobalModels()
		// 探测对象形态的全字段条目（与 fetchGlobalModels 共享同一次探测缓存）：
		// 命中 id 才透出富字段；窄表/失败 → nil，按裸 ID 条目输出（不编造字段）。
		// globalAccount 为 nil（无 global 号）时返回 nil，跳过富字段映射。
		globalInfos := map[string]upstream.ModelInfo{}
		for _, mi := range h.cfg.Upstream.FetchGlobalModelInfos(globalAccount) {
			globalInfos[mi.ID] = mi
		}
		globalEfforts, globalDefaults := h.cfg.Upstream.GlobalEffortSnapshot()
		for _, id := range globalIDs {
			// 白名单过滤（issue #68）：global 列表与 cn 同判据。
			if !h.allowedModel("global", id) {
				continue
			}
			if h.hiddenModel("global", id) {
				continue
			}
			entry := map[string]any{
				"id":       "global:" + id,
				"object":   "model",
				"created":  1753600000,
				"owned_by": "workbuddy",
			}
			// context_length / max_output_tokens 四级查找（与 CN 动态分支同口径）。
			var remoteCtx, remoteOut int64
			var info upstream.ModelInfo
			hasInfo := false
			if mi, ok := globalInfos[id]; ok {
				info, hasInfo = mi, true
				entry = applyModelInfoFields(entry, mi)
				remoteCtx, remoteOut = mi.ContextWindow, mi.MaxTokens
			}
			entry["context_length"] = upstream.ContextWindowListingV4(id, remoteCtx, h.cfg.Upstream.HTTP)
			if mo, ok := upstream.MaxOutputTokensListingV4(id, remoteOut, h.cfg.Upstream.HTTP); ok {
				entry["max_output_tokens"] = mo
			}
			// 固定档模型与 CN 分支同口径：只报默认档、没有档位表时，把该默认档
			// 当唯一支持档声明（否则 global 列表上这类模型看起来「没有思考能力」）。
			efforts, def := upstream.EffortListing("global", id, globalEfforts[id], globalDefaults[id])
			if efforts == nil && hasInfo && info.SupportsReasoning && info.DefaultEffort != "" {
				efforts, def = []string{info.DefaultEffort}, info.DefaultEffort
			}
			if efforts != nil {
				entry["reasoning_supported_efforts"] = efforts
				if def != "" {
					entry["reasoning_default_effort"] = def
				}
				h.declareReasoning(entry, "global", id, efforts)
			}
			// models.dev 形状与 CN 分支同口径；hasInfo=false 时连能力字段都没有，
			// 不追加（按裸 ID 输出，不编造）。
			if hasInfo {
				applyModelsDevShape(entry, info, efforts, false)
			}
			out = append(out, entry)
		}
	}
	// 出图模型（目录里被 tag 剔掉的 text-to-image / image-to-image）：对话列表照旧不含它们，
	// 这里以 image_generation=true 单列——客户端据此发现可用的出图模型名，不会误发对话。
	out = append(out, h.generationModelEntries()...)
	// 付费变体（ModelRateLimitCap.paidId）：官方客户端把付费档并进免费那一行，
	// 所以它不在客户端菜单里；但网关用户可以显式点名它、按积分续跑（#310），
	// 不列出来客户端就发现不了。与出图条目同形态：纯附加字段，不改既有条目。
	// 若付费变体本身也出现在主目录中（如 cn:hy4flash），跳过重复条目。
	seenIDs := make(map[string]bool, len(out))
	for _, e := range out {
		if id, _ := e["id"].(string); id != "" {
			seenIDs[id] = true
		}
	}
	for _, e := range h.paidVariantEntries() {
		id, _ := e["id"].(string)
		if id != "" && seenIDs[id] {
			continue
		}
		if id != "" {
			seenIDs[id] = true
		}
		out = append(out, e)
	}
	disambiguatePromoNames(out)
	return out
}

// disambiguatePromoNames 给「同域内与兄弟模型重名」的优惠条目补上标签：
// 上游 hy4-flash-free 与 hy4-flash 都叫「Hy4 flash」，而一个 0 分、一个 x0.03——
// 只认 name 的客户端里这两行长一样，选了免费那行的可能实际发出付费 id（issue #286）。
// 名字唯一的条目不碰（多数优惠模型如 glm-5.2 夜间折扣没有同名兄弟）；跨域同名也不碰，
// id 前缀本来就不同。
func disambiguatePromoNames(list []map[string]any) {
	key := func(e map[string]any) string {
		id, _ := e["id"].(string)
		realm, name := id, ""
		if i := strings.IndexByte(id, ':'); i >= 0 {
			realm = id[:i]
		}
		name, _ = e["name"].(string)
		return realm + "|" + name
	}
	count := map[string]int{}
	for _, e := range list {
		count[key(e)]++
	}
	for _, e := range list {
		name, _ := e["name"].(string)
		label, _ := e["promo_label"].(string)
		if name == "" || label == "" || count[key(e)] < 2 {
			continue
		}
		e["name"] = name + "（" + label + "）"
		count[key(e)]-- // 同名同标签的兄弟只改一条，够区分即可
	}
}

// generationModelEntries /v1/models 里的出图模型条目（来自最近一次目录解析的旁路留存，
// 零额外上游请求；尚未探测过该域时为空）。字段只给确定值：不编 context/output。
func (h *Handler) generationModelEntries() []map[string]any {
	if h.cfg.Upstream == nil {
		return nil
	}
	realms := []string{"cn"}
	if h.cfg.GlobalEnabled {
		realms = append(realms, "global")
	}
	var out []map[string]any
	for _, realm := range realms {
		for _, mi := range h.cfg.Upstream.GenerationModels(realm) {
			// 图片与视频都单列（视频走 /v1/videos/generations）：客户端据此发现可用模型名，
			// 不会误发对话请求。其它 kind（对话模型）照旧不在这里出现。
			kind := mi.GenerationKind
			if kind != "image" && kind != "video" {
				continue
			}
			// 黑名单同样管出图单列：列表里留着它等于告诉客户端「这个能用」。
			if h.hiddenModel(realm, mi.ID) {
				continue
			}
			// 白名单同样管出图单列（issue #68）：白名单外的出图模型不该被发现。
			if !h.allowedModel(realm, mi.ID) {
				continue
			}
			entry := map[string]any{
				"id":       realm + ":" + mi.ID,
				"object":   "model",
				"created":  1753600000,
				"owned_by": "workbuddy",
			}
			if kind == "video" {
				entry["video_generation"] = true
			} else {
				entry["image_generation"] = true
			}
			entry = applyModelInfoFields(entry, mi)
			// 媒体模型没有上下文/输出（limit 自然省略）。modalities.output 按 kind 写：
			// 图片 ["image"]、视频 ["video"]（共用函数只管看图/出图，视频这里覆盖一次）。
			applyModelsDevShape(entry, mi, nil, kind == "image")
			if kind == "video" {
				if mod, ok := entry["modalities"].(map[string]any); ok {
					mod["output"] = []string{"video"}
				}
			}
			out = append(out, entry)
		}
	}
	return out
}

// paidVariantEntries /v1/models 里的付费变体条目（来自目录解析时旁路留存的
// ModelRateLimitCap.lines，零额外上游请求；尚未探测过该域时为空）。
//
// 官方客户端把它并进 freeId 那一行、撞免费额度后自己切过去，所以这些 id 不在
// 菜单里（clientpick.allows 照旧滤掉，不进 auto/preset 候选链）；但网关用户
// 点名就能调，只能靠试才发现得不偿失（#310）。名字加「（付费）」后缀：它与
// 免费档同名时，客户端下拉里两行长得一样，选错就悄悄按积分计费。
func (h *Handler) paidVariantEntries() []map[string]any {
	if h.cfg.Upstream == nil {
		return nil
	}
	realms := []string{"cn"}
	if h.cfg.GlobalEnabled {
		realms = append(realms, "global")
	}
	var out []map[string]any
	for _, realm := range realms {
		for _, mi := range h.cfg.Upstream.PaidVariantModels(realm) {
			if h.hiddenModel(realm, mi.ID) || !h.allowedModel(realm, mi.ID) {
				continue
			}
			entry := map[string]any{
				"id":              realm + ":" + mi.ID,
				"object":          "model",
				"created":         1753600000,
				"owned_by":        "workbuddy",
				"paid_variant_of": realm + ":" + mi.PaidVariantOf,
			}
			entry = applyModelInfoFields(entry, mi)
			if mi.Name != "" {
				entry["name"] = mi.Name + "（付费）"
			}
			out = append(out, entry)
		}
	}
	return out
}

// fetchGlobalModels 返回 global 模型名单（纯动态探测结果）及被探测账号。
// 缓存/失败回落/多号顺延封在 upstream.FetchGlobalModelsAny（内部 1h + 5min 负缓存，
// 首号失败顺延下一个号，最多 upstream.CatalogProbeAccounts 个）。
// 本方法只负责"何时探测"：池中无 global 账号 → 空名单 + nil 账号（零上游调用）。
// 返回的 acct 供调用方在同一账号上取富 ModelInfo（FetchGlobalModelInfos 与
// FetchGlobalModels 共享缓存，不会触发第二次上游探测）。
// GlobalEnabled=false 时 modelList 已不进入本分支（逃生门在调用方 gate）。
func (h *Handler) fetchGlobalModels() ([]string, *auth.Auth) {
	accts := h.cfg.Pool.RealmAuths("global", upstream.CatalogProbeAccounts)
	if len(accts) == 0 {
		return nil, nil
	}
	names, used := h.cfg.Upstream.FetchGlobalModelsAny(accts)
	return names, used
}

// fetchDynamicModels 从可用 CN 账号拉模型列表（含 contextWindow/maxTokens），
// 缓存 10min。首号探测失败顺延下一个号（最多 upstream.CatalogProbeAccounts 个），
// 全失败才进负缓存。
// 选号与 /panel/api/models 完全同口径（AvailableUIDsForRealm("cn") 顺延 + AuthByUID），
// 而非 Pool.Pick()：Pick 无 realm 过滤，混合池里可能选中 global 号去打 CN 端点，
// 表现为偶发失败/面板与 /v1/models 两套目录（PR #38 报告并给出的选号修复）。
// 缓存 + 5min 负缓存按既有语义**保留**（#38 原案整体删除缓存被拒）：公开端点逐请求
// 实时拉取 = 每次 2 个上游探测，客户端周期性刷新模型列表会持续打上游；上游故障时
// 无冷却窗口，客户端重试即放大请求量——负缓存正是为此设计（见 handler_test 吸收
// 上游 9832283 的注释）；且 cachedModelsSnapshot（gateway_hint 判定）依赖缓存写入。
func (h *Handler) fetchDynamicModels() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	if len(dynamicModelsCache.ids) > 0 && time.Since(dynamicModelsCache.fetched) < dynamicModelsTTL {
		out := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return out
	}
	// 失败负缓存：冷却期内不再请求上游。
	if !dynamicModelsCache.lastFail.IsZero() && time.Since(dynamicModelsCache.lastFail) < modelsFetchFailCooldown {
		stale := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		return stale
	}
	dynamicModelsCache.RUnlock()

	accts := h.cfg.Pool.RealmAuths("cn", upstream.CatalogProbeAccounts)
	if len(accts) == 0 {
		return nil
	}
	infos, _, err := h.cfg.Upstream.FetchModelsFirstOK(accts)
	if err != nil || len(infos) == 0 {
		// 拉取失败只进负缓存（5min lastFail），不 NoteError：NoteError 喂的是 chat
		// 熔断器，models 端点偶发 5xx 跨界惩罚 chat 通道健康的账号；
		// models 拉取失败 ≠ 账号 chat 不可用。
		// 只在真正打上游失败时记一行（负缓存期内前面已直接 return，不会刷屏）：
		// 此前这里静默，CN 域不可达时 /v1/models 只剩 global 模型却毫无线索。
		if err == nil {
			err = fmt.Errorf("models api returned empty list")
		}
		log.Printf("WARN: [server] /v1/models: CN 模型目录拉取失败（%s 内不再重试，先沿用上次成功快照）: %v",
			modelsFetchFailCooldown, err)
		dynamicModelsCache.Lock()
		dynamicModelsCache.lastFail = time.Now()
		stale := dynamicModelsCache.ids
		dynamicModelsCache.Unlock()
		// 失败回退：TTL 已过也先沿用上次成功快照——直接返回空会让 /v1/models 的
		// cn: 段整段消失（客户端缓存随之清空），等下一次拉取成功才回来。
		return stale
	}
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = infos
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{} // 成功则清空负缓存
	dynamicModelsCache.Unlock()
	return infos
}

// cachedModelsSnapshot 只读模型目录缓存（TTL 内快照）；缓存冷/空 → nil。
// 不发起任何上游调用（hint 判定用：错误路径加一次 FetchModels 网络调用既拖慢
// 错误响应、又污染上游调用语义）。
func cachedModelsSnapshot() []upstream.ModelInfo {
	dynamicModelsCache.RLock()
	defer dynamicModelsCache.RUnlock()
	if len(dynamicModelsCache.ids) == 0 || time.Since(dynamicModelsCache.fetched) >= dynamicModelsTTL {
		return nil
	}
	return dynamicModelsCache.ids
}
