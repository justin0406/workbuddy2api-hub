package panel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
)

// 上游错误进 JSON 响应前必须脱敏：URL（含 OAuth state）与代理地址只留服务端日志。
func TestPublicUpstreamErrorRedactsURLAndState(t *testing.T) {
	const state = "SECRET-OAUTH-STATE-1234567890"
	full := "https://www.workbuddy.cn/v2/plugin/auth/token?state=" + state

	// 传输层错误（url.Error）：不得带 URL / state / 代理地址。
	transport := &url.Error{Op: "Get", URL: full, Err: errors.New("connection reset by peer")}
	got := publicUpstreamError(transport)
	if strings.Contains(got, state) || strings.Contains(got, "workbuddy.cn") || strings.Contains(got, "http") {
		t.Fatalf("url.Error 不得把 URL/state 交给前端: %q", got)
	}
	if got != "upstream request failed" {
		t.Fatalf("应给枚举, got %q", got)
	}

	// 拨号失败（含代理地址）→ dial failed。
	dial := &url.Error{Op: "Get", URL: full, Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("proxyconnect tcp: dial tcp 10.0.0.1:1080: connect: connection refused")}}
	if got := publicUpstreamError(dial); got != "dial failed" {
		t.Fatalf("拨号失败应给 dial failed, got %q", got)
	}
	if strings.Contains(publicUpstreamError(dial), "10.0.0.1") {
		t.Fatal("代理地址不得进响应")
	}

	// 超时。
	timeout := &url.Error{Op: "Get", URL: full, Err: context.DeadlineExceeded}
	if got := publicUpstreamError(timeout); got != "upstream timeout" {
		t.Fatalf("超时应给 upstream timeout, got %q", got)
	}

	// 包装一层也要认（fmt.Errorf("...: %w")）。
	wrapped := fmt.Errorf("poll token: %w", transport)
	if strings.Contains(publicUpstreamError(wrapped), state) {
		t.Fatal("包装后的 url.Error 同样必须脱敏")
	}

	// 非 url.Error 的业务信封原样返回（不含 URL）。
	env := &loginEnvelopeError{Code: 12005, Msg: "席位已满", Status: 200}
	if got := publicUpstreamError(env); got != env.Error() {
		t.Fatalf("业务信封应原样返回, got %q", got)
	}
	if got := publicUpstreamError(errors.New("http_error: upstream 502")); got != "http_error: upstream 502" {
		t.Fatalf("已是枚举的错误应原样返回, got %q", got)
	}
	if publicUpstreamError(nil) != "" {
		t.Fatal("nil 应返回空串")
	}
}
