package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// BenchmarkChatPrep measures the full inbound handler path up to and including
// the outbound request preparation. The fake upstream returns a fixed SSE stream,
// so upstream network latency is excluded; the delta before/after reflects local
// JSON work only.
func BenchmarkChatPrep(b *testing.B) {
	for _, variant := range []string{"agent", "plain"} {
		for _, size := range []int{50 << 10, 300 << 10, 1 << 20} {
			body := benchChatBody(size, variant == "agent")
			up := &upstreamClientForBench{}
			p := testPoolWith(&auth.Auth{UID: "bench", AccessToken: "at", ExpiresAt: 9999999999})
			h := NewHandler(Config{
				Pool:       p,
				Upstream:   up.client(),
				PromptMode: "passthrough",
			})
			b.Run(fmt.Sprintf("%s/%dKB", variant, len(body)>>10), func(b *testing.B) {
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					rec := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
					h.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
					}
				}
			})
		}
	}
}

// upstreamClientForBench returns a client whose transport answers with sseOK.
type upstreamClientForBench struct{}

func (u *upstreamClientForBench) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseOK)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}

func benchChatBody(target int, withTools bool) []byte {
	obj := map[string]any{
		"model":           "cn:glm-5.2",
		"stream":          true,
		"conversation_id": "bench-conv",
		"messages": []any{
			map[string]any{"role": "system", "content": strings.Repeat("系统提示词占位。", 400)},
		},
	}
	if withTools {
		obj["tools"] = []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":       "read_file",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
			},
		}}
	}
	chunk := strings.Repeat("这是一段用于填充上下文的中文内容，模拟长对话。", 20)
	for {
		obj["messages"] = append(obj["messages"].([]any), map[string]any{"role": "user", "content": chunk})
		raw, err := json.Marshal(obj)
		if err != nil {
			panic(err)
		}
		if len(raw) >= target {
			return raw
		}
	}
}

// benchChatBodyNoConv 与 benchChatBody 同构但不带 conversation_id：OpenAI SDK/裸
// curl 的常见形态，会走 ExtractKey 派生与 TurnKey 整树解析（WB-02 的热路径）。
func benchChatBodyNoConv(target int) []byte {
	obj := map[string]any{
		"model":  "cn:glm-5.2",
		"stream": true,
		"messages": []any{
			map[string]any{"role": "system", "content": strings.Repeat("系统提示词占位。", 400)},
		},
	}
	chunk := strings.Repeat("这是一段用于填充上下文的中文内容，模拟长对话。", 20)
	for {
		obj["messages"] = append(obj["messages"].([]any), map[string]any{"role": "user", "content": chunk})
		raw, err := json.Marshal(obj)
		if err != nil {
			panic(err)
		}
		if len(raw) >= target {
			return raw
		}
	}
}

// BenchmarkChatPrepModes 300KB 请求整链路基准：passthrough（默认）与 custom/append
// （额外 prompt.Rewrite/Append 整树往返）——JSON 解析/改写类优化（WB-01/02/03）的
// 门禁基准。入站 body 不带 conversation_id，贴近真实 SDK 流量。
func BenchmarkChatPrepModes(b *testing.B) {
	body := benchChatBodyNoConv(300 << 10)
	for _, mode := range []string{"passthrough", "custom", "append"} {
		cfg := Config{
			Pool:       testPoolWith(&auth.Auth{UID: "bench", AccessToken: "at", ExpiresAt: 9999999999}),
			Upstream:   (&upstreamClientForBench{}).client(),
			PromptMode: mode,
		}
		if mode != "passthrough" {
			cfg.PromptText = "你是网关默认系统提示词。"
		}
		h := NewHandler(cfg)
		b.Run(mode, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}

// benchSSEStream 造 frames 条典型 content 增量帧 + stop/usage 帧 + [DONE]。
func benchSSEStream(frames int) string {
	var sb strings.Builder
	sb.Grow(frames*190 + 512)
	for i := 0; i < frames; i++ {
		fmt.Fprintf(&sb, "data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"片段-%d\"}}]}\n\n", i)
	}
	sb.WriteString("data: {\"id\":\"chatcmpl-bench\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2000,\"total_tokens\":2010}}\n\n")
	sb.WriteString("data: [DONE]\n\n")
	return sb.String()
}

// upstreamClientWithStream 每次 POST 都回同一条固定 SSE 流（排除网络与上游抖动）。
func upstreamClientWithStream(stream string) *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(stream)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}

// BenchmarkChatStream2000Frames 2000 帧流式全链路基准（continueReader → stats →
// StreamHint）：流式每帧解析/写路径优化（WB-04/09/19）的回归门禁。
func BenchmarkChatStream2000Frames(b *testing.B) {
	stream := benchSSEStream(2000)
	body := []byte(`{"model":"cn:glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	h := NewHandler(Config{
		Pool:       testPoolWith(&auth.Auth{UID: "bench", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream:   upstreamClientWithStream(stream),
		PromptMode: "passthrough",
	})
	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if i == 0 && !strings.Contains(rec.Body.String(), "data: [DONE]") {
			b.Fatalf("流尾缺 [DONE]")
		}
	}
}

// BenchmarkArchiveContext 约 300KB / 40 条消息的 archiveContext 基准（原先每丢一条
// 就整树 Marshal 的 O(n²) 防线）。输出必须始终在上限内且是合法 JSON。
func BenchmarkArchiveContext(b *testing.B) {
	msgs := make([]any, 0, 40)
	chunk := strings.Repeat("这是一段用于填充上下文的中文内容，模拟长对话。", 100)
	for i := 0; i < 40; i++ {
		msgs = append(msgs, map[string]any{
			"role":    "user",
			"content": fmt.Sprintf("msg-%02d:%s", i, chunk),
		})
	}
	raw, err := json.Marshal(map[string]any{
		"model":    "cn:glm-5.2",
		"system":   strings.Repeat("系统提示词占位。", 100),
		"messages": msgs,
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "read_file"}}},
	})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := archiveContext(raw)
		if len(out) == 0 || len(out) > contextMaxBytes {
			b.Fatalf("archiveContext 输出异常: len=%d", len(out))
		}
	}
}
