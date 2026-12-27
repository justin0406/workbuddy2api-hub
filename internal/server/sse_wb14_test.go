package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

const sseNoSpace = "data:{\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"你好\"},\"finish_reason\":null}]}\n\n" +
	"data:{\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
	"data:[DONE]\n\n"

// WB-14 端到端：无空格的 data: 帧在 chat 流式与 /v1/responses 适配层都要正常生效
// （统计/续写/终态/协议转换不再因半修复口径丢帧）。
func TestNoSpaceDataFramesEndToEnd(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseNoSpace, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("chat code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"content":"你好"`) || !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("chat body 丢帧: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") && !strings.Contains(body, "data: [DONE]\n\n") {
		t.Fatalf("chat 缺 [DONE]: %s", body)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"glm-5.2","input":"hi","stream":true}`))
	h.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("responses code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	types := sseTypes(rec2.Body.String())
	if !containsStr(types, "response.output_text.delta") || types[len(types)-1] != "response.completed" {
		t.Fatalf("responses 无空格帧丢事件: types=%v body=%s", types, rec2.Body.String())
	}
}

var _ = upstream.ParseSSELine
