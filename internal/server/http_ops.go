package server

import (
	"net/http"
	"strings"
	"time"
)

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	total, healthy, _, _, _ := h.cfg.Pool.CountsDetailed()
	// 用 ServableNow 判定：healthy>0 但全占满在途时 chat 会 503，探活必须同口径，
	// 否则负载均衡器会把流量持续打进无法受理的实例。
	status := http.StatusOK
	if !h.cfg.Pool.ServableNow() {
		status = http.StatusServiceUnavailable
	}
	// realm_servable 域可服务维度：不改判活语义（存在性探活保持不变），
	// 只新增 CN/global 各自可达性供双域部署运维观察（任一域不可用单独告警）。
	realmServable := map[string]bool{
		"cn":     h.cfg.Pool.ServableForRealm("cn"),
		"global": h.cfg.Pool.ServableForRealm("global"),
	}
	// 恒无鉴权（负载均衡/编排探活只需 2xx/503 语义），身份靠 service 字段 + X-Service 头双保险。
	w.Header().Set("X-Service", ServiceName)
	auth := h.cfg.Pool.AuthSummary()
	proxyTotal, proxyHealthy, proxyProbed, proxyConfigured := h.proxyPoolHealth()
	body := map[string]any{
		"healthy":        healthy,
		"total":          total,
		"service":        ServiceName,
		"realm_servable": realmServable,
		// 认证债务：把「重登能救 / 封禁救不了 / RT 已死正在倒计时」拆开，监控与面板同源。
		"reauth_required":    auth.ReauthRequired,
		"restricted":         auth.Restricted,
		"renew_dead":         auth.RenewDead,
		"access_expiring_7d": auth.AccessExpiring7d,
		"access_expiring_3d": auth.AccessExpiring3d,
		"session_dead":       auth.SessionDead,
		// 额度分层观测：0 分号本来就被 credit_floor 跳过，透出来才知道「为什么没选它」。
		"zero_credit":     auth.ZeroCredit,
		"low_credit":      auth.LowCredit,
		"credit_floor":    auth.CreditFloor,
		"reserve_credits": auth.ReserveCredits,
	}
	if proxyConfigured {
		body["proxy_total"] = proxyTotal
		body["proxy_healthy"] = proxyHealthy
		body["proxy_probed"] = proxyProbed
	}
	writeJSON(w, status, body)
}

// proxyPoolHealth 统计启用中的代理节点与其中健康数；未配置代理池时 configured=false。
// probed 用于区分「还没探测」与「探测失败」：启动后第一轮探测要几十秒，
// 这段窗口不能当成节点全死。
func (h *Handler) proxyPoolHealth() (total, healthy, probed int, configured bool) {
	if h.cfg.Upstream == nil || h.cfg.Upstream.ProxyPool == nil {
		return 0, 0, 0, false
	}
	snap := h.cfg.Upstream.ProxyPool.Snapshot()
	for _, p := range snap.Proxies {
		if !p.Enabled {
			continue
		}
		total++
		if p.Status != "pending" {
			probed++
		}
		if p.Status == "healthy" {
			healthy++
		}
	}
	return total, healthy, probed, true
}

// healthzAuth 认证债务专用探活：0 重登债务且 0 封禁才 200。
//
// 刻意不把 renew_dead 计入失败：那些号现在还能用，只是到期会断；把它变成 7×24 红灯
// 会让真正的「已死待重登」告警被淹掉。倒计时由 /healthz 的字段与 5 分钟审计负责。
func (h *Handler) healthzAuth(w http.ResponseWriter, r *http.Request) {
	auth := h.cfg.Pool.AuthSummary()
	status := http.StatusOK
	if auth.ReauthRequired > 0 || auth.Restricted > 0 {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("X-Service", ServiceName)
	writeJSON(w, status, map[string]any{
		"reauth_required":    auth.ReauthRequired,
		"restricted":         auth.Restricted,
		"renew_dead":         auth.RenewDead,
		"access_expiring_7d": auth.AccessExpiring7d,
		"access_expiring_3d": auth.AccessExpiring3d,
		"session_dead":       auth.SessionDead,
	})
}

// healthzProxy 代理池专用探活：启用节点健康率 <80% 即 503。
//
// 单节点抖动不该触发告警（几十个节点里死 1 个是常态），但死到 20% 就说明订阅/落地
// 线路出了系统性问题。未配置代理池视为不适用，返回 200 且 configured=false；
// 启动后第一轮探测未完成时 warming_up=true，此时不做健康率判定。
func (h *Handler) healthzProxy(w http.ResponseWriter, r *http.Request) {
	total, healthy, probed, configured := h.proxyPoolHealth()
	status := http.StatusOK
	warming := configured && total > 0 && probed*100 < total*80
	if configured && total > 0 && !warming && healthy*100 < total*80 {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("X-Service", ServiceName)
	writeJSON(w, status, map[string]any{
		"configured": configured,
		"total":      total,
		"healthy":    healthy,
		"probed":     probed,
		"warming_up": warming,
	})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	total, healthy, cooling, disabled, inFlightFull := h.cfg.Pool.CountsDetailed()
	sticky := 0
	if h.cfg.StickyCount != nil {
		sticky = h.cfg.StickyCount()
	}
	stickyCap := 0
	if h.cfg.StickyCap != nil {
		stickyCap = h.cfg.StickyCap()
	}
	redisMode := h.cfg.RedisMode
	if redisMode == "" {
		redisMode = "noop"
	}
	// cost_explore 探索台账（issue #136 §5 可观测性）：累计探索事件数 + 各
	// (域, 模型) 的最近探索时刻（键 "realm|model"）。与 accounts[].model_costs
	// 行对照即可读出「探索→毕业」全链路（单一事实来源，不做双表示）。零回归只增键。
	exploreEvents, exploreLast := h.cfg.Pool.CostExploreStatus()
	budgetUsed, budgetLimit, budgetRejected, budgetLastReject := h.budget.snapshot()
	budgetShadowOn, budgetShadowHits, budgetShadowLast := h.budget.shadowSnapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts":       h.cfg.Pool.List(),
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
		// realm_totals 按域分组的计数汇总（双 realm 并存时运维一眼看到各域可用性）：
		// 只新增字段，既有 total/healthy/cooling/disabled/in_flight_full 汇总键不变（零回归）。
		"realm_totals": map[string]map[string]int{
			"cn":     countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("cn")),
			"global": countsMapFrom(h.cfg.Pool.CountsDetailedForRealm("global")),
		},
		"sticky_sessions": sticky,
		// 会话表条数硬上限：键由客户端派生、超限按 lastActive 淘汰，运维要能一眼看到
		// 「现在离上限多远」。
		"sticky_sessions_cap": stickyCap,
		// shape 段：大请求体图片整形的累计计数（默认关闭时全 0，只增键）。
		"shape": ShapeStats(),
		// credits 顶层积分汇总：把「可用量」直接摊到接口根部，外部集成（如面板/费用
		// 插件）不必自己遍历 accounts 再求和 —— 那种做法每个消费方都要重复实现，
		// 且极易漏掉「禁用号的 credits 已是 0、credits_raw 是快照」的语义差别。
		//
		// available = 健康/冷却/暂停号的可用积分（禁用号已是 0）；
		// snapshot  = 含禁用号快照的总量（= 把死钱也算进去的旧口径，仅供诊断对照）；
		// quota     = 可用号的总额度。三者分开写，避免读者猜。
		"credits": func() map[string]any {
			var available, snapshot, quota int64
			byRealm := map[string]map[string]int64{}
			for _, st := range h.cfg.Pool.List() {
				available += st.Credits
				snapshot += st.CreditsRaw
				if st.CreditsTotal > 0 {
					quota += st.CreditsTotal
				}
				r := st.Realm
				if r == "" {
					r = "cn"
				}
				agg := byRealm[r]
				if agg == nil {
					agg = map[string]int64{}
					byRealm[r] = agg
				}
				agg["available"] += st.Credits
				agg["snapshot"] += st.CreditsRaw
				agg["quota"] += st.CreditsTotal
			}
			return map[string]any{
				"available": available,
				"snapshot":  snapshot,
				"quota":     quota,
				"by_realm":  byRealm,
			}
		}(),
		"redis_mode": redisMode,
		// model_locks 当前有未过期模型级限流的 (域, 模型) 全清单（移植上游 PR #120）：
		// accounts 回答「哪些号不能用」，本键回答「哪些模型不能用、锁了几个号、还要锁多久」。
		// 与 ModelBlocked（请求失败时的单模型判定）互补；无锁时为 null。只增键，零回归。
		"model_locks": h.cfg.Pool.ModelLockView(),
		// credit_floor 生效的积分保底值（0 = 关闭）。与 accounts[].credits +
		// model_costs 对照即可判定「某号为何对某模型不出票」。零值也显式写出
		// （运维口径：缺失会让人误以为没记录）。
		"credit_floor": h.cfg.Pool.CreditFloor(),
		// cost_explore 事件与 per-model 时间戳（时间值由 encoding/json 写 RFC3339）。
		"cost_explore": map[string]any{
			"events_total": exploreEvents,
			"per_model":    exploreLast,
		},
		"callers": h.callers.stats(),
		"daily_budget": map[string]any{
			"used":        budgetUsed,
			"limit":       budgetLimit,
			"rejected":    budgetRejected,
			"last_reject": budgetLastReject,
			"day":         cstDay(time.Now()),
			// shadow 试运行：本应拒绝的累计与最近命中的闸门。字段名带 shadow 前缀，
			// 不与上面四个同名——面板/告警照旧读 rejected，不会把「试运行命中」看成真拒绝。
			"shadow":          budgetShadowOn,
			"shadow_rejected": budgetShadowHits,
			"shadow_last":     budgetShadowLast,
		},
	})
}

func (h *Handler) capacity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.TrimSpace(h.loadLive().APIKey) == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "API key is required")
		return
	}
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	if model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}

	realm, bareModel := resolveModel(model)
	if target, ok := h.modelAlias(realm, bareModel); ok && target != "" {
		realm, bareModel = resolveModel(target)
	}
	modelAvailable, poolAvailable := h.cfg.Pool.CapacityForModel(bareModel, realm)
	if h.hiddenModel(realm, bareModel) {
		modelAvailable = 0
	}
	// models.allowed 白名单（issue #68）：与 hidden 的归零对称——白名单启用且模型
	// 不在白名单，这里也必须报零容量。信息面不成为绕过口：客户端按 /v1/capacity
	// 选模型时，调不通的模型不该显示「有号可用」。
	if !h.allowedModel(realm, bareModel) {
		modelAvailable = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"model":                    model,
		"model_available_accounts": modelAvailable,
		"available_accounts":       poolAvailable,
	})
}

// countsMapFrom 把 CountsDetailed 五元组打包成 /status 的域分组建模。
func countsMapFrom(total, healthy, cooling, disabled, inFlightFull int) map[string]int {
	return map[string]int{
		"total":          total,
		"healthy":        healthy,
		"cooling":        cooling,
		"disabled":       disabled,
		"in_flight_full": inFlightFull,
	}
}
