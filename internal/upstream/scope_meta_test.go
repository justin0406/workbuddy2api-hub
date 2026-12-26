// scope_meta_test.go 会话/链路头族按账号隔离（ChatMeta.ForAccount）与
// extra_vars.contextWindowId 按账号派生的回归。

package upstream

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

var scopedUUIDv7Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func TestChatMetaForAccountIsolatesIDs(t *testing.T) {
	base := ChatMeta{
		Model:                 "cn:glm-5.2",
		ConversationID:        "conv-client-1",
		CacheKeyID:            "bind-1",
		ConversationRequestID: "0123456789abcdef0123456789abcdef",
		RootRequestID:         "fedcba9876543210fedcba9876543210",
		TraceID:               "00112233445566778899aabbccddeeff",
		AgentType:             "auxiliary",
	}
	a1 := base.ForAccount("uid-1")
	a1again := base.ForAccount("uid-1")
	a2 := base.ForAccount("uid-2")

	if a1 != a1again {
		t.Fatalf("同账号两次派生不稳定: %+v vs %+v", a1, a1again)
	}
	for _, f := range []struct{ name, v1, v2, orig string }{
		{"ConversationID", a1.ConversationID, a2.ConversationID, base.ConversationID},
		{"ConversationRequestID", a1.ConversationRequestID, a2.ConversationRequestID, base.ConversationRequestID},
		{"RootRequestID", a1.RootRequestID, a2.RootRequestID, base.RootRequestID},
		{"TraceID", a1.TraceID, a2.TraceID, base.TraceID},
	} {
		if f.v1 == f.v2 {
			t.Fatalf("%s 跨账号复用同一值: %s", f.name, f.v1)
		}
		if f.v1 == f.orig || f.v2 == f.orig {
			t.Fatalf("%s 不应原样透传客户端值: %s / %s (orig=%s)", f.name, f.v1, f.v2, f.orig)
		}
	}
	for _, v := range []string{a1.ConversationID, a2.ConversationID} {
		if !scopedUUIDv7Re.MatchString(v) {
			t.Fatalf("X-Conversation-ID 应为带连字符 UUIDv7，实际 %q", v)
		}
	}
	for _, v := range []string{a1.ConversationRequestID, a2.ConversationRequestID, a1.RootRequestID, a2.RootRequestID, a1.TraceID, a2.TraceID} {
		if !isHex32(v) {
			t.Fatalf("期望 32 位 hex，实际 %q", v)
		}
	}
	// 非会话字段原样保留；原 meta 不被改写。
	if a1.Model != base.Model || a1.CacheKeyID != base.CacheKeyID || a1.AgentType != base.AgentType {
		t.Fatalf("非会话字段被改动: %+v", a1)
	}
	if base.ConversationID != "conv-client-1" || base.TraceID != "00112233445566778899aabbccddeeff" {
		t.Fatalf("ForAccount 不应改写原 meta: %+v", base)
	}
	// 空值 / 空 uid 原样返回（不伪造）。
	if got := (ChatMeta{}).ForAccount("uid-1"); got != (ChatMeta{}) {
		t.Fatalf("空 meta 不应派生: %+v", got)
	}
	if got := base.ForAccount(""); got != base {
		t.Fatalf("空 uid 应原样返回: %+v", got)
	}
}

func TestChatHeadersIsolateConversationIDsAcrossAccounts(t *testing.T) {
	c := &Client{}
	base := ChatMeta{ConversationID: "conv-A", ConversationRequestID: "turn-A", RootRequestID: "root-A", TraceID: "trace-A"}
	u1 := &auth.Auth{UID: "uid-1", AccessToken: "at-1"}
	u2 := &auth.Auth{UID: "uid-2", AccessToken: "at-2"}

	h := func(a *auth.Auth) http.Header {
		req, _ := http.NewRequest(http.MethodPost, "https://copilot.tencent.com/v2/chat/completions", nil)
		c.ChatHeaders(req, a, "", base.ForAccount(a.UID))
		return req.Header
	}
	h1, h1again, h2 := h(u1), h(u1), h(u2)
	for _, k := range []string{"X-Conversation-ID", "X-Conversation-Request-ID", "X-Root-Request-ID", "X-Trace-ID", "X-B3-TraceId"} {
		if h1.Get(k) == "" {
			t.Fatalf("%s 未注入", k)
		}
		if h1.Get(k) == h2.Get(k) {
			t.Fatalf("%s 跨账号相同: %s", k, h1.Get(k))
		}
		if h1.Get(k) != h1again.Get(k) {
			t.Fatalf("%s 同账号不稳定: %q vs %q", k, h1.Get(k), h1again.Get(k))
		}
	}
	// baggage 的会话/轮次成员应跟随该账号的隔离值。
	b1, b2 := h1.Get("baggage"), h2.Get("baggage")
	if !strings.Contains(b1, "codebuddy.session_id="+h1.Get("X-Conversation-ID")) {
		t.Fatalf("baggage 未跟随隔离后的会话 ID: %s", b1)
	}
	if !strings.Contains(b2, "codebuddy.conversation_request_id="+h2.Get("X-Conversation-Request-ID")) {
		t.Fatalf("baggage 未跟随隔离后的轮次 ID: %s", b2)
	}
	// 同一份未隔离的原始 meta 两次 ChatHeaders 仍原样透传（低层函数语义不变，
	// 隔离由调用方经 ForAccount 施加）。
	raw1, raw2 := func() http.Header {
		req, _ := http.NewRequest(http.MethodPost, "https://copilot.tencent.com/v2/chat/completions", nil)
		c.ChatHeaders(req, u1, "", base)
		return req.Header
	}(), func() http.Header {
		req, _ := http.NewRequest(http.MethodPost, "https://copilot.tencent.com/v2/chat/completions", nil)
		c.ChatHeaders(req, u2, "", base)
		return req.Header
	}()
	if raw1.Get("X-Conversation-ID") != "conv-A" || raw2.Get("X-Conversation-ID") != "conv-A" {
		t.Fatalf("未调用 ForAccount 时 ChatHeaders 应保持原值透传：%q / %q", raw1.Get("X-Conversation-ID"), raw2.Get("X-Conversation-ID"))
	}
}

// extra_vars.harnessMetadata.contextWindowId 按 (账号, 会话键) 派生：同账号稳定、
// 换号不同、形态份 UUIDv7。
func TestContextWindowIDIsolatedPerAccount(t *testing.T) {
	window := func(uid, conv string) string {
		out, _, _ := prepareBodyOpt([]byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
			false, true, nil, nil, nil, "cn", nil, uid, conv, false, 0, "", "", "2.185.0")
		var obj map[string]any
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		ev, _ := obj["extra_vars"].(map[string]any)
		hm, _ := ev["harnessMetadata"].(string)
		var m map[string]any
		if err := json.Unmarshal([]byte(hm), &m); err != nil {
			t.Fatalf("harnessMetadata: %v", err)
		}
		id, _ := m["contextWindowId"].(string)
		return id
	}
	w1 := window("uid-1", "sess-A")
	w1again := window("uid-1", "sess-A")
	w2 := window("uid-2", "sess-A")
	wOther := window("uid-1", "sess-B")
	if w1 != w1again {
		t.Fatalf("同账号同会话不稳定: %q vs %q", w1, w1again)
	}
	if w1 == w2 {
		t.Fatalf("跨账号复用了同一 contextWindowId: %s", w1)
	}
	if w1 == wOther {
		t.Fatalf("跨会话复用了同一 contextWindowId: %s", w1)
	}
	for _, v := range []string{w1, w2} {
		if !scopedUUIDv7Re.MatchString(v) {
			t.Fatalf("contextWindowId 应为 UUIDv7 形态，实际 %q", v)
		}
	}
}
