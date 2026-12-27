package upstream

import "testing"

// WB-14：SSE 规范允许 data: 后省略空格；统一 ParseSSELine 后 StreamHint 行为不变，
// 且非 data 行 / 多空格语义保持原样（只剥一个可选空格）。
func TestParseSSELine(t *testing.T) {
	cases := []struct {
		line, payload string
		ok            bool
	}{
		{"data: {\"a\":1}\n", `{"a":1}`, true},
		{"data:{\"a\":1}\r\n", `{"a":1}`, true},
		{"data:  x", " x", true},
		{"data:", "", true},
		{"event: x", "", false},
		{": keepalive", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		p, ok := ParseSSELine(c.line)
		if p != c.payload || ok != c.ok {
			t.Errorf("ParseSSELine(%q) = (%q,%v) want (%q,%v)", c.line, p, ok, c.payload, c.ok)
		}
	}
}

// 无空格 data 帧在 StreamHint 里照样被规范化透传并正确收尾（不会被当普通行吞掉）。
func TestStreamHintAcceptsNoSpaceDataFrames(t *testing.T) {
	raw := "data:{\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
		"data:{\"id\":\"x1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"total_tokens\":2}}\n\n" +
		"data:[DONE]\n\n"
	frames, done := streamFrames(t, raw)
	if done != 1 || len(frames) != 2 {
		t.Fatalf("done=%d frames=%d", done, len(frames))
	}
	d := frames[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if d["content"] != "hi" {
		t.Fatalf("content=%v", d["content"])
	}
}
