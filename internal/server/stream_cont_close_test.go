package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// panicBody 读第一口就 panic 的上游 body：模拟 StreamHint 期间的 panic。
type panicBody struct{ closed atomic.Bool }

func (p *panicBody) Read([]byte) (int, error) { panic("boom (test)") }
func (p *panicBody) Close() error             { p.closed.Store(true); return nil }

// StreamHint panic 时上游 body 不能泄漏：续写层的关闭闸必须在 cont 建出来时就挂上，
// 而不是等 StreamHint 返回后再 `defer cont.Close()`（那时 panic 已经展开，defer 还没注册）。
func TestStreamHintPanicClosesUpstreamBody(t *testing.T) {
	body := &panicBody{}
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       body,
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	p := testPoolWith(&auth.Auth{UID: "a1", Domain: "www.workbuddy.cn", AccessToken: "a", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 1})
	rec := httptest.NewRecorder()
	// panic 由请求链路的兜底 recover 吸收（不打到测试进程）。
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.3","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if !body.closed.Load() {
		t.Fatal("StreamHint panic 后上游 body 未关闭（泄漏）")
	}
}
