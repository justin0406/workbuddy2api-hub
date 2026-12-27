package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// newSplitUpstream 按请求路径分流 chat 与 refresh 响应（用于 12153 求证测试，互不串扰）。
func newSplitUpstream(chatStatus int, chatBody string, refreshStatus int, refreshBody string) *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status, body := chatStatus, chatBody
			if strings.Contains(r.URL.Path, "token/refresh") {
				status, body = refreshStatus, refreshBody
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}

func TestChatNonRevoke12153RefreshOKNotDisabled(t *testing.T) {
	up := newSplitUpstream(
		401, `{"code":12153,"msg":"Offline user session not found"}`,
		200, `{"code":0,"data":{"accessToken":"at2-fresh","refreshToken":"rt2-fresh","expiresIn":7200}}`,
	)
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	defer p.Close()
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("期望换号耗尽 503，实得 %d body=%s", rec.Code, rec.Body.String())
	}
	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("chat 12153 但 refresh 成功时不应禁用账号: %+v", st)
	}
}

func TestApplyErrorPolicy12153RefreshUnsureNeverOneStrikeDisables(t *testing.T) {
	up := newSplitUpstream(
		401, `{"code":12153,"msg":"Offline user session not found"}`,
		401, `{"code":12153,"msg":"Session doesn't have required client"}`,
	)
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	defer p.Close()
	h := NewHandler(Config{Pool: p, Upstream: up})
	body := `{"code":12153,"msg":"Offline user session not found"}`
	// 连续跨过多个合并窗口（手动重置内存合并门模拟跨窗口独立失败）：裸 12153 不累计禁用阈值。
	for i := 0; i < 5; i++ {
		h.sd12153 = gateway401Gate{}
		h.applyErrorPolicy("u1", upstream.ErrSessionDead, body, "glm-5.2", nil)
	}
	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("非吊销铁证的裸 12153 即使连续 5 次 refresh 拒绝也不应禁用: %+v", st)
	}
	if !st.RenewDead || !st.Cooling {
		t.Fatalf("应标记 renew_dead 观测并进入软冷却退避: %+v", st)
	}
}

func TestApplyErrorPolicy12153RefreshRevokedATValidKeepsAlive(t *testing.T) {
	up := newSplitUpstream(
		401, `{"code":12153,"msg":"Offline user session not found"}`,
		400, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`,
	)
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	defer p.Close()
	h := NewHandler(Config{Pool: p, Upstream: up})
	h.applyErrorPolicy("u1", upstream.ErrSessionDead, `{"code":12153,"msg":"Offline user session not found"}`, "glm-5.2", nil)
	st, _ := p.Status("u1")
	if st.Disabled {
		t.Fatalf("refresh 判 revoked 但 AT 未过期时按 issue #83 不应禁用: %+v", st)
	}
	if !st.RenewDead || st.RenewDeadKind != "revoked" {
		t.Fatalf("应标记 renew_dead=revoked: %+v", st)
	}
}

func TestApplyErrorPolicy12153RefreshRevokedATExpiredDisables(t *testing.T) {
	up := newSplitUpstream(
		401, `{"code":12153,"msg":"Offline user session not found"}`,
		400, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`,
	)
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: time.Now().Add(-time.Minute).Unix()})
	defer p.Close()
	h := NewHandler(Config{Pool: p, Upstream: up})
	h.applyErrorPolicy("u1", upstream.ErrSessionDead, `{"code":12153,"msg":"Offline user session not found"}`, "glm-5.2", nil)
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("AT 已过期且 refresh 明确 revoked 应当禁用: %+v", st)
	}
}

func TestApplyErrorPolicy12153Refresh5xxInconclusiveNoDisable(t *testing.T) {
	up := newSplitUpstream(
		401, `{"code":12153,"msg":"Offline user session not found"}`,
		503, `{"code":10000,"msg":"service unavailable"}`,
	)
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	defer p.Close()
	h := NewHandler(Config{Pool: p, Upstream: up})
	h.applyErrorPolicy("u1", upstream.ErrSessionDead, `{"code":12153,"msg":"Offline user session not found"}`, "glm-5.2", nil)
	st, _ := p.Status("u1")
	if st.Disabled || st.RenewDead {
		t.Fatalf("refresh 503 无判词时只软退避，不应禁用或标 renew_dead: %+v", st)
	}
}
