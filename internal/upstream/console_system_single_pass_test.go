// console_system_single_pass_test.go global 兜底 system 注入并入 prepareBodyOpt 已持有的
// 那个 map 之后，必须与旧实现（prepareBody 之后再整树 Unmarshal + Marshal 一遍
// ensureConsoleSystem）**逐字节等价**。
//
// 钉三件事：注入位置（messages[0]）、注入条件（首条非 system 才注入）、注入内容
// （consoleSystemFallback）；以及非 global 路径一个字节都不动。
package upstream

import (
	"bytes"
	"encoding/json"
	"testing"
)

// 一条能压到绝大多数 body 改写分支的请求：多轮、tool_calls、tool 结果、reasoning 痕迹、
// HTML 敏感字符（json.Marshal 会转义）、非 ASCII、数字精度。
const consoleBody = `{
  "model": "deepseek-v4.1-flash",
  "max_completion_tokens": 64000,
  "tool_choice": {"type": "function", "function": {"name": "get_weather"}},
  "tools": [{"type": "function", "function": {"name": "get_weather", "description": "a<b>c&d", "parameters": {"type": "object", "properties": {"city": {"type": "string", "pattern": "\\_x"}}, "required": ["city"]}}}],
  "stop": "END",
  "messages": [
    {"role": "user", "content": "北京今天怎么样？"},
    {"role": "assistant", "content": null, "reasoning_content": "想一下", "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "get_weather", "arguments": "{\"city\":\"北京\"}"}}]},
    {"role": "tool", "tool_call_id": "call_1", "content": "晴 1e+06"},
    {"role": "assistant", "content": [{"type": "reasoning_text", "text": "hidden"}, {"type": "text", "text": "晴天"}]},
    {"role": "user", "content": "再说一句"}
  ]
}`

func prepareForConsoleTest(t *testing.T, src []byte, console bool) []byte {
	t.Helper()
	out, _, _ := prepareBodyOptConsole(src, true, false, nil, nil, nil, "global", nil, "u-1", "conv-1", true, 0, "turn-1", "trace-1", "", console, nil)
	return out
}

// TestPrepareBodyConsoleMatchesLegacyTwoPass 新单趟路径与旧「两趟」逐字节一致。
func TestPrepareBodyConsoleMatchesLegacyTwoPass(t *testing.T) {
	src := []byte(consoleBody)

	legacyPrepared, _, _ := prepareBodyOpt(src, true, false, nil, nil, nil, "global", nil, "u-1", "conv-1", true, 0, "turn-1", "trace-1", "")
	legacy := ensureConsoleSystem(legacyPrepared)

	got := prepareForConsoleTest(t, src, true)

	if !bytes.Equal(legacy, got) {
		t.Fatalf("单趟注入与旧两趟结果不一致\nlegacy=%s\n  got=%s", legacy, got)
	}
}

// TestPrepareBodyConsoleParsesOnce 本次修复的核心收益：global 请求整树**只解析一次**。
// 旧实现在 prepareBody 之后又 Unmarshal + Marshal 一遍（=2 次整树往返）。
func TestPrepareBodyConsoleParsesOnce(t *testing.T) {
	ResetPrepareBodyParseCount()
	_ = prepareForConsoleTest(t, []byte(consoleBody), true)
	if n := PrepareBodyParseCount(); n != 1 {
		t.Fatalf("global 请求整树解析 %d 次 want 1（旧实现 = prepareBody 1 次 + ensureConsoleSystem 1 次）", n)
	}
}

// TestPrepareBodyConsoleInjectsAtSamePosition 内容与位置钉死。
func TestPrepareBodyConsoleInjectsAtSamePosition(t *testing.T) {
	got := prepareForConsoleTest(t, []byte(consoleBody), true)

	var o struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(got, &o); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(o.Messages) == 0 {
		t.Fatal("messages 为空")
	}
	first := o.Messages[0]
	if role, _ := first["role"].(string); role != "system" {
		t.Fatalf("首条 role=%q want system", role)
	}
	if content, _ := first["content"].(string); content != consoleSystemFallback {
		t.Fatalf("首条 content=%q want %q", content, consoleSystemFallback)
	}
	// 原来的首条 user 消息紧跟其后，顺序没被挤掉。
	if role, _ := o.Messages[1]["role"].(string); role != "user" {
		t.Fatalf("注入后第二条 role=%q want user（原首条应顺延）", role)
	}
}

// TestPrepareBodyConsoleSkipsWhenFirstIsSystem 首条已是 system：注入条件不变，不重复注入。
func TestPrepareBodyConsoleSkipsWhenFirstIsSystem(t *testing.T) {
	src := []byte(`{"model":"m","messages":[{"role":"system","content":"You are Buddy."},{"role":"user","content":"hi"}]}`)
	got := prepareForConsoleTest(t, src, true)

	legacyPrepared, _, _ := prepareBodyOpt(src, true, false, nil, nil, nil, "global", nil, "u-1", "conv-1", true, 0, "turn-1", "trace-1", "")
	legacy := ensureConsoleSystem(legacyPrepared)

	if !bytes.Equal(legacy, got) {
		t.Fatalf("首条已是 system 时两路径应一致\nlegacy=%s\n  got=%s", legacy, got)
	}
	var o struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(got, &o); err != nil {
		t.Fatal(err)
	}
	if len(o.Messages) != 2 {
		t.Fatalf("messages 数 = %d want 2（不该重复注入）", len(o.Messages))
	}
	if c, _ := o.Messages[0]["content"].(string); c != "You are Buddy." {
		t.Fatalf("原 system 被改写：%q", c)
	}
}

// TestPrepareBodyConsoleOffIsByteIdenticalToPrepareBodyOpt 非 global 请求（console=false）
// 与原 prepareBodyOpt 一个字节都不差。
func TestPrepareBodyConsoleOffIsByteIdenticalToPrepareBodyOpt(t *testing.T) {
	src := []byte(consoleBody)
	want, _, _ := prepareBodyOpt(src, true, false, nil, nil, nil, "global", nil, "u-1", "conv-1", true, 0, "turn-1", "trace-1", "")
	got := prepareForConsoleTest(t, src, false)
	if !bytes.Equal(want, got) {
		t.Fatalf("console=false 必须与 prepareBodyOpt 完全一致\nwant=%s\n got=%s", want, got)
	}
	if bytes.Contains(got, []byte(consoleSystemFallback)) {
		t.Fatal("非 global 请求不该被注入兜底 system")
	}
}

// TestPrepareBodyConsolePassthroughOnBadBody 坏 body / 空 body：两条路径都原样返回，不二次错误化。
func TestPrepareBodyConsolePassthroughOnBadBody(t *testing.T) {
	for _, src := range [][]byte{nil, {}, []byte("{not json")} {
		got := prepareForConsoleTest(t, src, true)
		if !bytes.Equal(got, src) {
			t.Fatalf("坏 body 应原样返回：src=%q got=%q", src, got)
		}
	}
}

// TestClientPrepareBodyConsoleWiring Client 层的接线：console=true 注入、false 不注入。
func TestClientPrepareBodyConsoleWiring(t *testing.T) {
	c := &Client{}
	src := []byte(consoleBody)

	on, _, _ := c.prepareBodyConsole(src, "global", "u-1", "conv-1", "turn-1", "trace-1", true)
	if !bytes.Contains(on, []byte(consoleSystemFallback)) {
		t.Fatal("console=true 应注入兜底 system")
	}
	off, _, _ := c.prepareBodyConsole(src, "cn", "u-1", "conv-1", "turn-1", "trace-1", false)
	if bytes.Contains(off, []byte(consoleSystemFallback)) {
		t.Fatal("console=false 不该注入")
	}
	// 旧入口（prepareBody）必须等价于 console=false：既有调用方零回归。
	plain, _, _ := c.prepareBody(src, "cn", "u-1", "conv-1", "turn-1", "trace-1")
	if !bytes.Equal(plain, off) {
		t.Fatalf("prepareBody 与 prepareBodyConsole(...,false) 应逐字节一致\nplain=%s\n  off=%s", plain, off)
	}
}
