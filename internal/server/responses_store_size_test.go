package server

import "testing"

// 缺省上限收紧到 16MiB（旧的 64MiB 对 407MB 小机器偏大），且可按配置覆盖。
func TestResponsesStoreSizeDefaultAndOverride(t *testing.T) {
	if responsesStoreMaxBytes != 16<<20 {
		t.Fatalf("缺省上限应为 16MiB，实际 %d", responsesStoreMaxBytes)
	}
	if s := newResponsesStore(); s.maxBytes != 16<<20 {
		t.Fatalf("newResponsesStore 应取缺省上限，实际 %d", s.maxBytes)
	}
	if s := newResponsesStoreSized(0); s.maxBytes != 16<<20 {
		t.Fatalf("maxBytes=0 应回落缺省，实际 %d", s.maxBytes)
	}
	if s := newResponsesStoreSized(64 << 20); s.maxBytes != 64<<20 {
		t.Fatalf("显式配置应生效，实际 %d", s.maxBytes)
	}
	// Handler 侧必须把配置传下去（不传 = 缺省）。
	h := NewHandler(Config{ResponsesStoreMaxBytes: 1 << 20})
	if h.respStore.maxBytes != 1<<20 {
		t.Fatalf("Handler 未把 ResponsesStoreMaxBytes 传给档案表，实际 %d", h.respStore.maxBytes)
	}
}
