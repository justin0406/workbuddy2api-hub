package server

import (
	"strings"
	"testing"
)

// WB-18：路由表驱动后，trace 路径集合与旧 isChatEntry、保留根与旧
// reservedPanelRoots 必须逐项一致；每个路由首段都在保留根集合内；pattern 无重复。
func TestRouteTableDerivesTraceAndReservedRoots(t *testing.T) {
	wantTrace := []string{
		"/v1/chat/completions", "/v1/responses", "/v1/messages", "/messages",
		"/v1/images/generations", "/v1/images/edits",
		"/v1/videos", "/v1/videos/generations", "/v1/videos/tasks",
		"/v1/3d/generations", "/v1/3d/tasks",
		"/v1/search", "/v1/fetch", "/v1/tools/search", "/v1/tools/fetch", "/v1/embeddings",
		"/v1/audio/speech", "/v1/audio/transcriptions",
	}
	h := NewHandler(Config{})
	if len(h.tracePaths) != len(wantTrace) {
		t.Fatalf("tracePaths 数量=%d want %d: %v", len(h.tracePaths), len(wantTrace), h.tracePaths)
	}
	for _, p := range wantTrace {
		if !h.tracePaths[p] {
			t.Errorf("tracePaths 缺少 %s", p)
		}
	}

	wantRoots := []string{"v1", "v2", "admin", "healthz", "metrics", "status", "mcp", "messages", "codex"}
	if len(reservedPanelRoots) != len(wantRoots) {
		t.Fatalf("reservedPanelRoots=%v want %v", reservedPanelRoots, wantRoots)
	}
	for _, r := range wantRoots {
		if !reservedPanelRoots[r] {
			t.Errorf("reservedPanelRoots 缺少 %s", r)
		}
	}

	seen := map[string]bool{}
	for _, rt := range handlerRoutes {
		if seen[rt.pattern] {
			t.Errorf("重复路由 pattern: %s", rt.pattern)
		}
		seen[rt.pattern] = true
		path := routePath(rt.pattern)
		if !strings.HasPrefix(path, "/") {
			t.Errorf("pattern 路径异常: %s", rt.pattern)
		}
		seg := strings.TrimPrefix(path, "/")
		if i := strings.IndexByte(seg, '/'); i >= 0 {
			seg = seg[:i]
		}
		if !reservedPanelRoots[strings.ToLower(seg)] {
			t.Errorf("路由 %s 的首段 %q 未进 reservedPanelRoots", rt.pattern, seg)
		}
		if rt.trace && !strings.HasPrefix(rt.pattern, "POST ") {
			t.Errorf("trace 路由必须是 POST: %s", rt.pattern)
		}
	}
	// 旧 isChatEntry 里的路径必须都在表里注册成 POST 路由。
	for p := range h.tracePaths {
		found := false
		for _, rt := range handlerRoutes {
			if rt.pattern == "POST "+p && rt.trace {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("trace 路径 %s 没有对应 POST 路由", p)
		}
	}
}
