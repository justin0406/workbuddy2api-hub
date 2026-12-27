// Package livecfg 运行期可变配置的并发安全持有者。
//
// 背景：进程启动时读入的配置是普通字段（读多写零），但管理面板允许在线改配置，
// 于是少量"可热生效"的字段需要有并发安全的读写点。此处用不可变快照 + atomic 指针：
// 读方 Load 拿到一致视图，写方 Store 整体替换，无锁无数据竞争。
//
// 只承载**读路径深、热改需求强**的少数字段；池参数/排程参数等各有既有 setter
// （pool.SetBreaker、scheduler.Reconfigure 等），不重复收编到这里。
package livecfg

import (
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Snapshot 一次读取的不可变配置视图。
type Snapshot struct {
	APIKey               string        // 网关/面板共同鉴权密钥；空 = 不鉴权
	SoftCooldown         time.Duration // 429/限流软冷却基数（<=0 时调用方回退内置默认）
	SanitizeFingerprints bool          // 出站请求体指纹脱敏
	// EmbeddingsEnabled 实验特性 /v1/embeddings 总开关（features.embeddings_enabled）；
	// 默认 false，面板保存后热生效。
	EmbeddingsEnabled bool // 嵌入端点开关
	// EmbeddingsCache /v1/embeddings 的确定性响应缓存开关（features.embeddings_cache）；
	// 默认 false，面板保存后热生效。关闭时请求路径与未加缓存前逐字相同。
	EmbeddingsCache bool // 嵌入响应缓存开关
	// RemainingPriority 剩余配额预测降权开关（features.remaining_priority_enabled）；
	// predict.Tracker 的 Enabled 闭包读它，面板保存后热生效。默认 false。
	RemainingPriority bool
	// NarrationOff 预告式收尾救援是否被关闭（features.narration_enabled 取反）。
	// 取反是为了让零值 = 开启：没接 livecfg 的裸用/测试路径不必初始化就保持既有行为。
	NarrationOff bool
	// WebSearchOff 托管 web_search（客户端声明的服务端工具：网关探测→检索→注入）是否
	// 被关闭（features.hosted_web_search_enabled 取反）。零值 = 开启，同上。
	WebSearchOff bool
	// ToolOnlyOff 安全续写救援是否被关闭（features.toolonly_enabled 取反）。
	// 同上取反，保证零值 = 开启。
	ToolOnlyOff bool
	// LoginBindOff 加号（OAuth 登录）是否**不**绑定号池出口（features.login_bind_proxy
	// 取反）。取反是为了让零值 = 绑定：没接 livecfg 的裸用/测试路径不必初始化就保持
	// 默认行为（登录经号池出口，落盘后钉成该号的固定绑定）。
	LoginBindOff bool
	// WatermarkStripEnabled 实验特性「水印裁切」总开关（features.watermark_strip_enabled）；
	// 默认 false，面板保存后热生效。
	WatermarkStripEnabled bool
	// TTSEnabled / ASREnabled 官方语音端点开关（features.tts_enabled / asr_enabled）；
	// 默认 false，关着时回 403（不是 404）。
	TTSEnabled bool
	ASREnabled bool
	// ThreeDEnabled 混元 3D 生成总开关（features.three_d_enabled）；默认 false。
	// 关着时 /v1/3d/* 回 403、MCP 的 generate_3d / get_3d_task 不出现在工具面里。
	ThreeDEnabled    bool
	RecordClientInfo bool                // 请求日志是否记录调用来源（客户端 IP / UA）
	RecordContext    bool                // 请求事件是否记录会话上下文（system + messages）
	HiddenModels     map[string]struct{} // 精确隐藏的模型 id（已归一化为 "cn:x"/"global:x" 全量形式）；nil = 不隐藏
	// AllowedModels 模型白名单（config models.allowed，issue #68）：已归一化为
	// "cn:x"/"global:x" 全量形式的精确 id 集合；nil = 未启用（默认放行所有模型）。
	// 与 HiddenModels 完全对称：Hidden 是「可见集合再剔除」，Allowed 是「可能可见」集合。
	AllowedModels map[string]struct{}
	// AllowlistEnabled 白名单是否启用（归一化结果非空即启用）；false = 全部放行。
	AllowlistEnabled bool
	// MergeAliasesInUsage 统计层模型别名归并（models.merge_aliases_in_usage，
	// 默认关）：用量报表与模型窗口额度把 aliases 的客户端名并到真实模型。
	// 只改报表口径，桶与路由不动；聚合时读快照，热生效。
	MergeAliasesInUsage bool
	ModelAliases        map[string]string // 客户端名 → 真实模型名（键已归一化小写；"cn:x"/"global:x" 前缀键只在该域生效，裸名键两域都生效）；nil = 不映射。issue #30
	// ModelAliasMatcher ModelAliases 的预计算匹配器（WB-20）：New/Store 时派生，精确
	// 查表 O(1)、通配规则已小写化并按长度降序/字典序排好，modelAlias 热路径零 ToLower。
	// 直接构造 Snapshot 字面量（未经 Holder.Store）时为 nil，调用方回落 ModelAliases。
	ModelAliasMatcher *AliasMatcher
	// BareRealm 裸名域偏好（config models.bare_realm，issue #320）："" / "cn" =
	// 裸名固定走 cn（现状）；"global" = global 有号且有这个模型才走 global，否则回 cn；
	// "auto" = 两域目录都已知时按可接号数取多、平手回 cn。目录未知一律退回 cn。
	BareRealm string
	// ModelRoutes 按模型钉域（config models.routes）：归一化匹配名（小写，可带结尾 *）
	// → "cn"/"global"。nil = 无规则。只对裸名请求生效，逐模型覆盖 BareRealm（见
	// server.bareRealmRoute）。热生效。
	ModelRoutes map[string][]string
	// ModelFallback 模型降级路由表（pool.model_fallback）：6004 模型级限流时改用
	// 的等价模型（裸名 → 裸名）。nil = 不降级。与 aliases 的区别：aliases 是
	// 「客户端名→真实名」的静态映射，本表是「限流时的临时改道」，且不写持久状态。
	ModelFallback map[string]string
	// Thinking* 网关卡点思考档位策略（config thinking 节）的只读镜像。出站改写由
	// upstream.Client 自己持有 EffortPolicy；这里只给面板「网关档位」列算**当前生效值**，
	// 让模型列表与真实注入口径一致（含按模型覆盖 model_defaults 的域精确键）。
	ThinkingEnabled        bool
	ThinkingDefaultEffort  string
	ThinkingClientPriority bool
	ThinkingOverrideScope  string
	ThinkingModelDefaults  map[string]string
	// IPBlacklist 入站 IP 黑名单（config security.ip_blacklist，issue #244）。
	// 已归一化为前缀列表；零值 = 不拦。
	IPBlacklist IPBlacklist
	// SessionTuning 会话粘性按模型自动调参（config session_sticky 节）的热配置。
	// 由 cachestat.Tuner 读取；修改后保存即生效。
	SessionTuning SessionTuning
}

// SessionTuning 会话粘性 TTL 的运行期设置。
type SessionTuning struct {
	// SmartTTL 智能设定会话粘性（自动应用缓存时间统计的建议值），默认 true。
	SmartTTL bool
	// GlobalTTL 全局兜底 TTL（session_sticky.ttl，默认 30m）：数据不足/无模型值时使用。
	GlobalTTL time.Duration
	// ModelTTL 手动按模型覆盖（已归一化键 "cn:x"/"global:x"）。
	ModelTTL map[string]time.Duration
	// AutoInterval 自动调整的最小间隔（默认 6h）。
	AutoInterval time.Duration
	// EvalInterval 后台评估/落盘节拍（默认 5m）。
	EvalInterval time.Duration
	// SampleWindow 统计样本窗口（默认 72h）。
	SampleWindow time.Duration
	// MinSamples 建议值生效所需的最少有效样本数（默认 20）。
	MinSamples int
	// ChangeThresholdPercent 触发改动的相对阈值（默认 20%）。
	ChangeThresholdPercent int
}

// IPBlacklist 归一化后的入站 IP 黑名单。
//
// 单个 IP 与 CIDR 混写：裸 IP 存成 /32（v4）或 /128（v6），CIDR 原样（Masked 掉
// 主机位——写 1.2.3.4/24 时按 1.2.3.0/24 判，避免「以为只封一个地址」）。零值安全，
// 调 nil 的方法返回 false。
type IPBlacklist []netip.Prefix

// NormalizeIPBlacklist 把配置里的原始条目归一化。非法条目跳过（配置校验
// config.normalize() 已经先拒过一遍，这里兜住裸用/测试路径）。
func NormalizeIPBlacklist(in []string) IPBlacklist {
	var out IPBlacklist
	for _, entry := range in {
		s := strings.TrimSpace(entry)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return out
}

// Blocks 报告 addr 是否命中黑名单。空 addr / 解析失败 → 不拦（宁可放行也不因为
// 取不到 IP 就把流量全挡掉）。
func (b IPBlacklist) Blocks(addr string) bool {
	if len(b) == 0 || addr == "" {
		return false
	}
	a, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range b {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// NormalizeModelAliases 把用户配置的 aliases 条目（"客户端名=真实模型名"）归一化为查找表。
//
// 语义：
//   - 条目按第一个 "=" 拆键值；键/值都 Trim 空间，键小写存储（查找端同样小写——
//     OpenAI 生态的模型名事实大小写不敏感，而 WorkBuddy 上游目录 id 是小写，
//     归一化避免 "DeepSeek-V4.1-Flash" 这类拼法查空）。
//   - 键带合法 realm 前缀（"cn:"/"global:"）→ 键存 "cn:x" 全量形式，只在该域生效；
//     裸名 → 同时登记 "cn:x" 与 "global:x"，两域都生效（与 NormalizeHiddenModels 同口径）。
//   - 值原样保留（含值里的 realm 前缀——映射完再走一遍 resolveModel，
//     所以别名可以跨域指向："my-glm" → "global:glm-5.2" 合法）。
//   - 无 "="、空键、空值、键==值（大小写不敏感）→ 丢弃（自我映射还可能成环）。
//   - 同一键后写条目覆盖先写条目（配置里重复定义以最后一条为准，与 map 字面量一致）。
func NormalizeModelAliases(in []string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in)*2)
	for _, item := range in {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "" || v == "" || strings.EqualFold(k, v) {
			continue
		}
		if prefix, bare, cut := strings.Cut(k, ":"); cut && (prefix == "cn" || prefix == "global") {
			out[prefix+":"+bare] = v
		} else {
			out["cn:"+k] = v
			out["global:"+k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AliasMatcher 是 ModelAliases 的预计算匹配器（WB-20）。
type AliasMatcher struct {
	exact map[string]string
	wild  []aliasWildcardRule
}

type aliasWildcardRule struct {
	pattern string // 已小写化
	target  string
}

// BuildAliasMatcher 预计算别名匹配器：精确键原样入表（保持旧 modelAlias 的
// aliases[key] 语义）；通配键（含 * 或 ?）小写化后按「模式更长优先、同长字典序」
// 排序，查找时首个命中即旧实现的 bestKey 结果。空 map 返回 nil。
func BuildAliasMatcher(aliases map[string]string) *AliasMatcher {
	if len(aliases) == 0 {
		return nil
	}
	m := &AliasMatcher{exact: make(map[string]string, len(aliases))}
	for pattern, target := range aliases {
		if strings.ContainsAny(pattern, "*?") {
			if target == "" {
				continue // 旧实现跳过空 target 的通配键
			}
			m.wild = append(m.wild, aliasWildcardRule{pattern: strings.ToLower(pattern), target: target})
			continue
		}
		m.exact[pattern] = target
	}
	sort.Slice(m.wild, func(i, j int) bool {
		if len(m.wild[i].pattern) != len(m.wild[j].pattern) {
			return len(m.wild[i].pattern) > len(m.wild[j].pattern)
		}
		return m.wild[i].pattern < m.wild[j].pattern
	})
	return m
}

// Lookup 查别名：realm+":"+小写裸名精确命中优先，其次通配（排序后首个命中）。
func (m *AliasMatcher) Lookup(realm, bare string) (string, bool) {
	if m == nil || bare == "" {
		return "", false
	}
	key := strings.ToLower(realm) + ":" + strings.ToLower(bare)
	if target, ok := m.exact[key]; ok {
		return target, true
	}
	for _, w := range m.wild {
		if wildcardMatchLower(w.pattern, key) {
			return w.target, true
		}
	}
	return "", false
}

// wildcardMatchLower 同 server.wildcardMatch 的匹配算法，但 pattern 与 s 已小写。
func wildcardMatchLower(pattern, s string) bool {
	pi, ti, star, mark := 0, 0, -1, 0
	for ti < len(s) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[ti]):
			pi, ti = pi+1, ti+1
		case pi < len(pattern) && pattern[pi] == '*':
			star, pi, mark = pi, pi+1, ti
		case star != -1:
			pi, mark = star+1, mark+1
			ti = mark
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// Holder 原子持有当前快照。
type Holder struct {
	p atomic.Pointer[Snapshot]
}

// New 以初始快照构建。
func New(s Snapshot) *Holder {
	h := &Holder{}
	h.Store(s)
	return h
}

// Load 返回当前快照（Holder 为 nil 或从未 Store 时返回零值快照，调用方无需判空）。
func (h *Holder) Load() Snapshot {
	if h == nil {
		return Snapshot{}
	}
	if s := h.p.Load(); s != nil {
		return *s
	}
	return Snapshot{}
}

// Store 整体替换快照（顺带派生 ModelAliasMatcher 等预计算索引，WB-20）。
func (h *Holder) Store(s Snapshot) {
	s.ModelAliasMatcher = BuildAliasMatcher(s.ModelAliases)
	h.p.Store(&s)
}

// NormalizeHiddenModels 把用户配置的 hidden 条目归一化为精确 id 集合。
//
// 条目带合法 "cn:"/"global:" 前缀 → 只隐藏该域；裸名 → 两域都隐藏。
// 大小写敏感（与 internal/server.resolveModel 的前缀规则对称：取第一个 ":",
// 前段恰为 "cn"/"global" 才剥离）。返回的 map 只读共享，调用方不得修改。
func NormalizeHiddenModels(hidden []string) map[string]struct{} {
	if len(hidden) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(hidden)*2)
	for _, m := range hidden {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if prefix, bare, ok := strings.Cut(m, ":"); ok && (prefix == "cn" || prefix == "global") {
			out[prefix+":"+bare] = struct{}{}
		} else {
			out["cn:"+m] = struct{}{}
			out["global:"+m] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeAllowedModels 把用户配置的 allowed 条目归一化为精确 id 集合。
//
// 条目语法与 NormalizeHiddenModels 完全一致：带合法 "cn:"/"global:" 前缀 →
// 只在该域允许；裸名 → 两域都允许。大小写敏感。返回 enabled 表示白名单是否
// 启用：入参为空或全部为无效条目（Trim 后为空）→ false，调用方据此走
// 「默认放行所有模型」的向后兼容路径。返回的 map 只读共享，调用方不得修改。
func NormalizeAllowedModels(in []string) (map[string]struct{}, bool) {
	if len(in) == 0 {
		return nil, false
	}
	out := make(map[string]struct{}, len(in)*2)
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if prefix, bare, ok := strings.Cut(m, ":"); ok && (prefix == "cn" || prefix == "global") {
			out[prefix+":"+bare] = struct{}{}
		} else {
			out["cn:"+m] = struct{}{}
			out["global:"+m] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}
