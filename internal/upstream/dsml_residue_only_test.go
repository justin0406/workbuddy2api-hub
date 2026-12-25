package upstream

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// ResidueOnly：剥离过整行孤立闭标签残片、且整条响应既无可见正文也无工具调用。
func TestMarkupRepairResidueOnly(t *testing.T) {
	orphan := "\n" + markupInvokeClose + "\n" + markupClose
	// 残片被切碎成多片：仍应只剥出空白、无可见正文、无调用。
	r := NewMarkupRepair(testTools, true)
	var out strings.Builder
	for i := 0; i < len(orphan); i += 5 {
		end := i + 5
		if end > len(orphan) {
			end = len(orphan)
		}
		emit, calls := r.Feed(orphan[i:end])
		if len(calls) != 0 {
			t.Fatalf("残片不该还原出调用: %+v", calls)
		}
		out.WriteString(emit)
	}
	out.WriteString(r.Flush())
	if strings.TrimSpace(out.String()) != "" {
		t.Fatalf("纯残片剥离后应无可见正文，got %q", out.String())
	}
	if r.Residue() == 0 {
		t.Fatalf("应计数残片行")
	}
	if !r.ResidueOnly() {
		t.Fatalf("纯残片流应判 ResidueOnly: residue=%d converted=%d", r.Residue(), r.Converted())
	}

	// 有可见正文 + 残片：剪掉残片但不算残缺流（客户端应正常收尾）。
	r2 := NewMarkupRepair(testTools, true)
	emit, _ := r2.Feed("已完成检查。\n" + markupInvokeClose + "\n" + markupClose)
	emit += r2.Flush()
	if !strings.Contains(emit, "已完成检查。") || strings.Contains(emit, "DSML") {
		t.Fatalf("正文+残片应保留正文并剪掉残片: %q", emit)
	}
	if r2.Residue() == 0 {
		t.Fatalf("应计数残片行")
	}
	if r2.ResidueOnly() {
		t.Fatalf("有可见正文时不得判 ResidueOnly")
	}

	// 正常还原出调用：不算残缺流。
	r3 := NewMarkupRepair(testTools, false)
	_, calls := r3.Feed(mkBlock(mkInvoke("exec_command", mkParam("cmd", "ls"))))
	r3.Flush()
	if len(calls) != 1 || r3.ResidueOnly() {
		t.Fatalf("还原出调用时不得判 ResidueOnly: calls=%d", len(calls))
	}

	// 禁用的修复器永不判 ResidueOnly。
	r4 := NewMarkupRepair(nil, false)
	r4.Feed(orphan)
	r4.Flush()
	if r4.ResidueOnly() {
		t.Fatalf("禁用的修复器不应判 ResidueOnly")
	}
}

// 非流式聚合：纯残片判 ResidueOnly 并写回剥离后的 content；有正文+残片不判残缺。
func TestRepairAggregatedResponseResidueOnly(t *testing.T) {
	orphan := "\n" + markupInvokeClose + "\n" + markupClose
	resp := aggregatedResponse(orphan, "stop")
	rep := RepairAggregatedResponse(resp, testTools, true)
	if !rep.ResidueOnly() || rep.Residue() == 0 {
		t.Fatalf("纯残片聚合体应判 ResidueOnly: %+v", rep)
	}
	msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if c, _ := msg["content"].(string); strings.Contains(c, "DSML") {
		t.Fatalf("纯残片应被剪掉: %q", c)
	}

	prose := aggregatedResponse("已完成检查。\n"+markupInvokeClose+"\n"+markupClose, "stop")
	rep2 := RepairAggregatedResponse(prose, testTools, true)
	if rep2.ResidueOnly() {
		t.Fatalf("有可见正文时不得判 ResidueOnly")
	}
	msg2 := prose["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if c, _ := msg2["content"].(string); c != "已完成检查。\n" {
		t.Fatalf("正文夹残片应剥掉残片行: %q", c)
	}

	// 已有原生 tool_calls：不算残缺流。
	withCalls := aggregatedResponse(orphan, "stop")
	withCalls["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"] = []any{
		map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "exec_command", "arguments": "{}"}},
	}
	if RepairAggregatedResponse(withCalls, testTools, true).ResidueOnly() {
		t.Fatalf("已有原生 tool_calls 时不得判 ResidueOnly")
	}
}

// StreamHint：纯残片流不应发 finish_reason=stop，应在流尾改发 upstream_parse error 帧
// 并返回 errOrphanMarkupStream（handler 据此记 stream_error）。
func TestStreamOrphanResidueOnlyFails(t *testing.T) {
	orphan := "\n" + markupInvokeClose + "\n" + markupClose
	raw := upstreamSSEWithContent([]string{orphan[:9], orphan[9:]}, "stop")
	rep := NewMarkupRepair(testTools, true)
	rec := httptest.NewRecorder()
	err := StreamHint(rec, strings.NewReader(raw), nil, WithMarkupRepair(rep))
	if !IsOrphanMarkupError(err) {
		t.Fatalf("应返回 IsOrphanMarkupError，got %v（body=%s）", err, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, markupPipe) {
		t.Fatalf("响应流仍残留 DSML 标记: %s", body)
	}
	if strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("残缺流不应提前发 finish_reason=stop: %s", body)
	}
	if !strings.Contains(body, `"code":"upstream_parse"`) || !strings.Contains(body, "orphan native tool call") {
		t.Fatalf("应写出 upstream_parse 残缺流错误帧: %s", body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Fatalf("应以 [DONE] 收尾: %s", body)
	}
	if rep.ResidueOnly() == false {
		t.Fatalf("修复器应判 ResidueOnly")
	}
}

// StreamHint：正文 + 残片时正常收尾（不误判残缺），残片被剪掉。
func TestStreamOrphanResidueWithProseCompletes(t *testing.T) {
	content := "已完成检查。\n" + markupInvokeClose + "\n" + markupClose
	raw := upstreamSSEWithContent([]string{content}, "stop")
	rep := NewMarkupRepair(testTools, true)
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil, WithMarkupRepair(rep)); err != nil {
		t.Fatalf("有正文的流不应报错: %v", err)
	}
	body := rec.Body.String()
	if strings.Contains(body, markupPipe) {
		t.Fatalf("响应流仍残留 DSML 标记: %s", body)
	}
	if strings.Contains(body, "upstream_parse") {
		t.Fatalf("有正文的流不应写 upstream_parse 错误帧: %s", body)
	}
	if !strings.Contains(body, "已完成检查。") || !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("含可见正文时应正常收尾: %s", body)
	}
}
