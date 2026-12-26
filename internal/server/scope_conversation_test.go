package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// hdrFold 按大小写不敏感读头（本仓出站头用官方拼写直接写 map，Go 的 Get 可能对不上）。
func hdrFold(h http.Header, name string) string {
	for k, vs := range h {
		if strings.EqualFold(k, name) && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

// 会话/链路头族按账号隔离（scope_meta.go 的 Handler 端接线）：同一请求换号重试时，
// 两个账号各自拿到自己独立的 X-Conversation-ID / X-Conversation-Request-ID /
// X-Root-Request-ID / X-Trace-ID / baggage，且都不是客户端原值；同账号内保持稳定。
func TestChatConversationHeadersIsolatedPerAccountOnRotate(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]http.Header{}
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			seen[r.Header.Get("Authorization")] = append(seen[r.Header.Get("Authorization")], r.Header.Clone())
			mu.Unlock()
			if r.Header.Get("Authorization") == "Bearer at-bad" {
				return &http.Response{StatusCode: 402, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"code":1,"msg":"余额不足"}`))}, nil
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(sseOK))}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetCredits("bad", 2000, 0)
	p.SetCredits("good", 1000, 0)
	h := NewHandler(Config{Pool: p, Upstream: up, SoftCooldown: time.Minute})

	const clientConv = "conv-client-1"
	const clientTurn = "turn-client-1"
	const clientTrace = "0123456789abcdef0123456789abcdef"
	body := `{"model":"glm-5.2","conversation_id":"` + clientConv + `","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Conversation-Request-ID", clientTurn)
	req.Header.Set("X-Trace-ID", clientTrace)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}

	mu.Lock()
	badH := seen["Bearer at-bad"]
	goodH := seen["Bearer at-good"]
	mu.Unlock()
	if len(badH) != 1 || len(goodH) != 1 {
		t.Fatalf("每个账号应各被调用一次: bad=%d good=%d", len(badH), len(goodH))
	}
	for _, k := range []string{"X-Conversation-ID", "X-Conversation-Request-ID", "X-Root-Request-ID", "X-Trace-ID", "X-B3-TraceId"} {
		v1, v2 := hdrFold(badH[0], k), hdrFold(goodH[0], k)
		if v1 == "" || v2 == "" {
			t.Fatalf("%s 未注入: bad=%q good=%q", k, v1, v2)
		}
		if v1 == v2 {
			t.Fatalf("%s 跨账号复用同一值: %s", k, v1)
		}
	}
	for _, orig := range []string{clientConv, clientTurn, clientTrace} {
		if hdrFold(badH[0], "X-Conversation-ID") == orig || hdrFold(goodH[0], "X-Conversation-ID") == orig ||
			hdrFold(badH[0], "X-Conversation-Request-ID") == orig || hdrFold(goodH[0], "X-Conversation-Request-ID") == orig ||
			hdrFold(badH[0], "X-Trace-ID") == orig || hdrFold(goodH[0], "X-Trace-ID") == orig {
			t.Fatalf("客户端原值 %q 被原样透传给上游（跨账号可关联）", orig)
		}
	}
	for name, hd := range map[string]http.Header{"bad": badH[0], "good": goodH[0]} {
		if b := hdrFold(hd, "baggage"); !strings.Contains(b, "codebuddy.session_id="+hdrFold(hd, "X-Conversation-ID")) {
			t.Fatalf("%s 的 baggage 未跟随隔离后的会话 ID: %s", name, b)
		}
		if b := hdrFold(hd, "baggage"); !strings.Contains(b, "codebuddy.conversation_request_id="+hdrFold(hd, "X-Conversation-Request-ID")) {
			t.Fatalf("%s 的 baggage 未跟随隔离后的轮次 ID: %s", name, b)
		}
	}

	// 同账号第二次请求（同一客户端会话/同一 body）→ 同一组隔离 ID（稳定）。
	req2 := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("X-Conversation-Request-ID", clientTurn)
	req2.Header.Set("X-Trace-ID", clientTrace)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("second code=%d body=%s", rec2.Code, rec2.Body)
	}
	mu.Lock()
	goodAfter := seen["Bearer at-good"]
	mu.Unlock()
	if len(goodAfter) != 2 {
		t.Fatalf("good 应有两次调用，实际 %d", len(goodAfter))
	}
	for _, k := range []string{"X-Conversation-ID", "X-Conversation-Request-ID", "X-Root-Request-ID", "X-Trace-ID"} {
		if hdrFold(goodAfter[0], k) != hdrFold(goodAfter[1], k) {
			t.Fatalf("%s 同账号同会话不稳定: %q vs %q", k, hdrFold(goodAfter[0], k), hdrFold(goodAfter[1], k))
		}
	}
}
