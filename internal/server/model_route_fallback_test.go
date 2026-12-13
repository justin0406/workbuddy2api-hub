package server

import (
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// models.routes 的有序候选兜底：`gemini-3-pro=cn|global` 在 cn 没有可接号时顺延
// global；单目标（只有 cn）保持「钉死」语义，不会被顺延掉——同一份配置里两种语义
// 必须能区分，否则「钉域」这个功能的承诺就失效了。
func TestModelRouteFallsThroughToNextCandidate(t *testing.T) {
	// 只有 global 号：cn 可接号为 0 → 应顺延。
	p := testPoolWith(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool:          p,
		GlobalEnabled: true,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			ModelRoutes: map[string][]string{"gemini-*": {"cn", "global"}},
		}),
	})
	h.cfg.Upstream.StoreGlobalModelsForTest([]string{"gemini-3-pro"})
	if got := h.bareRealmRoute("gemini-3-pro"); got != "global" {
		t.Fatalf("cn 无号时应顺延 global，got %q", got)
	}

	// 同一个池子，配置只写 cn：钉死语义，即使 cn 没号也回 cn（让池子按现状回 503）。
	h2 := NewHandler(Config{
		Pool:          p,
		GlobalEnabled: true,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			ModelRoutes: map[string][]string{"gemini-*": {"cn"}},
		}),
	})
	h2.cfg.Upstream.StoreGlobalModelsForTest([]string{"gemini-3-pro"})
	if got := h2.bareRealmRoute("gemini-3-pro"); got != "cn" {
		t.Fatalf("单目标应钉死 cn，got %q", got)
	}
}

// global 在候选前面但目录里没有这个模型：顺延到 cn，而不是把裸名发到没有该模型的域
// （那会换来请求级 11102，比「固定走 cn」更糟）。
func TestModelRouteSkipsCandidateWithoutModelInCatalog(t *testing.T) {
	p := testPoolWith(
		&auth.Auth{UID: "c1", AccessToken: "at-c", ExpiresAt: 9999999999},
		&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{
		Pool:          p,
		GlobalEnabled: true,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			ModelRoutes: map[string][]string{"claude-*": {"global", "cn"}},
		}),
	})
	h.cfg.Upstream.StoreGlobalModelsForTest([]string{"gpt-5.4"}) // 目录里没有 claude
	if got := h.bareRealmRoute("claude-opus-4"); got != "cn" {
		t.Fatalf("global 目录缺该模型时应顺延 cn，got %q", got)
	}
}

// 候选里 global 排第一但逃生门关着：跳过它，直接取 cn。
func TestModelRouteSkipsGlobalWhenEscapeHatchOff(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "c1", AccessToken: "at-c", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool:          p,
		GlobalEnabled: false,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			ModelRoutes: map[string][]string{"claude-*": {"global", "cn"}},
		}),
	})
	h.cfg.Upstream.StoreGlobalModelsForTest([]string{"claude-opus-4"})
	if got := h.bareRealmRoute("claude-opus-4"); got != "cn" {
		t.Fatalf("global 关着时应取 cn，got %q", got)
	}
}

// 两个候选都接不了（cn 无号、global 目录缺模型）：退回第一个候选走旧闸，
// 保持「有规则就用规则的首选」这个可预测性，不在路由层造新错误。
func TestModelRouteAllCandidatesUnusableKeepsFirst(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "g1", Domain: "www.workbuddy.ai", AccessToken: "at-g", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool:          p,
		GlobalEnabled: true,
		Upstream:      upstream.New(),
		Live: livecfg.New(livecfg.Snapshot{
			ModelRoutes: map[string][]string{"x-*": {"cn", "global"}},
		}),
	})
	h.cfg.Upstream.StoreGlobalModelsForTest([]string{"other-model"})
	if got := h.bareRealmRoute("x-model"); got != "cn" {
		t.Fatalf("候选全不可用时应退回 cn，got %q", got)
	}
}
