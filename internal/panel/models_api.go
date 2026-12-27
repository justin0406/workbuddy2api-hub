// models_api.go 模型与档位接口、模型探测缓存（WB-C-20 自 panel.go 拆出，逻辑未改）。
package panel

import (
	"encoding/json"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// models 实时查询上游模型列表与 reasoning 实际档位（直连上游，不读路由层 1h 缓存）：
// 回答"该模型到底支持哪几档思考"。顺带刷新 client 的 effort 降级能力缓存。
// 与 /v1/models 同口径的双域输出：CN 域模型加 "cn:" 前缀、global 域加 "global:" 前缀
// （gateway 路由协议，前端显示的 id 就是调用时要填的完整 model 值）。
// 各域独立探测、独立容错：某域无可用账号则整域跳过；两域全空时才报错
// （有错误明细回 502，一个账号都没有回 503）。
func (p *Panel) models(w http.ResponseWriter, r *http.Request) {
	out := make([]map[string]any, 0)
	// catalogErrs = 目录探测失败（决定「整份视图是否可信」→ 报 502 / 不写缓存）；
	// busyErrs = 繁忙度观测失败（**只是少一列**，目录本身已经拿到）。
	//
	// 两者必须分开：此前只有 fetchErrs 一个切片，国际版 /v2/chat/busy 恒 404（见
	// upstream/modelbusy.go）就永久占着一条错误，于是 `len(fetchErrs)==0` 的写缓存条件
	// 永远不成立——只要池里有 global 账号，模型目录缓存完全失效，面板每次刷新都实打上游。
	var catalogErrs []string
	var busyErrs []string

	// refresh=1：强制重探 global 目录（issue #216 现象 3）。此前按钮只是重读 1h 缓存，
	// 上游目录变了也纹丝不动。CN 侧本来就是每请求直连上游（无缓存），无需处理。
	refresh := r.URL.Query().Get("refresh") == "1"
	if refresh {
		p.cfg.Upstream.InvalidateGlobalModelsCache()
	} else if entry := p.loadModelsCache(); entry != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"models":        p.withLiveFlags(entry.models),
			"global_source": entry.globalSource,
			"cached":        true,
		})
		return
	}

	// CN 域：有可用 CN 账号才查（此前无条件 Pool.Pick()+FetchModels——选中 global
	// 账号时打 CN 端点必然失败，混合池表现为偶发 502，纯 global 池必炸）。首号探测
	// 失败顺延下一个号（最多 upstream.CatalogProbeAccounts 个），不是只认 uids[0]。
	var cnAcct, globalAcct *auth.Auth // 供下方模型繁忙度复用同一批账号
	if accts := p.cfg.Pool.RealmAuths("cn", upstream.CatalogProbeAccounts); len(accts) > 0 {
		infos, used, err := p.cfg.Upstream.FetchModelsFirstOK(accts)
		cnAcct = used
		if err != nil {
			catalogErrs = append(catalogErrs, "cn: "+err.Error())
		} else {
			for _, mi := range infos {
				out = append(out, panelModelEntry("cn", mi, mi.Efforts, mi.DefaultEffort, p.cfg.Upstream.HTTP))
			}
		}
	}

	// global 域：路由开关开且有可用 global 账号才查（独立目录端点，FetchGlobalModelInfos；
	// Upstream.GlobalEnabled 是探测侧同一道闸，与 main 装配的 config global.enabled 一致）。
	if p.cfg.Upstream.GlobalEnabled {
		if accts := p.cfg.Pool.RealmAuths("global", upstream.CatalogProbeAccounts); len(accts) > 0 {
			infos, used := p.cfg.Upstream.FetchGlobalModelInfosAny(accts)
			globalAcct = used
			if len(infos) == 0 {
				catalogErrs = append(catalogErrs, "global: 上游未返回可用模型")
			} else {
				efforts, defaults := p.cfg.Upstream.GlobalEffortSnapshot()
				for _, mi := range infos {
					out = append(out, panelModelEntry("global", mi, efforts[mi.ID], defaults[mi.ID], p.cfg.Upstream.HTTP))
				}
			}
		}
	}

	// 出图/出视频模型：目录按 tag 把它们从**对话**列表剔掉了（/v1/models 同样单列），面板
	// 「模型与档位」也必须看得到——否则用户不知道有哪些能调。字段与对话模型同口径，
	// 另加 image_generation / video_generation 标记（前端据此标「出图」「出视频」）。
	// 视频端点 2026-11 起已实现（POST /v1/videos/generations + GET /v1/videos/{id}），
	// 所以视频模型与出图模型同一个口径列出；出图专有的分档实扣（charge_variants）只对 image 生效。
	//
	// 倍率口径（2026-10-22 复测，两个个人号直连上游）：
	//   - 目录**不再给出图模型报 credits**：CN hunyuan-image-alpha 的条目只有
	//     id/name/tags（2026-10-18 曾报 x5.00，现已无该键），所以「倍率」只能来自
	//     出图回执里的 usage.credit——牌价这列现在对出图模型基本恒空；
	//   - CN hunyuan-image-alpha 实扣每张固定 5.71，回执带 output_image_coefficient:1；
	//   - global hy-image-3.5 实扣每张固定 0.27，回执恒 output_image_tokens:15000，
	//     不带 coefficient；旧 global 模型 gpt-image-2.5-sunburst 已下架（14401）。
	// 故这里三个字段并列输出，前端各按语义展示，绝不用均值覆盖牌价：
	//   credits         上游目录牌价（可能没有）
	//   measured_credit 账本里该模型的平均实扣（落盘口径，跨重启）
	//   charge_variants 本次运行按「尺寸×画质」分档的实扣（含最近一次与图像 token），
	//                   无样本时省略——它是判断「这价是哪一档」的唯一依据。
	measured := map[string]string{}
	if p.cfg.Usage != nil {
		for _, c := range p.cfg.Usage.CreditByModelAll() {
			if c.CreditSamples > 0 && c.Credits > 0 {
				measured[c.Key] = strconv.FormatFloat(c.Credits/float64(c.CreditSamples), 'f', 2, 64)
			}
		}
	}
	for _, realm := range []string{"cn", "global"} {
		if realm == "global" && !p.cfg.Upstream.GlobalEnabled {
			continue
		}
		for _, mi := range p.cfg.Upstream.GenerationModels(realm) {
			if mi.GenerationKind != "image" && mi.GenerationKind != "video" {
				continue
			}
			e := panelModelEntry(realm, mi, nil, "", p.cfg.Upstream.HTTP)
			if mi.GenerationKind == "video" {
				e["video_generation"] = true
			} else {
				e["image_generation"] = true
			}
			// 有牌价也照样带实测（此前只在 credits 为空时才带，导致 CN 的 5.71 被
			// x5.00 盖住、用户看到的价格比实付低）。
			if v, ok := measured[realm+":"+mi.ID]; ok {
				e["measured_credit"] = v
			}
			if variants := p.cfg.Upstream.ImageCharges(realm, mi.ID); mi.GenerationKind == "image" && len(variants) > 0 {
				e["charge_variants"] = variants
				last := variants[0]
				for _, v := range variants {
					if v.LastAt > last.LastAt {
						last = v
					}
				}
				e["charge_last"] = map[string]any{
					"credit":              math.Round(last.Last*100) / 100,
					"size":                last.Size,
					"quality":             last.Quality,
					"output_image_tokens": last.LastTokens,
					"at":                  last.LastAt,
				}
				// 上游回执里的「倍率」原值（CN 恒 1；global 不回该字段则省略）——
				// 只透传不重算：它是上游口径，拿它乘单价得出的数会跟 credit 对不上。
				if last.LastCoefficient > 0 {
					e["charge_last"].(map[string]any)["output_image_coefficient"] = last.LastCoefficient
				}
			}
			if _, hasCatalog := e["credits"]; hasCatalog && e["credits"] != "" {
				e["credit_source"] = "catalog+usage_receipt"
			} else {
				e["credit_source"] = "usage_receipt"
			}
			out = append(out, e)
		}
	}

	// 模型繁忙度（官方 /v2/chat/busy，只读观测，见 upstream/modelbusy.go）：与目录同一批
	// 账号查，附到对应域的行上。查不到就不填字段（不编造）；失败只并入 busyErrs（目录本身
	// 已经拿到了，不该因为繁忙度查询失败把整个视图打成 502，更不该阻断目录缓存）。
	for realm, acct := range map[string]*auth.Auth{"cn": cnAcct, "global": globalAcct} {
		if acct == nil {
			continue
		}
		prefix := realm + ":"
		var ids []string
		for _, e := range out {
			if id, _ := e["id"].(string); strings.HasPrefix(id, prefix) {
				ids = append(ids, strings.TrimPrefix(id, prefix))
			}
		}
		if len(ids) == 0 {
			continue
		}
		levels, err := p.cfg.Upstream.ModelBusy(acct, ids)
		if err != nil {
			busyErrs = append(busyErrs, realm+" busy: "+err.Error())
			continue
		}
		for _, e := range out {
			if id, _ := e["id"].(string); strings.HasPrefix(id, prefix) {
				if lv := levels[strings.TrimPrefix(id, prefix)]; lv != "" {
					e["busy"] = lv
				}
			}
		}
	}

	// 付费变体（ModelRateLimitCap.paidId，见 upstream/clientpick.go）：客户端菜单把它们
	// 并进 freeId 那一行；面板这里再列一次是因为面板列表自己拼（不读 /v1/models），
	// 且这行要和其它行一样带繁忙度/倍率上下文（#310）。放在繁忙度之后：付费 id 不参与
	// /v2/chat/busy 观测（它本就不是菜单行，多送一个 id 只会换来一条无意义的失败）。
	// 若付费变体本身已出现在主目录中（如 cn:hy4flash），跳过重复条目。
	seenIDs := make(map[string]bool, len(out))
	for _, e := range out {
		if id, _ := e["id"].(string); id != "" {
			seenIDs[id] = true
		}
	}
	for _, realm := range []string{"cn", "global"} {
		if realm == "global" && !p.cfg.Upstream.GlobalEnabled {
			continue
		}
		for _, mi := range p.cfg.Upstream.PaidVariantModels(realm) {
			id := realm + ":" + mi.ID
			if seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			e := panelModelEntry(realm, mi, mi.Efforts, mi.DefaultEffort, p.cfg.Upstream.HTTP)
			if mi.PaidVariantOf != "" {
				e["paid_variant_of"] = realm + ":" + mi.PaidVariantOf
			}
			out = append(out, e)
		}
	}

	if len(out) == 0 {
		if errs := append(append([]string{}, catalogErrs...), busyErrs...); len(errs) > 0 {
			writeErr(w, http.StatusBadGateway, "fetch models: "+strings.Join(errs, "; "))
			return
		}
		writeErr(w, http.StatusServiceUnavailable, "没有可用账号：请先在面板添加账号再查询")
		return
	}
	globalSource := p.cfg.Upstream.GlobalCatalogSource()
	// 只有目录错误才拒绝写缓存；繁忙度失败不阻断（否则国际版恒 404 会让缓存永久失效）。
	if len(catalogErrs) == 0 {
		p.storeModelsCache(&modelsCacheEntry{models: out, globalSource: globalSource})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"models": p.withLiveFlags(out),
		// fetch_errors 分域取数失败清单（域成功但另一域失败时也要让前端看到——
		// 否则 global 探测失败（如 DNS 抖动 → 5min 负缓存）时页面只剩 CN 模型，
		// 用户不知道国际模型「为什么没了」。2026-10-25 实案。
		// 上游已把单一的 fetchErrs 拆成 catalogErrs / busyErrs，这里取目录失败即可
		// （繁忙度失败另有 busy_errs，前端单独提示）。
		"fetch_errors": catalogErrs,
		// global_source global 目录来源（v3-desktop / v3-union / enterprise）。
		// 前端据此提示「拿到的是回落/降级目录」——issue #216 里用户只看到「少了 11 个模型」，
		// 完全不知道已经降级到企业端点（那份目录只有 18 条、hy4-preview 的倍率还是旧值）。
		"global_source": globalSource,
		// busy_errs 繁忙度观测失败明细（目录不受影响）：国际版没有 /v2/chat/busy，
		// 首轮会在这里出现一条，之后按域短路不再产生。
		"busy_errs": busyErrs,
	})
}

// loadModelsCache 返回未过期的聚合结果；TTL 过期或从未成功过返回 nil。
func (p *Panel) loadModelsCache() *modelsCacheEntry {
	p.modelsMu.Lock()
	defer p.modelsMu.Unlock()
	if p.modelsCache == nil || time.Since(p.modelsCacheAt) >= modelsCacheTTL {
		return nil
	}
	return p.modelsCache
}

// storeModelsCache 记录一次成功聚合（refresh=1 的强制重探同样刷新缓存）。
func (p *Panel) storeModelsCache(entry *modelsCacheEntry) {
	p.modelsMu.Lock()
	defer p.modelsMu.Unlock()
	p.modelsCache = entry
	p.modelsCacheAt = time.Now()
}

// withLiveFlags 给模型条目补运行期标记（每次响应按 live 快照现算，不写进 60s
// 缓存：面板里切换「下游可见」或改思考档位策略后，同一缓存周期内也要立刻看到变化）。
//
//   - hidden：是否对下游暴露（models.hidden）；
//   - gateway_policy_enabled：思考档位策略是否开启（关闭时行内「网关档位」下拉置灰）；
//   - gateway_effort：按当前策略算出的**实际会注入的档位**——先按
//     model_defaults → 全局 default_effort 求目标档，再由模型真实支持的档位解析
//     （与出站 applyEffortPolicy 同一套 ResolveGatewayEffort，列表与注入不再漂移）。
//   - gateway_effort_wanted：解析前的目标档。与 gateway_effort 不同即说明该模型
//     不支持这一档、会降级（前端据此给「默认网关档位」下拉做实时提示）。
//
// 返回浅拷贝切片，缓存条目本身不被改写——并发请求共享同一份缓存。
func (p *Panel) withLiveFlags(entries []map[string]any) []map[string]any {
	var hidden map[string]struct{}
	policy := upstream.EffortPolicy{}
	if p.cfg.Live != nil {
		s := p.cfg.Live.Load()
		hidden = s.HiddenModels
		policy = upstream.EffortPolicy{
			Enabled:        s.ThinkingEnabled,
			DefaultEffort:  s.ThinkingDefaultEffort,
			ClientPriority: s.ThinkingClientPriority,
			OverrideScope:  s.ThinkingOverrideScope,
			ModelDefaults:  s.ThinkingModelDefaults,
		}.Normalized()
	}
	out := make([]map[string]any, len(entries))
	for i, e := range entries {
		cp := make(map[string]any, len(e)+3)
		for k, v := range e {
			cp[k] = v
		}
		if id, ok := e["id"].(string); ok {
			_, hide := hidden[id]
			cp["hidden"] = hide
			cp["gateway_policy_enabled"] = policy.Enabled
			realm, bare, hasRealm := strings.Cut(id, ":")
			if !hasRealm {
				realm, bare = "", id
			}
			supported, _ := e["supported_efforts"].([]string)
			want := policy.DefaultEffortFor(realm, bare)
			if eff := upstream.ResolveGatewayEffort(want, supported); eff != "" {
				cp["gateway_effort"] = eff
			}
			// 目标档独立给出（即使解析不出实际档也保留）：前端拿它与 gateway_effort
			// 对比，判断「这个模型会降级吗」，进而给默认档下拉做聚合提示。
			if want != "" {
				cp["gateway_effort_wanted"] = want
			}
		}
		out[i] = cp
	}
	return out
}

// panelModelEntry 构造单个模型条目（两域共用）：id 带 realm 前缀（调用值即显示值），
// context_length / max_output_tokens 走四级查找链，effort 档位按 realm 域取
// EffortListing（远端权威 ∪ 静态兜底表）——与 /v1/models 同一口径，两侧不再漂移。
func panelModelEntry(realm string, mi upstream.ModelInfo, remoteEfforts []string, remoteDefault string, httpc *http.Client) map[string]any {
	entry := map[string]any{
		"id":                   realm + ":" + mi.ID,
		"name":                 mi.Name,
		"default_effort":       mi.DefaultEffort,
		"supported_efforts":    mi.Efforts,
		"can_disable_thinking": mi.CanDisableThinking,
		"supports_reasoning":   mi.SupportsReasoning,
		"supports_images":      mi.SupportsImages,
		"credits":              mi.Credits,
		"description":          mi.Description,
		"tags":                 mi.Tags,
		"vendor":               mi.Vendor,
		"tier":                 mi.Tier,
		"is_default":           mi.IsDefault,
		"supports_tool_call":   mi.SupportsToolCall,
		"only_reasoning":       mi.OnlyReasoning,
		"reasoning_effort":     mi.ReasoningEffort,
		"reasoning_summary":    mi.ReasoningSummary,
	}
	// 限时优惠（modelPromotions）：credits 是牌价，promo_* 是当前生效折扣
	//（WorkBuddy 客户端显示的就是这个生效价）。前端据此显示「生效价+标签+划线牌价」。
	if mi.PromoFactor != nil {
		entry["promo_factor"] = *mi.PromoFactor
		entry["promo_credits"] = mi.PromoCredits
	}
	if mi.PromoLabel != "" {
		entry["promo_label"] = mi.PromoLabel
	}
	if mi.PromoNote != "" {
		entry["promo_note"] = mi.PromoNote
	}
	if mi.MaxAllowedSize > 0 {
		entry["max_allowed_size"] = mi.MaxAllowedSize
	}
	entry["context_length"] = upstream.ContextWindowListingV4(mi.ID, mi.ContextWindow, httpc)
	if mo, ok := upstream.MaxOutputTokensListingV4(mi.ID, mi.MaxTokens, httpc); ok {
		entry["max_output_tokens"] = mo
	}
	if efforts, def := upstream.EffortListing(realm, mi.ID, remoteEfforts, remoteDefault); efforts != nil {
		entry["supported_efforts"] = efforts
		if def != "" {
			entry["default_effort"] = def
		}
	}
	return entry
}

// modelProbes 返回模型输出上限的探测结果（scripts/probe_max_tokens.py --panel-out
// 写入的契约文件），供前端在「模型与档位」的实测列做风险标注。
//
// 设计边界：纯只读透传——文件缺失/未配置返回空集（面板退化为无标注，与历史行为
// 一致），网关自身不解析字段语义、不据此做任何路由或出站决策；上游改了限制后
// 重跑一次工具、下次查询即刷新，无需重启网关。
func (p *Panel) modelProbes(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"probes": map[string]json.RawMessage{}, "exists": false}
	if p.cfg.ProbeFile == "" {
		writeJSON(w, http.StatusOK, out)
		return
	}
	raw, err := os.ReadFile(p.cfg.ProbeFile)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, out)
			return
		}
		writeErr(w, http.StatusInternalServerError, "read probes: "+err.Error())
		return
	}
	var f struct {
		Version int                        `json:"version"`
		Probes  map[string]json.RawMessage `json:"probes"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		writeErr(w, http.StatusBadGateway, "parse probes: "+err.Error())
		return
	}
	if f.Probes == nil {
		f.Probes = map[string]json.RawMessage{}
	}
	out["probes"] = f.Probes
	out["exists"] = true
	if fi, err := os.Stat(p.cfg.ProbeFile); err == nil {
		out["updated_at"] = fi.ModTime().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}
