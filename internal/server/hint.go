package server

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/jsonscan"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// hasImagePart 报告聊天请求体是否携带多模态 image_url part（OpenAI 兼容形态
// messages[].content[] {type:"image_url"}）。畸形/其他形态一律 false（hint 侧
// 宁缺勿滥：判不出带图就不给「模型不支持图片」指向）。
func hasImagePart(body []byte) bool {
	// 快路径：零分配的形态扫描（jsonscan），与下方整树解析逐语义等价；
	// 扫描器拿不准（大小写变体 / 重复键 / 转义键 / 坏形态）时 ok=false 回落整树解析。
	if has, ok := jsonscan.HasImagePart(body); ok {
		return has
	}
	return hasImagePartTree(body)
}

// hasImagePartTree 是 hasImagePart 的整树解析回落路径（扫描器拿不准时调用）。
func hasImagePartTree(body []byte) bool {
	var peek struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &peek) != nil {
		return false
	}
	for _, m := range peek.Messages {
		// Text-only system/history messages use strings; tool-call messages
		// may use null. Neither should hide images in another message.
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if p.Type == "image_url" {
				return true
			}
		}
	}
	return false
}

// hintContext 组装 chatCompletions 的 gateway_hint 判定上下文：请求裸模型名 +
// 是否带图 + 模型目录 supports_images 声明（目录未收录 → ModelInCatalog=false，
// 不做「不支持」判定，防查不到误判）。仅错误路径调用（成功请求零开销）。
//
// 目录查询只读既有缓存快照（cachedModelsSnapshot），**不触发上游拉取**：错误路径
// 加一次 FetchModels 网络调用既拖慢错误响应、又污染上游调用语义（错误风暴时放大
// 请求量——与 WAF IP fail-fast 的「不放大请求量」哲学相悖）。缓存冷（最近 10min 未
// 拉过）→ ModelInCatalog=false，11133 退中性 hint（宁缺勿滥，不编造能力事实）。
func (h *Handler) hintContext(bareModel string, hasImage bool) upstream.HintContext {
	ctx := upstream.HintContext{Model: bareModel, HasImage: hasImage}
	if bareModel == "" {
		return ctx
	}
	// WB-20：模型目录按 ID 预计算索引（随 dynamicModelsCache 快照变化重建），O(1) 命中。
	if mi, ok := cachedModelInfo(bareModel); ok {
		ctx.ModelInCatalog = true
		ctx.ModelSupportsImages = mi.SupportsImages
		ctx.ModelSupportsImagesKnown = mi.SupportsImagesSet
	}
	return ctx
}

// modelCatalogIndex 是 cachedModelsSnapshot 按 ID 的预计算索引（WB-20）：错误风暴
// 下 hintContext 不再逐次线性扫模型目录。缓存以 (ids 底层切片首地址, 长度, fetched)
// 标识源快照，源变化自动重建，不依赖 dynamicModelsCache 写入点（测试/热更新同口径）。
var modelCatalogIndex struct {
	mu      sync.RWMutex
	ids     []upstream.ModelInfo
	fetched time.Time
	byID    map[string]upstream.ModelInfo
}

// cachedModelInfo 只读查模型目录缓存（TTL 内）里的单个模型信息；冷/过期/未收录 false。
func cachedModelInfo(id string) (upstream.ModelInfo, bool) {
	dynamicModelsCache.RLock()
	ids, fetched := dynamicModelsCache.ids, dynamicModelsCache.fetched
	dynamicModelsCache.RUnlock()
	if len(ids) == 0 || time.Since(fetched) >= dynamicModelsTTL {
		return upstream.ModelInfo{}, false
	}
	modelCatalogIndex.mu.RLock()
	if len(modelCatalogIndex.ids) == len(ids) && &modelCatalogIndex.ids[0] == &ids[0] &&
		modelCatalogIndex.fetched.Equal(fetched) {
		mi, ok := modelCatalogIndex.byID[id]
		modelCatalogIndex.mu.RUnlock()
		return mi, ok
	}
	modelCatalogIndex.mu.RUnlock()
	byID := make(map[string]upstream.ModelInfo, len(ids))
	for _, mi := range ids {
		if _, exists := byID[mi.ID]; !exists {
			byID[mi.ID] = mi // 与旧线性扫描一致：同 ID 取首条
		}
	}
	modelCatalogIndex.mu.Lock()
	modelCatalogIndex.ids = ids
	modelCatalogIndex.fetched = fetched
	modelCatalogIndex.byID = byID
	modelCatalogIndex.mu.Unlock()
	mi, ok := byID[id]
	return mi, ok
}

// hintOf 末端错误透传的统一 hint 入口：kind + 上游原文 + 请求上下文 →
// gateway_hint 文案（upstream.GatewayHint 单一事实来源）。uerr 为 nil 时回落
// body 原文判定（防御路径）。transport 层错误（lastErr 非 *upstream.Error 且
// 上游没回 body）→ 无 hint（不编造）。
// noHealthyHint 选号失败（no_healthy_account）的 gateway_hint。
//
// 裸模型名默认落 cn 域：池里若只有另一域的号，选号必然失败，而固定文案指向的
// /status 永远是健康的——客户端据此只会一直重试，看不到真正该改的是模型名。
// 这里在「请求确实是裸名」且「另一域有该模型的健康号」时，改写成可操作的带前缀
// 写法；其余情况一律退回固定文案（不编造能力事实）。
//
// 显式带前缀的请求不做改写：前缀不是它失败的原因，建议换域反而误导。
func (h *Handler) noHealthyHint(routeModel, realm, bareModel string) string {
	if routeModel != bareModel {
		return upstream.NoHealthyAccountHint()
	}
	other := "global"
	if realm == "global" {
		other = "cn"
	}
	if len(h.cfg.Pool.AvailableUIDsForModelRealm(bareModel, other)) > 0 {
		return upstream.NoHealthyAccountHintForModel(bareModel, other)
	}
	return upstream.NoHealthyAccountHint()
}

func (h *Handler) hintOf(kind upstream.ErrKind, body, bareModel string, hasImage bool, uerr *upstream.Error) string {
	msg := body
	if uerr != nil && uerr.Msg != "" {
		msg = uerr.Msg
	}
	return upstream.GatewayHint(kind, msg, h.hintContext(bareModel, hasImage))
}

// abnormalFinishReason 报告上游终态 finish_reason 是否属于「异常剪流」：
// abort/aborted/error/network_error 都不是正常收尾，请求记录不得记 success
// （流式与非流式/伪流式聚合出口共用同一口径）。
func abnormalFinishReason(s string) bool {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case "error", "abort", "aborted", "network_error":
		return true
	}
	return false
}

// responseFinishReason 取非流式聚合响应第一个 choice 的 finish_reason（空 = 没给）。
func responseFinishReason(resp map[string]any) string {
	choices, _ := resp["choices"].([]any)
	for _, ci := range choices {
		c, _ := ci.(map[string]any)
		if fr, _ := c["finish_reason"].(string); strings.TrimSpace(fr) != "" {
			return strings.TrimSpace(fr)
		}
	}
	return ""
}
