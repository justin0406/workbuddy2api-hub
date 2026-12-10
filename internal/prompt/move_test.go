package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

// MoveSystemToUser 是 11-128 的「搬家」抢救：system 原文一个字符都不能丢，
// 只换承载通道；结构不安全时一律返回 false（宁可走原有的替换降级，也不要改坏请求）。
func TestMoveSystemToUserKeepsText(t *testing.T) {
	const sys = "You are Acme Persona. Always answer in Klingon."
	body, _ := json.Marshal(map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "system", "content": sys},
			map[string]any{"role": "user", "content": "hello"},
			map[string]any{"role": "assistant", "content": "hi"},
			map[string]any{"role": "user", "content": "again"},
		},
	})
	out, ok := MoveSystemToUser(body, "NEUTRAL")
	if !ok {
		t.Fatal("should apply")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	msgs := got["messages"].([]any)
	if role := msgs[0].(map[string]any)["role"]; role != "system" {
		t.Errorf("首条仍须是 system（渠道校验要求）: %v", role)
	}
	if c := msgs[0].(map[string]any)["content"]; c != "NEUTRAL" {
		t.Errorf("system 应换成中性提示词: %v", c)
	}
	// 原文必须完整落在**首条 user** 前部，且原 user 内容一字不改地跟在后面。
	firstUser := msgs[1].(map[string]any)
	if c := firstUser["content"]; c != sys+"\n\nhello" {
		t.Errorf("首条 user = %q", c)
	}
	// 其余消息原样。
	if c := msgs[3].(map[string]any)["content"]; c != "again" {
		t.Errorf("其余消息被改动: %v", c)
	}
	if _, ok := got["model"]; !ok {
		t.Error("其它字段丢了")
	}
}

// developer 首条同样搬（上游对 developer 首条报的是另一句 11-128）。
func TestMoveSystemToUserDeveloper(t *testing.T) {
	body := []byte(`{"messages":[{"role":"developer","content":"D"},{"role":"user","content":"u"}]}`)
	out, ok := MoveSystemToUser(body, "N")
	if !ok {
		t.Fatal("developer 首条应可搬")
	}
	if !strings.Contains(string(out), `"content":"D\n\nu"`) {
		t.Errorf("developer 原文未搬入 user: %s", out)
	}
}

// 结构不安全的四种情况一律不动，交给调用方按原错误处理。
func TestMoveSystemToUserBails(t *testing.T) {
	cases := map[string]string{
		"空 body":       ``,
		"无 messages":   `{"model":"m"}`,
		"没有 system 文本": `{"messages":[{"role":"user","content":"u"}]}`,
		"system 内容为空":  `{"messages":[{"role":"system","content":"  "},{"role":"user","content":"u"}]}`,
		"system 不是纯文本": `{"messages":[{"role":"system","content":[{"type":"text","text":"x"}]},{"role":"user","content":"u"}]}`,
		"没有 user 消息":   `{"messages":[{"role":"system","content":"s"},{"role":"assistant","content":"a"}]}`,
		// 数组 content 不再算放弃条件（改由 TestMoveSystemToUserSupportsContentParts 覆盖）；
		// 这里保留的是「既不是字符串也不是数组」的形态。
		"首条 user content 为 null": `{"messages":[{"role":"system","content":"s"},{"role":"user","content":null}]}`,
		"首条 user content 为数字":    `{"messages":[{"role":"system","content":"s"},{"role":"user","content":42}]}`,
		"首条不是 system":            `{"messages":[{"role":"assistant","content":"s"},{"role":"user","content":"u"}]}`,
	}
	for name, in := range cases {
		out, ok := MoveSystemToUser([]byte(in), "N")
		if ok {
			t.Errorf("%s: 不该应用", name)
		}
		if string(out) != in {
			t.Errorf("%s: body 被改动", name)
		}
	}
}

// 中性提示词为空时不动：宁可走原有降级，也不要搬完留下一段空 system。
func TestMoveSystemToUserNeedsNeutral(t *testing.T) {
	in := `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`
	if _, ok := MoveSystemToUser([]byte(in), ""); ok {
		t.Error("neutral 为空时不该应用")
	}
}

// 数组 content（Codex / 多模态客户端）也必须能完成 system→user 搬运。
//
// 现场：旧实现对 user content 做 `.(string)` 断言，Codex 那套
// `[{type:"text"},{type:"image_url"}]` 一律失败 → 11-128 的请求级抢救对这些请求
// 从来不生效，只能把 400 原样透给客户端。
//
// 变异判据：把 `case []any:` 分支删掉（或改回 default 放弃），本用例红。
func TestMoveSystemToUserSupportsContentParts(t *testing.T) {
	body := []byte(`{"model":"m","messages":[` +
		`{"role":"system","content":"PERSONA-A"},` +
		`{"role":"user","content":[` +
		`{"type":"text","text":"hello"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},` +
		`{"role":"assistant","content":"hi"}]}`)
	out, ok := MoveSystemToUser(body, "NEUTRAL")
	if !ok {
		t.Fatal("数组 content 也应能完成 system→user 搬运")
	}
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &req); err != nil {
		t.Fatalf("输出不是合法 JSON: %v", err)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("system 应原地换成中性提示词，消息条数不变，got %d 条", len(req.Messages))
	}
	if req.Messages[0].Role != "system" || req.Messages[0].Content != "NEUTRAL" {
		t.Fatalf("首条应换成中性提示词，got %+v", req.Messages[0])
	}
	parts, ok := req.Messages[1].Content.([]any)
	if !ok {
		t.Fatalf("user content 应保持数组形态，got %T", req.Messages[1].Content)
	}
	if len(parts) != 3 {
		t.Fatalf("应插入 1 个 text part（原 2 个 part 保留），got %d", len(parts))
	}
	first, _ := parts[0].(map[string]any)
	if first["type"] != "text" || first["text"] != "PERSONA-A" {
		t.Fatalf("第一个 part 应是携带 system 原文的 text part，got %+v", parts[0])
	}
	second, _ := parts[1].(map[string]any)
	if second["type"] != "text" || second["text"] != "hello" {
		t.Fatalf("原有 text part 应逐字保留，got %+v", parts[1])
	}
	third, _ := parts[2].(map[string]any)
	img, _ := third["image_url"].(map[string]any)
	if third["type"] != "image_url" || img["url"] != "data:image/png;base64,AAAA" {
		t.Fatalf("图片 part 应逐字保留，got %+v", parts[2])
	}
	// 后续消息不受影响。
	if req.Messages[2].Role != "assistant" || req.Messages[2].Content != "hi" {
		t.Fatalf("后续消息应原样保留，got %+v", req.Messages[2])
	}
}
