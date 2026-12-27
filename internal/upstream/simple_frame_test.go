package upstream

import "testing"

// WB-04 第 3+4 步：DecodeSimpleDeltaFrame 的资格边界——只有纯 content/reasoning
// 增量帧放行，其余一律回落 map 路径（语义不变）。
func TestDecodeSimpleDeltaFrameEligibility(t *testing.T) {
	okCases := []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"glm","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"reasoning_content":"think","content":"a"}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":null}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi","tool_calls":[]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`,
		`{"id":"c1","created":1753600000,"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":""}]}`,
	}
	for _, p := range okCases {
		v, ok := DecodeSimpleDeltaFrame(p)
		if !ok {
			t.Errorf("应放行: %s", p)
			continue
		}
		if v.ID != "c1" {
			t.Errorf("id=%q want c1: %s", v.ID, p)
		}
	}
	bad := []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi","tool_calls":[{"index":0}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi","function_call":{"name":"f"}}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi"},"message":{"role":"assistant","content":"x"}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}],"usage":{"prompt_tokens":1}}`,
		`{"id":"c1","error":{"message":"boom"},"choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		`{"id":"c1","error":null,"choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		`{"id":"c1","choices":[]}`,
		`{"id":"c1"}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":123}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"content":"a"}}{"x":1}`,
	}
	for _, p := range bad {
		if _, ok := DecodeSimpleDeltaFrame(p); ok {
			t.Errorf("不应放行: %s", p)
		}
	}
}
