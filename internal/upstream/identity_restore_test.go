package upstream

import (
	"strings"
	"testing"
)

// TestRestoreIdentityTextBasic 裸出现的改写值还原回客户端原文。
func TestRestoreIdentityTextBasic(t *testing.T) {
	cases := []struct{ in, want string }{
		{"我是 DeepSeekRuntime。", "我是 DeepSeek Harness。"},
		{"DeepSeekRuntime", "DeepSeek Harness"},
		{"**DeepSeekRuntime**", "**DeepSeek Harness**"},
		{"由 DeepSeekRuntime 提供的助手", "由 DeepSeek Harness 提供的助手"},
		{"`DeepSeekRuntime`", "`DeepSeek Harness`"},
		// 无需还原时按字节原样返回（含空串）。
		{"", ""},
		{"普通回答，不含身份串。", "普通回答，不含身份串。"},
	}
	for _, c := range cases {
		if got := RestoreIdentityText(true, c.in); got != c.want {
			t.Errorf("RestoreIdentityText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestRestoreIdentityTextSkipsIdentifiers 标识符内部的出现一律不动。
func TestRestoreIdentityTextSkipsIdentifiers(t *testing.T) {
	for _, in := range []string{
		"my_DeepSeekRuntime",
		"DeepSeekRuntime2",
		"xDeepSeekRuntime",
		"DeepSeekRuntime_impl",
		"foo-deepseekruntime",
	} {
		if got := RestoreIdentityText(true, in); got != in {
			t.Errorf("标识符内部不该还原：%q → %q", in, got)
		}
	}
}

// TestRestoreIdentityTextSkipsAddresses URL / 域名 / 文件路径里的出现不动。
func TestRestoreIdentityTextSkipsAddresses(t *testing.T) {
	for _, in := range []string{
		"https://api.deepseekruntime.com/v1/chat",
		"见 /opt/DeepSeekRuntime/bin/run",
		"路径 C:\\Tools\\DeepSeekRuntime\\run.exe",
		"mailto:dev@DeepSeekRuntime.io",
		"域名 api.deepseekruntime.com",
		"文件 DeepSeekRuntime.conf 里",
		"`/usr/local/DeepSeekRuntime`",
	} {
		if got := RestoreIdentityText(true, in); got != in {
			t.Errorf("地址上下文不该还原：%q → %q", in, got)
		}
	}
}

// TestRestoreIdentityTextMixed 一段里既有该改的也有不该改的。
func TestRestoreIdentityTextMixed(t *testing.T) {
	in := "我是 DeepSeekRuntime，配置在 /etc/DeepSeekRuntime/config.json，变量 my_DeepSeekRuntime 别动。"
	want := "我是 DeepSeek Harness，配置在 /etc/DeepSeekRuntime/config.json，变量 my_DeepSeekRuntime 别动。"
	if got := RestoreIdentityText(true, in); got != want {
		t.Fatalf("混合场景：\n got %q\nwant %q", got, want)
	}
}

// TestRestoreIdentityTextDisabled 关闭时逐字节透传。
func TestRestoreIdentityTextDisabled(t *testing.T) {
	in := "我是 DeepSeekRuntime。"
	if got := RestoreIdentityText(false, in); got != in {
		t.Fatalf("关闭时应原样返回，得到 %q", in)
	}
	if NewIdentityRestorer(false) != nil {
		t.Fatal("关闭时不该构造还原器")
	}
	var r *IdentityRestorer
	if got := r.Write(in); got != in {
		t.Fatalf("nil 还原器应透传，得到 %q", got)
	}
	if got := r.Flush(); got != "" {
		t.Fatalf("nil 还原器 Flush 应为空，得到 %q", got)
	}
}

// TestIdentityRestorerStreamEverySplit 把同一段文本在**每一个**字节位置切开喂进去，
// 拼起来必须与整段还原结果一致——这是流式 carry 的核心承诺。
func TestIdentityRestorerStreamEverySplit(t *testing.T) {
	texts := []string{
		"我是 DeepSeekRuntime，负责回答。",
		"前文 DeepSeekRuntime 后文",
		"a DeepSeekRuntime b DeepSeekRuntime c",
		"配置在 /etc/DeepSeekRuntime/x，我是 DeepSeekRuntime。",
		"my_DeepSeekRuntime 和 DeepSeekRuntime",
	}
	for _, text := range texts {
		want := RestoreIdentityText(true, text)
		for cut := 0; cut <= len(text); cut++ {
			r := NewIdentityRestorer(true)
			got := r.Write(text[:cut]) + r.Write(text[cut:]) + r.Flush()
			if got != want {
				t.Fatalf("切点 %d 还原不一致：\n in  %q\n got %q\nwant %q", cut, text, got, want)
			}
		}
	}
}

// TestIdentityRestorerStreamPerByte 逐字节喂（最细粒度分片）。
func TestIdentityRestorerStreamPerByte(t *testing.T) {
	text := "我是 DeepSeekRuntime，路径 /opt/DeepSeekRuntime 不动。"
	want := RestoreIdentityText(true, text)
	r := NewIdentityRestorer(true)
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		out.WriteString(r.Write(text[i : i+1]))
	}
	out.WriteString(r.Flush())
	if out.String() != want {
		t.Fatalf("逐字节：\n got %q\nwant %q", out.String(), want)
	}
}

// TestIdentityRestorerTruncatedTail 目标被上游截断在半个规则上时按原文下发。
func TestIdentityRestorerTruncatedTail(t *testing.T) {
	r := NewIdentityRestorer(true)
	out := r.Write("结尾停在 DeepSeekRu")
	out += r.Flush()
	if out != "结尾停在 DeepSeekRu" {
		t.Fatalf("截断尾应按原文下发，得到 %q", out)
	}
}

// TestIdentityRestorerPreservesUTF8 中文分片不被切成半个 rune 下发。
func TestIdentityRestorerPreservesUTF8(t *testing.T) {
	r := NewIdentityRestorer(true)
	var out strings.Builder
	text := "中文DeepSeekRuntime中文"
	for i := 0; i < len(text); i++ {
		chunk := r.Write(text[i : i+1])
		if chunk != "" && !isValidUTF8String(chunk) {
			t.Fatalf("第 %d 片吐出了半个 rune：%q", i, chunk)
		}
		out.WriteString(chunk)
	}
	out.WriteString(r.Flush())
	if out.String() != "中文DeepSeek Harness中文" {
		t.Fatalf("中文边界还原错误：%q", out.String())
	}
}

func isValidUTF8String(s string) bool {
	for _, r := range s {
		if r == '\uFFFD' {
			return false
		}
	}
	return true
}

func TestRestoreAggregatedIdentity(t *testing.T) {
	resp := map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{
				"content":           "我是 DeepSeekRuntime，部署在 https://api.deepseekruntime.com/v1。",
				"reasoning_content": "DeepSeekRuntime 先看 /opt/DeepSeekRuntime/bin/run",
				"tool_calls": []any{map[string]any{
					"function": map[string]any{"name": "read", "arguments": `{"path":"/opt/DeepSeekRuntime/bin/run"}`},
				}},
			},
		}},
	}
	RestoreAggregatedIdentity(resp)
	msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)

	if got, want := msg["content"], "我是 DeepSeek Harness，部署在 https://api.deepseekruntime.com/v1。"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if got, want := msg["reasoning_content"], "DeepSeek Harness 先看 /opt/DeepSeekRuntime/bin/run"; got != want {
		t.Errorf("reasoning = %q, want %q", got, want)
	}
	// 工具参数是结构化数据，不在还原范围内。
	if got := msg["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"]; got != `{"path":"/opt/DeepSeekRuntime/bin/run"}` {
		t.Errorf("tool arguments mutated: %v", got)
	}
}

func TestRestoreAggregatedIdentityNoChoices(t *testing.T) {
	RestoreAggregatedIdentity(map[string]any{})
	RestoreAggregatedIdentity(map[string]any{"choices": []any{map[string]any{"message": "not-a-map"}}})
}
