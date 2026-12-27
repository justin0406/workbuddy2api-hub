package server

import (
	"io"
	"strings"
	"testing"
	"time"
)

// WB-04 预筛：纯 content 增量帧（含空 tool_calls / 空 finish_reason / usage:null）跳过
// 解析不影响统计；后续 usage / finish_reason / error / 非空 tool_calls 仍被采信。
func TestStatsReaderPrefilterKeepsObservability(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`data: {"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":""}],"usage":null}` + "\n\n")
	for i := 0; i < 50; i++ {
		sb.WriteString(`data: {"id":"x","choices":[{"index":0,"delta":{"content":"增量","tool_calls":[]},"finish_reason":null}],"usage":null}` + "\n\n")
	}
	sb.WriteString(`data: {"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"f","arguments":"{}"}}]},"finish_reason":null}]}` + "\n\n")
	sb.WriteString(`data: {"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\n")
	sb.WriteString("data: [DONE]\n\n")

	r := newChatStatsReaderSince(strings.NewReader(sb.String()), time.Now())
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != sb.String() {
		t.Fatalf("stats reader must pass through bytes unchanged (got %d want %d)", len(raw), sb.Len())
	}
	if !r.seen {
		t.Fatal("首帧应被解析并记录 TTFB")
	}
	if !r.SawToolCalls() {
		t.Fatal("非空 tool_calls 应被采信")
	}
	if r.FinishReason() != "tool_calls" {
		t.Fatalf("finish_reason=%q want tool_calls", r.FinishReason())
	}
	if n, ok := r.TotalTokens(); !ok || n != 15 {
		t.Fatalf("total_tokens=%d ok=%v want 15", n, ok)
	}
}
