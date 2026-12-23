package panel

import (
	"io"
	"net/http"
	"net/http/httptest"
)

// newLoopbackRequest 构造「回环直连」请求（RemoteAddr = 127.0.0.1，无代理转发头）。
//
// 面板在未配 panel.password_hash 时只允许回环直连访问 /panel/api/*（fail-closed，
// 见 ServeHTTP / loopbackDirect），而 httptest.NewRequest 的默认对端是 192.0.2.1
// （非回环）。测试里凡是「本机直连开面板」的用例都应走这个构造器。
func newLoopbackRequest(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr = "127.0.0.1:1234"
	return r
}
