package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestChatBadImageStripsAndRetriesSameAccount 锁定坏图块剥离同号重试（#479）：
// 上游 400 + 11101/unsupported_image_format 并给出 messages[1].content[1] 时，
// 按索引删掉该图片块后同号重试一次（不罚号、不轮转、不占 11133 等既有路径），
// 其余消息与第二张图原样保留。
func TestChatBadImageStripsAndRetriesSameAccount(t *testing.T) {
	oldWait := badImageRetryWait
	badImageRetryWait = 0
	t.Cleanup(func() { badImageRetryWait = oldWait })

	const badImageErr = `{"code":11101,"msg":"Unmarshal chat params failed: unsupported_image_format at messages[1].content[1]"}`
	const reqBody = `{"model":"glm-5.2","messages":[` +
		`{"role":"system","content":"you are helpful"},` +
		`{"role":"user","content":[{"type":"text","text":"看这两张图"},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,BBBB"}}]},` +
		`{"role":"assistant","content":"ok"}]}`

	var bodies, auths []string
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			bodies = append(bodies, string(b))
			auths = append(auths, r.Header.Get("Authorization"))
			status, body := 200, sseOK
			if len(bodies) == 1 {
				status, body = 400, badImageErr
			}
			ct := "application/json"
			if status == 200 {
				ct = "text/event-stream"
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: up, APIKey: "sk-test"})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer sk-test")
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s（剥掉坏图块后应成功）", rec.Code, rec.Body.String())
	}
	if len(bodies) != 2 {
		t.Fatalf("upstream calls=%d want 2（原请求 + 剥离后同号重试）", len(bodies))
	}
	if auths[0] != auths[1] {
		t.Errorf("重试应钉同号：first=%s second=%s", auths[0], auths[1])
	}
	if !strings.Contains(bodies[0], "AAAA") || !strings.Contains(bodies[0], "BBBB") {
		t.Errorf("第一次出站应保留两张图：%s", bodies[0][:min(len(bodies[0]), 300)])
	}
	if strings.Contains(bodies[1], "AAAA") {
		t.Errorf("重试 body 不应再含被剥离的坏图 AAAA：%s", bodies[1])
	}
	if !strings.Contains(bodies[1], "BBBB") {
		t.Errorf("重试 body 应保留第二张图 BBBB：%s", bodies[1])
	}
	for _, uid := range []string{"u1", "u2"} {
		if st, ok := p.Status(uid); ok {
			if st.Cooling || st.Disabled || st.ErrTotal != 0 || st.ConsecutiveFails != 0 {
				t.Errorf("坏图块剥离不得罚号 %s: %+v", uid, st)
			}
		}
	}
}
