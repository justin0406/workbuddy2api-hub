package server

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestFetchDynamicModelsFallsBackToStaleSnapshot 模型目录拉取失败（TTL 已过）时
// 沿用上次成功快照，而不是返回空把 /v1/models 的 cn: 段整段抹掉。
func TestFetchDynamicModelsFallsBackToStaleSnapshot(t *testing.T) {
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "stale-cn-model"}}
	dynamicModelsCache.fetched = time.Now().Add(-time.Hour)
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	defer func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = nil
		dynamicModelsCache.fetched = time.Time{}
		dynamicModelsCache.lastFail = time.Time{}
		dynamicModelsCache.Unlock()
	}()

	// FetchModels 并发探测 v3/config 与 enterprise 两个端点，计数用原子量（-race）。
	var calls atomic.Int32
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls.Add(1)
		return 500, `{"code":0,"msg":"boom"}`, false
	})
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}), Upstream: up})

	got := h.fetchDynamicModels()
	if len(got) != 1 || got[0].ID != "stale-cn-model" {
		t.Fatalf("失败应回退上次成功快照，got=%v", got)
	}
	if calls.Load() == 0 {
		t.Fatal("TTL 已过应真去拉一次上游")
	}
	if len(h.fetchDynamicModels()) != 1 {
		t.Fatal("负缓存期内也应继续返回旧快照")
	}
}
