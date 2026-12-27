package upstream

import (
	"encoding/json"
	"testing"
)

// WB-04 typed 直通与旧 map 路径（normalizeFrame + json.Marshal）逐字节一致。
func TestTypedFastPathByteIdenticalToMapPath(t *testing.T) {
	payloads := []string{
		`{"id":"x1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`{"id":"x1","choices":[{"index":0,"delta":{"content":"","reasoning_content":"","refusal":"","tool_calls":[]},"finish_reason":""}]}`,
		`{"id":"x1","choices":[{"index":0,"delta":{"content":"hello\n\"世界\" <tag>"},"finish_reason":null}]}`,
		`{"id":"x1","choices":[{"index":0,"delta":{"reasoning_content":"想一想"}}]}`,
		`{"id":"x1","choices":[{"index":0,"delta":{}}]}`,
		`{"id":"x1","choices":[]}`,
		`{"id":"x1","choices":[null]}`,
		`{"id":"x1","choices":[{"index":0,"delta":{"content":"a"}},null,{"index":1,"delta":{"content":"b"}}]}`,
		`{"object":"chat.completion.chunk","created":2,"model":"m","system_fingerprint":"fp","service_tier":"default","choices":[{"index":0,"delta":{"content":"x"}}],"usage":null}`,
		`{"id":"x1","choices":[{"index":null,"delta":{"content":"x"},"finish_reason":null}]}`,
	}
	for _, p := range payloads {
		var obj map[string]any
		if err := json.Unmarshal([]byte(p), &obj); err != nil {
			t.Fatalf("bad fixture %s: %v", p, err)
		}
		want, err := json.Marshal(normalizeFrame(obj))
		if err != nil {
			t.Fatal(err)
		}
		tf, ok := decodeStreamFrameT(p)
		if !ok || !tf.fastEligible() {
			t.Fatalf("expected typed fast path eligible: %s", p)
		}
		idRaw := tf.ID
		if idStr := rawJSONString(tf.ID); idStr == "" {
			idRaw = nil
		}
		got, err := tf.marshalNormalized(idRaw, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("typed output differs\ngot  %s\nwant %s\nsrc  %s", got, want, p)
		}
	}
}

// 复杂帧必须回落 map 路径，保证 tool_calls/usage/终态/error 的既有行为不变。
func TestTypedFastPathRejectsComplexFrames(t *testing.T) {
	cases := []string{
		`{"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1"}]}}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{"function_call":{"name":"f"}}}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{}}],"usage":{"total_tokens":3}}`,
		`{"error":{"message":"boom"}}`,
		`{"code":11140,"msg":"blocked"}`,
		`{"id":"x"}`,
	}
	for _, p := range cases {
		if tf, ok := decodeStreamFrameT(p); ok && tf.fastEligible() {
			t.Errorf("complex frame should not take typed path: %s", p)
		}
	}
}
