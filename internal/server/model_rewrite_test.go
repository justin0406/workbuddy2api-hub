// model_rewrite_test.go 钉住「顶层 model 改写收敛成解析一次、最后 marshal 一次」：
// 缓存的 obj 绝不能盖掉别人对 body 的修改（提示词注入 / 降级链），出站 body 必须
// 同时带上最新模型与提示词改写。
package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

type bodyCapturingUpstream struct {
	mu     sync.Mutex
	bodies []string
	reply  []struct {
		status int
		body   string
	}
}

func (m *bodyCapturingUpstream) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			m.mu.Lock()
			m.bodies = append(m.bodies, string(raw))
			idx := len(m.bodies) - 1
			if idx >= len(m.reply) {
				idx = len(m.reply) - 1
			}
			rep := m.reply[idx]
			m.mu.Unlock()
			ct := "application/json"
			if strings.HasPrefix(rep.body, "data: ") {
				ct = "text/event-stream"
			}
			return &http.Response{
				StatusCode: rep.status,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(rep.body)),
			}, nil
		})},
	}
}

func (m *bodyCapturingUpstream) seen() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.bodies))
	copy(out, m.bodies)
	return out
}

func modelOf(t *testing.T, raw string) string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("出站 body 不是合法 JSON: %v (%s)", err, raw)
	}
	s, _ := obj["model"].(string)
	return s
}

// 降级链改写 model + 提示词 append：第二次出站必须同时带降级模型与注入的 system。
// 回归点：若把改写收敛成「复用旧 obj 序列化」，提示词注入会被旧 obj 覆盖掉。
func TestModelFallbackKeepsPromptRewrite(t *testing.T) {
	up := &bodyCapturingUpstream{reply: []struct {
		status int
		body   string
	}{{429, rateLimit6004Body}, {200, okChatSSE}}}
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool:          p,
		Upstream:      up.client(),
		MaxRotate:     3,
		ModelFallback: func() map[string]string { return map[string]string{"model-a": "model-b"} },
		PromptMode:    "append",
		PromptText:    "GATEWAY-SYS",
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"model-a","messages":[{"role":"system","content":"client-sys"},{"role":"user","content":"hi"}]}`)))
	got := up.seen()
	if len(got) != 2 {
		t.Fatalf("应打两次上游（6004 → 降级），实际 %d 次: %v", len(got), got)
	}
	if m := modelOf(t, got[0]); m != "model-a" {
		t.Fatalf("第一次出站模型 = %q, want model-a", m)
	}
	if m := modelOf(t, got[1]); m != "model-b" {
		t.Fatalf("第二次出站模型 = %q, want model-b", m)
	}
	for i, b := range got {
		if !strings.Contains(b, "GATEWAY-SYS") {
			t.Fatalf("第 %d 次出站丢了提示词注入: %s", i+1, b)
		}
		if !strings.Contains(b, "client-sys") {
			t.Fatalf("第 %d 次出站丢了客户端原 system: %s", i+1, b)
		}
	}
}

// 缺 model 的请求兜底成 auto：出站 body 必须真的带上 auto，且提示词改写不丢。
func TestAutoModelFallbackKeepsPromptRewrite(t *testing.T) {
	up := &bodyCapturingUpstream{reply: []struct {
		status int
		body   string
	}{{200, okChatSSE}}}
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool:       p,
		Upstream:   up.client(),
		MaxRotate:  1,
		PromptMode: "append",
		PromptText: "GATEWAY-SYS",
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"messages":[{"role":"system","content":"client-sys"},{"role":"user","content":"hi"}]}`)))
	got := up.seen()
	if len(got) != 1 {
		t.Fatalf("应打一次上游，实际 %d 次", len(got))
	}
	if m := modelOf(t, got[0]); m != "auto" {
		t.Fatalf("出站模型 = %q, want auto", m)
	}
	if !strings.Contains(got[0], "GATEWAY-SYS") {
		t.Fatalf("出站丢了提示词注入: %s", got[0])
	}
}
