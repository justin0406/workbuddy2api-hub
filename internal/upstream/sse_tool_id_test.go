package upstream

import (
	"strings"
	"testing"
)

func firstToolCallInFrame(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	choices, _ := frame["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("no choices: %#v", frame)
	}
	c, _ := choices[0].(map[string]any)
	delta, _ := c["delta"].(map[string]any)
	tcs, _ := delta["tool_calls"].([]any)
	if len(tcs) == 0 {
		t.Fatalf("no tool_calls: %#v", frame)
	}
	tc, _ := tcs[0].(map[string]any)
	return tc
}

// TestStreamHintKeepsFirstToolCallID 后续分片即使带 id（空串）也不能覆盖首片 id；
// 首片缺 type 时补 function（issue #547）。
func TestStreamHintKeepsFirstToolCallID(t *testing.T) {
	raw := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_real\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"arguments\":\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	frames := streamedIDFrames(t, raw)
	if len(frames) < 2 {
		t.Fatalf("frames=%d want >=2", len(frames))
	}
	first := firstToolCallInFrame(t, frames[0])
	if first["id"] != "call_real" {
		t.Fatalf("first id=%v want call_real", first["id"])
	}
	if first["type"] != "function" {
		t.Fatalf("first type=%v want function", first["type"])
	}
	second := firstToolCallInFrame(t, frames[1])
	if _, ok := second["id"]; ok {
		t.Fatalf("后续分片不应再带 id（会覆盖客户端已有 call_id）: %#v", second)
	}
}

// TestStreamHintFillsBlankFirstToolCallIDAndLateName 首片 id 为空白时补 call_wb_xxx；
// 首片只有 id 没 name 时，后续分片才到的 name 不得被当成重复分片删掉（issue #547）。
func TestStreamHintFillsBlankFirstToolCallIDAndLateName(t *testing.T) {
	raw := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"   \",\"function\":{\"arguments\":\"{\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"name\":\"lookup\",\"arguments\":\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	frames := streamedIDFrames(t, raw)
	first := firstToolCallInFrame(t, frames[0])
	id, _ := first["id"].(string)
	if !strings.HasPrefix(id, "call_wb_") || len(id) <= len("call_wb_") {
		t.Fatalf("空白首片 id 应补成 call_wb_xxx，got %q", id)
	}
	if first["type"] != "function" {
		t.Fatalf("type=%v want function", first["type"])
	}
	second := firstToolCallInFrame(t, frames[1])
	fn, _ := second["function"].(map[string]any)
	if fn["name"] != "lookup" {
		t.Fatalf("首片缺 name 时后续补上的 name 不应被删: %#v", second)
	}
}

// TestAggregateFillsMissingToolCallID 聚合路径同样给空 id/type 兜底。
func TestAggregateFillsMissingToolCallID(t *testing.T) {
	raw := "data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"arguments\":\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	resp, err := Aggregate(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	choices, _ := resp["choices"].([]any)
	c, _ := choices[0].(map[string]any)
	msg, _ := c["message"].(map[string]any)
	calls, _ := msg["tool_calls"].([]map[string]any)
	if len(calls) != 1 {
		t.Fatalf("calls=%d want 1", len(calls))
	}
	id, _ := calls[0]["id"].(string)
	if !strings.HasPrefix(id, "call_wb_") {
		t.Fatalf("Aggregate 应收尾补齐空 id，got %q", id)
	}
	if calls[0]["type"] != "function" {
		t.Fatalf("type=%v want function", calls[0]["type"])
	}
}

// streamedIDFrames 把 raw 经 Stream 归一后的 JSON 帧解析出来（跳过 [DONE]/注释）。
func streamedIDFrames(t *testing.T, raw string) []map[string]any {
	t.Helper()
	frames, _ := streamFrames(t, raw)
	return frames
}
