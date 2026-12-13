// realmroute.go 裸名域偏好（issue #320）：客户端发不带前缀的模型名时，按
// models.bare_realm 决定实际出站域。默认（空 / cn）零变化；显式 cn: / global:
// 前缀与别名目标永远不被改写。
//
// 为什么目录是硬前提：选号链路的 realm 过滤（PickExcludingForRealm）只保证
// 「挑到的号在这个域且健康」，不保证该域真的有这个模型——两域目录并不同
// （cn: hunyuan-image-alpha 这类媒体模型 global 就没有）。裸名若取全池，一旦
// 落到没有该模型的域，上游回的是请求级 4xx（11102/11158），按既有口径不换号、
// 直接失败——比「固定走 cn」糟糕得多。所以每个域都要先过「目录里有这个模型」
// 这一关，目录未知（未探测/探测失败）的域不参与选择，宁可退回 cn 现状。
package server

import (
	"slices"
	"strings"
)

// bareRealmChoice 裸名域偏好的纯判定（可测）。cnIDs / glNames 传 nil 表示该域
// 目录未知（不参与选择）；capCN / capGL 是该域对 bare 的可接号数
// （Pool.CapacityForModel 的口径：健康 + 规则放行 + 未触积分线，不含在途占用）。
//
// 返回值只会是 "cn" 或 "global"：
//   - pref "global"：global 目录已知、确有该模型且有健康号 → global，否则 cn；
//   - pref "auto"：两域目录都已知时，可接号数多者胜、平手回 cn；
//   - 其余（"" / "cn" / 未知值）：cn（现状）。
func bareRealmChoice(pref, bare string, cnIDs, glNames []string, capCN, capGL int) string {
	cn, gl := capCN, capGL
	if len(cnIDs) == 0 || !slices.Contains(cnIDs, bare) {
		cn = 0 // 目录未知或明确没有：这个域不能接裸名
	}
	if len(glNames) == 0 || !slices.Contains(glNames, bare) {
		gl = 0
	}
	// cn 号还在但 CN 目录拉不到（未探测/失败）：auto 档的比较失去意义，退回 cn 现状
	// 比赌另一域有没有这个模型安全（纯 global 部署没有 cn 号，不受影响）。
	// 这条闸只对 auto 成立：global 档压根不查 CN 目录（cnIDs 恒为 nil），套上去会让
	// 「有 cn 号 + 选了 global」的部署永远落 cn（#320 真号实测踩到）。
	if pref == "auto" && len(cnIDs) == 0 && capCN > 0 {
		gl = 0
	}
	switch pref {
	case "global":
		if gl > 0 {
			return "global"
		}
	case "auto":
		if gl > cn {
			return "global"
		}
	}
	return "cn"
}

// modelRouteRealms 按 models.routes 给裸名定域，返回**有序候选**（nil, false = 没有规则命中）。
//
// 多条命中取最长匹配名：精确条目天然压过通配（"claude-sonnet" > "claude-*"），
// 同长度不可能并存（map 的键去重过），因此规则集是确定的。
func (h *Handler) modelRouteRealms(bare string) ([]string, bool) {
	routes := h.loadLive().ModelRoutes
	if len(routes) == 0 {
		return nil, false
	}
	lower := strings.ToLower(bare)
	var realms []string
	best := -1
	for pat, r := range routes {
		if !matchModelRoute(pat, lower) {
			continue
		}
		if len(pat) > best {
			realms, best = r, len(pat)
		}
	}
	if best < 0 || len(realms) == 0 {
		return nil, false
	}
	return realms, true
}

// matchModelRoute 匹配名单条：结尾 "*" 作前缀匹配，其余按整名相等。
//
// 不做中间的 "*" 与正则：模型名里的通配只在前缀这一种写法下语义明确，正则化
// 会让「配置错误但看起来生效」变成排查噩梦。
func matchModelRoute(pat, bare string) bool {
	if strings.HasSuffix(pat, "*") {
		return strings.HasPrefix(bare, strings.TrimSuffix(pat, "*"))
	}
	return pat == bare
}

// bareRealmRoute 裸名请求的实际出站域。从 livecfg 快照读偏好档；关掉 global
// 逃生门（features.global_enabled）时偏好无从谈起，直接回 cn。
//
// models.routes 命中时逐模型覆盖偏好档：规则只换 pref，后面「目录里有这个模型」
// 与「该域有健康号」的闸继续生效——钉 global 但 global 没这个模型时仍回 cn。
func (h *Handler) bareRealmRoute(bare string) string {
	pref := strings.ToLower(strings.TrimSpace(h.loadLive().BareRealm))
	if cands, ok := h.modelRouteRealms(bare); ok {
		// 单目标：与旧行为逐字等价（规则只换 pref，后面几道闸照旧）。
		// 多目标：按序取第一个「开关允许 + 目录有 + 还有可接号」的域；一个都没有时
		// 退回第一个候选走旧闸，让池子按现状回 429/503，而不是在这里造一个新的错。
		if pick, ok2 := h.pickRoutedRealm(bare, cands); ok2 {
			pref = pick
		} else {
			pref = cands[0]
		}
	}
	if pref != "global" && pref != "auto" {
		return "cn"
	}
	if !h.cfg.GlobalEnabled {
		return "cn"
	}
	capCN, _ := h.cfg.Pool.CapacityForModel(bare, "cn")
	capGL, _ := h.cfg.Pool.CapacityForModel(bare, "global")
	var cnIDs []string
	if pref == "auto" {
		// CN 目录 10min TTL；冷缓存时这次调用会打一次上游（FetchModels）。
		// 只在 auto 档需要（global 档以 global 目录为准、cn 是兜底）。
		for _, mi := range h.fetchDynamicModels() {
			cnIDs = append(cnIDs, mi.ID)
		}
	}
	// global 目录优先读只读快照（零成本）；缓存为空才补一次探测——探测走
	// fetchGlobalModels，内部会 Pick 一次 global 号（有 lastUsed 副作用），
	// 每小时最多发生一次，不能每个裸名请求都走。
	glNames := h.cfg.Upstream.GlobalModelsSnapshot()
	if len(glNames) == 0 {
		glNames, _ = h.fetchGlobalModels()
	}
	return bareRealmChoice(pref, bare, cnIDs, glNames, capCN, capGL)
}

// pickRoutedRealm 在有序候选里挑第一个能接这个裸名的域（models.routes 多目标兜底）。
//
// 判据按代价从低到高：
//   - global 候选要先过 features.global_enabled（关着就没这个域）；
//   - 目录：global 用只读快照（空才补一次探测），cn 不做目录校验——CN 目录要打上游
//     才有，为了兜底每请求拉一次不划算，而 cn 是默认域，缺模型时上游回 11102 属于
//     请求级错误，与「固定走 cn」的既有口径一致；
//   - 可接号数 > 0（Pool.CapacityForModel 口径：健康 + 规则放行 + 未触积分线）。
//
// 单目标（len<2）直接返回 false：那是「钉死」语义，不该被顺延掉。
func (h *Handler) pickRoutedRealm(bare string, cands []string) (string, bool) {
	if len(cands) < 2 {
		return "", false
	}
	var glNames []string
	for _, r := range cands {
		switch r {
		case "global":
			if !h.cfg.GlobalEnabled {
				continue
			}
			if glNames == nil {
				glNames = h.cfg.Upstream.GlobalModelsSnapshot()
				if len(glNames) == 0 {
					glNames, _ = h.fetchGlobalModels()
				}
			}
			if len(glNames) == 0 || !slices.Contains(glNames, bare) {
				continue // 目录未知 / 没有这个模型：global 接不了裸名
			}
		case "cn":
			// 不做目录校验，理由见函数头。
		default:
			continue
		}
		if cap, _ := h.cfg.Pool.CapacityForModel(bare, r); cap > 0 {
			return r, true
		}
	}
	return "", false
}
