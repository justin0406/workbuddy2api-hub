package server

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// WB-20：预计算 AliasMatcher 与旧 modelAlias 查找（含通配优先级：长度降序、同长
// 字典序、空 target 跳过）逐项一致；Holder.Store 自动派生匹配器。
func TestAliasMatcherMatchesLegacyModelAlias(t *testing.T) {
	aliases := map[string]string{
		"cn:claude-*":  "cn:glm-5.3",
		"cn:*":         "cn:fallback",
		"global:*":     "global:fallback",
		"*":            "cn:star",
		"cn:claude-o*": "cn:glm-5.3o",
		"cn:exact":     "cn:glm-exact",
		"cn:empty":     "",
	}
	h := &Handler{}
	holder := livecfg.New(livecfg.Snapshot{ModelAliases: aliases})
	h.cfg.Live = holder
	queries := [][2]string{
		{"cn", "exact"}, {"cn", "EXACT"}, {"cn", "claude-3"}, {"cn", "claude-opus"},
		{"global", "claude-3"}, {"global", "whatever"}, {"cn", "other"}, {"global", "exact"},
		{"", ""}, {"cn", ""}, {"CN", "Claude-X"},
	}
	for _, q := range queries {
		got, gok := h.modelAlias(q[0], q[1])
		// legacy 参考实现（直接遍历 ModelAliases 的旧逻辑）。
		legacyKey := livecfg.Snapshot{ModelAliases: aliases}
		_ = legacyKey
		want, wok := legacyAliasRef(aliases, q[0], q[1])
		if got != want || gok != wok {
			t.Errorf("modelAlias(%q,%q) = (%q,%v) want (%q,%v)", q[0], q[1], got, gok, want, wok)
		}
	}
}

func legacyAliasRef(aliases map[string]string, realm, bare string) (string, bool) {
	if bare == "" {
		return "", false
	}
	key := ""
	for _, c := range []byte(realm) {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		key += string(c)
	}
	key += ":"
	for _, c := range []byte(bare) {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		key += string(c)
	}
	if target, ok := aliases[key]; ok {
		return target, true
	}
	bestKey, bestTarget := "", ""
	for pattern, target := range aliases {
		if target == "" || !containsWildcard(pattern) || !wildcardMatch(pattern, key) {
			continue
		}
		if bestKey == "" || len(pattern) > len(bestKey) ||
			(len(pattern) == len(bestKey) && pattern < bestKey) {
			bestKey, bestTarget = pattern, target
		}
	}
	return bestTarget, bestKey != ""
}

func containsWildcard(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '*' || s[i] == '?' {
			return true
		}
	}
	return false
}

// WB-20：hintContext 使用预计算目录索引，结果与旧线性扫描一致；目录热更新/过期后
// 自动失效重建。
func TestHintContextUsesCatalogIndex(t *testing.T) {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{
		{ID: "glm-5.3", SupportsImages: true, SupportsImagesSet: true},
		{ID: "glm-5.3", SupportsImages: false, SupportsImagesSet: true}, // 同 ID 取首条
		{ID: "deepseek-v4-flash"},
	}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	defer func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = nil
		dynamicModelsCache.fetched = time.Time{}
		dynamicModelsCache.lastFail = time.Time{}
		dynamicModelsCache.Unlock()
	}()
	h := &Handler{}
	ctx := h.hintContext("glm-5.3", true)
	if !ctx.ModelInCatalog || !ctx.ModelSupportsImages || !ctx.ModelSupportsImagesKnown {
		t.Fatalf("hintContext 索引结果异常: %+v", ctx)
	}
	if ctx2 := h.hintContext("nope", false); ctx2.ModelInCatalog {
		t.Fatalf("未收录模型不应命中: %+v", ctx2)
	}
	// 目录更新（新切片）后索引自动重建。
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "glm-5.3", SupportsImages: false, SupportsImagesSet: true}}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.Unlock()
	if ctx3 := h.hintContext("glm-5.3", false); !ctx3.ModelInCatalog || ctx3.ModelSupportsImages {
		t.Fatalf("目录更新后索引未重建: %+v", ctx3)
	}
	// 过期（TTL 外）不命中。
	dynamicModelsCache.Lock()
	dynamicModelsCache.fetched = time.Now().Add(-2 * dynamicModelsTTL)
	dynamicModelsCache.Unlock()
	if ctx4 := h.hintContext("glm-5.3", false); ctx4.ModelInCatalog {
		t.Fatalf("目录过期不应命中: %+v", ctx4)
	}
}
