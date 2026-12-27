package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// WB-05：/v1/responses 与 /v1/messages 转换完原 body 即归还其在途预算，避免
// 「原始 body + 转换后 chat body」双计；额度只够 chat body 时仍应 200。
func TestProtocolEntryReleasesOriginalBodyBudget(t *testing.T) {
	long := strings.Repeat("x", 1200)
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})

	respBody := `{"model":"glm-5.2","input":"` + long + `","stream":false}`
	respChat, _, _, err := responsesToChat([]byte(respBody))
	if err != nil {
		t.Fatal(err)
	}
	limit := int64(len(respChat) + 16)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxInflightBodyBytes: limit})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(respBody)))
	if rec.Code != 200 {
		t.Fatalf("/v1/responses 双计预算导致误拒: code=%d body=%s (limit=%d chatLen=%d)", rec.Code, rec.Body.String(), limit, len(respChat))
	}
	if got := h.inflightBody.Load(); got != 0 {
		t.Fatalf("/v1/responses 结束后在途 body 预算未归零: %d", got)
	}

	msgBody := `{"model":"glm-5.2","max_tokens":16,"messages":[{"role":"user","content":"` + long + `"}]}`
	msgChat, _, err := messagesToChat([]byte(msgBody))
	if err != nil {
		t.Fatal(err)
	}
	limit2 := int64(len(msgChat) + 16)
	h2 := NewHandler(Config{Pool: p, Upstream: up, MaxInflightBodyBytes: limit2})
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(msgBody)))
	if rec2.Code != 200 {
		t.Fatalf("/v1/messages 双计预算导致误拒: code=%d body=%s (limit=%d chatLen=%d)", rec2.Code, rec2.Body.String(), limit2, len(msgChat))
	}
	if got := h2.inflightBody.Load(); got != 0 {
		t.Fatalf("/v1/messages 结束后在途 body 预算未归零: %d", got)
	}
}
