// model_route_test.go models.routes 逐模型钉域（"claude-*=global"）。
//
// 守三件事：
//  1. 匹配语义：整名相等 / 结尾 * 前缀匹配，其余一律不匹配；
//  2. 多条命中取最长匹配名（精确压过通配）；
//  3. 规则只换偏好档，global 的两道既有闸（逃生门 / 目录里有这个模型）继续生效。
package server

import (
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

func TestMatchModelRoute(t *testing.T) {
	cases := []struct {
		pat, bare string
		want      bool
	}{
		{"claude-sonnet-4", "claude-sonnet-4", true},
		{"claude-sonnet-4", "claude-sonnet-4-5", false}, // 整名相等，不是前缀
		{"claude-*", "claude-opus-4", true},
		{"claude-*", "gpt-5.4", false},
		{"glm-*", "glm", false}, // 前缀后面必须还有东西才叫匹配？——"glm-" 是前缀，"glm" 不含短横
		{"*", "anything", true}, // 全通配在配置校验层被拒，匹配层仍按语义返回 true
	}
	for _, c := range cases {
		if got := matchModelRoute(c.pat, c.bare); got != c.want {
			t.Errorf("matchModelRoute(%q,%q)=%v want %v", c.pat, c.bare, got, c.want)
		}
	}
}

func TestModelRouteRealmLongestWins(t *testing.T) {
	h := NewHandler(Config{
		Pool: testPoolWith(),
		Live: livecfg.New(livecfg.Snapshot{ModelRoutes: map[string][]string{
			"claude-*":        {"global"},
			"claude-sonnet-4": {"cn"},
			"glm-*":           {"global"},
		}}),
	})
	// 精确条目压过通配：claude-sonnet-4 钉的是 cn。
	if realms, ok := h.modelRouteRealms("claude-sonnet-4"); !ok || len(realms) != 1 || realms[0] != "cn" {
		t.Errorf("claude-sonnet-4 → (%v,%v) want ([cn],true)", realms, ok)
	}
	if realms, ok := h.modelRouteRealms("claude-opus-4"); !ok || len(realms) != 1 || realms[0] != "global" {
		t.Errorf("claude-opus-4 → (%v,%v) want ([global],true)", realms, ok)
	}
	if _, ok := h.modelRouteRealms("gpt-5.4"); ok {
		t.Error("没有规则命中的模型不该返回 ok")
	}
}

// 钉 cn 直接把裸名的默认档从 global 扳回 cn：规则是逐模型覆盖，不是「建议」。
func TestModelRoutePinsCNOverGlobalPref(t *testing.T) {
	h := NewHandler(Config{
		Pool:          testPoolWith(),
		GlobalEnabled: true,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			BareRealm:   "global",
			ModelRoutes: map[string][]string{"glm-*": {"cn"}},
		}),
	})
	if got := h.bareRealmRoute("glm-5.3"); got != "cn" {
		t.Fatalf("glm-5.3 被钉 cn，got %q", got)
	}
}

// 钉 global 但 global 逃生门关着：回落 cn，不能凭规则绕过开关。
func TestModelRouteGlobalNeedsEscapeHatch(t *testing.T) {
	h := NewHandler(Config{
		Pool:          testPoolWith(),
		GlobalEnabled: false,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			ModelRoutes: map[string][]string{"claude-*": {"global"}},
		}),
	})
	if got := h.bareRealmRoute("claude-opus-4"); got != "cn" {
		t.Fatalf("global_enabled=false 时应回 cn，got %q", got)
	}
}

// 钉 global、开关开着，但该域目录没有这个模型（也没有 global 号）：仍回 cn。
// 这是「钉错域会换来请求级 4xx」的那道闸，规则不能跳过它。
func TestModelRouteGlobalNeedsModelInCatalog(t *testing.T) {
	h := NewHandler(Config{
		Pool:          testPoolWith(),
		GlobalEnabled: true,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			ModelRoutes: map[string][]string{"claude-*": {"global"}},
		}),
	})
	if got := h.bareRealmRoute("claude-opus-4"); got != "cn" {
		t.Fatalf("global 目录里没有该模型时应回 cn，got %q", got)
	}
}
