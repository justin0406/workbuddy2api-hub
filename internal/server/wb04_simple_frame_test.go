package server

import (
	"io"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// WB-04：简单正文帧走 typed 极简路径时，透传字节与状态（id/正文累计/工具标记）
// 必须与原 map 路径一致；工具/终态/usage 等复杂帧仍走原路径。
func TestContinueSimpleFrameTypedPath(t *testing.T) {
	body := []byte(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	stream := strings.Join([]string{
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"你\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"好\",\"tool_calls\":[]}}]}\n\n",
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"想\"}}]}\n\n",
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n",
		"data: [DONE]\n\n",
	}, "")
	r := newContinueReader(t.Context(), nil, &auth.Auth{UID: "u1", AccessToken: "at"},
		body, "1.1.1.1", upstream.ChatMeta{}, io.NopCloser(strings.NewReader(stream)))
	defer r.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	for _, want := range []string{
		`"content":"你"`, `"content":"好"`, `"reasoning_content":"想"`, `"finish_reason":"stop"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("输出缺少 %s: %s", want, s)
		}
	}
	if r.id != "c1" {
		t.Errorf("id=%q want c1", r.id)
	}
	if r.text.String() != "你好" {
		t.Errorf("text=%q want 你好", r.text.String())
	}
	if r.reason.String() != "想" {
		t.Errorf("reason=%q want 想", r.reason.String())
	}
}
