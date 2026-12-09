// sse_data_prefix_test.go SSE 字段名后的冒号允许省略空格（WHATWG SSE §field-value）：
// `data:{...}` / `data:[DONE]` 都是合法帧。旧实现只认 "data: "（带空格），这两种形态
// 整帧被当普通行原样写出、**不计 validFrames**，流尾因「零有效帧」补一个
// empty upstream stream —— 上游明明正常发了正文，客户端却拿到 500 形错误帧。
package upstream

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

const sseContentFrame = `{"choices":[{"index":0,"delta":{"content":"hi"}}]}`

// TestStreamHintParsesDataWithoutSpace 无空格 data 帧必须被解析并计入有效帧。
func TestStreamHintParsesDataWithoutSpace(t *testing.T) {
	raw := "data:" + sseContentFrame + "\n\n" +
		"data:[DONE]\n\n"

	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil); err != nil {
		t.Fatalf("不该返回错误: %v", err)
	}
	body := rec.Body.String()

	if strings.Contains(body, "empty upstream stream") {
		t.Fatalf("无空格 data 帧被漏成零有效帧（补了 empty upstream stream）: %q", body)
	}
	if !strings.Contains(body, `"content":"hi"`) {
		t.Fatalf("正文帧丢失: %q", body)
	}
	if n := strings.Count(body, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 出现 %d 次 want 1: %q", n, body)
	}
}

// TestStreamHintDoneWithoutSpaceEndsStream `data:[DONE]` 必须终止读取：DONE 之后的
// 任何字节（含合法帧）一律不再透传。
func TestStreamHintDoneWithoutSpaceEndsStream(t *testing.T) {
	raw := "data:" + sseContentFrame + "\n\n" +
		"data:[DONE]\n\n" +
		`data:{"choices":[{"index":0,"delta":{"content":"after-done"}}]}` + "\n\n"

	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil); err != nil {
		t.Fatalf("不该返回错误: %v", err)
	}
	body := rec.Body.String()

	if strings.Contains(body, "after-done") {
		t.Fatalf("[DONE] 之后的帧被透传了: %q", body)
	}
	if strings.Contains(body, "empty upstream stream") {
		t.Fatalf("不该走空流兜底: %q", body)
	}
	if n := strings.Count(body, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 出现 %d 次 want 1: %q", n, body)
	}
}

// TestStreamHintStripsOnlyOneSpace 冒号后**只**剥一个可选空格：`data:  x` 的 payload
// 是 " x"（SSE 语义），不得用 TrimSpace 把多个空格一起吃掉；也不得因为多出的空格把
// `[DONE]` 误判成普通帧。
func TestStreamHintStripsOnlyOneSpace(t *testing.T) {
	// 两个空格 + JSON：payload = " {..}"，仍是合法 JSON（json 跳过前导空白），计入有效帧。
	t.Run("json payload keeps one leading space", func(t *testing.T) {
		raw := "data:  " + sseContentFrame + "\n\n" + "data: [DONE]\n\n"
		rec := httptest.NewRecorder()
		if err := StreamHint(rec, strings.NewReader(raw), nil); err != nil {
			t.Fatalf("不该返回错误: %v", err)
		}
		body := rec.Body.String()
		if strings.Contains(body, "empty upstream stream") {
			t.Fatalf("两个空格的 data 帧被漏成零有效帧: %q", body)
		}
		if !strings.Contains(body, `"content":"hi"`) {
			t.Fatalf("正文帧丢失: %q", body)
		}
	})

	// 两个空格 + [DONE]：payload = " [DONE]"，**不是** [DONE]，不得终止流，也不得被
	// TrimSpace 洗成 [DONE]。它是非 JSON 帧 → 原样降级写出（保留一个前导空格），
	// 于是本流零有效帧，走空流兜底并返回 errEmptyStream。
	t.Run("[DONE] with two spaces is not the terminator", func(t *testing.T) {
		raw := "data:  [DONE]\n\n"
		rec := httptest.NewRecorder()
		err := StreamHint(rec, strings.NewReader(raw), nil)
		if !errors.Is(err, errEmptyStream) {
			t.Fatalf("err = %v want errEmptyStream（payload 保留前导空格 → 非 JSON 帧 → 零有效帧）", err)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "data:  [DONE]") {
			t.Fatalf("payload 的前导空格被多吃了（应只剩一个空格）: %q", body)
		}
	})
}

// TestStreamHintSingleSpaceUnchanged 回归：带一个空格的常规形态逐字节不变。
func TestStreamHintSingleSpaceUnchanged(t *testing.T) {
	raw := "data: " + sseContentFrame + "\n\n" +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	if err := StreamHint(rec, strings.NewReader(raw), nil); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if strings.Contains(body, "empty upstream stream") || !strings.Contains(body, `"content":"hi"`) {
		t.Fatalf("常规形态被破坏: %q", body)
	}
	if n := strings.Count(body, "[DONE]"); n != 1 {
		t.Fatalf("[DONE] 出现 %d 次 want 1: %q", n, body)
	}
}
