package panel

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// 未配 panel.password_hash 时，/panel/api/* 只允许回环直连且不带任何代理转发头；
// 反代后面板不再因为「来源是 127.0.0.1」而放行（fail-closed）。
func TestNoPasswordPanelIsLoopbackDirectOnly(t *testing.T) {
	p := New(Config{Version: "test", Pool: pool.New(""), APIKey: "k"})
	call := func(remoteAddr string, headers map[string]string) int {
		req := newLoopbackRequest("GET", "/panel/api/overview", nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("Authorization", "Bearer k")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := call("127.0.0.1:1234", nil); got != http.StatusOK && got != http.StatusInternalServerError {
		// overview 依赖 Pool/Upstream，nil 时可能 500；但绝不能是 403/401。
		t.Fatalf("回环直连应放行进入 handler，得到 %d", got)
	}
	if got := call("192.168.65.1:1234", nil); got != http.StatusForbidden {
		t.Fatalf("非回环对端应 403，得到 %d", got)
	}
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "CF-Connecting-IP"} {
		if got := call("127.0.0.1:1234", map[string]string{h: "203.0.113.9"}); got != http.StatusForbidden {
			t.Fatalf("回环对端 + %s 头应 403（反代），得到 %d", h, got)
		}
	}
	// 静态页面不受影响（本身无秘密）。
	req := newLoopbackRequest("GET", "/panel/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatal("面板静态页不该被回环闸门拦下")
	}
}

// 逃生开关 WB2A_ALLOW_INSECURE=1 退回旧行为。
func TestNoPasswordPanelInsecureEscapeHatch(t *testing.T) {
	t.Setenv("WB2A_ALLOW_INSECURE", "1")
	p := New(Config{Version: "test", Pool: pool.New(""), APIKey: "k"})
	req := newLoopbackRequest("GET", "/panel/api/overview", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatal("逃生开关打开后不应回 403")
	}
}

// SetPasswordHash 热生效：旧口令立刻失效、新口令立刻可用。
func TestSetPasswordHashRotatesImmediately(t *testing.T) {
	oldEnc, err := auth.HashPanelPassword("old-panel-pass", auth.DefaultPanelRounds)
	if err != nil {
		t.Fatal(err)
	}
	newEnc, err := auth.HashPanelPassword("new-panel-pass", auth.DefaultPanelRounds)
	if err != nil {
		t.Fatal(err)
	}
	p := New(Config{Version: "test", Pool: pool.New(""), PasswordHash: oldEnc})
	call := func(tok string) int {
		req := newLoopbackRequest("GET", "/panel/api/overview", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := call("old-panel-pass"); got == http.StatusUnauthorized {
		t.Fatal("旧口令应先可用")
	}
	p.SetPasswordHash(newEnc)
	if got := call("old-panel-pass"); got != http.StatusUnauthorized {
		t.Fatalf("轮换后旧口令应立刻 401（缓存已清），得到 %d", got)
	}
	if got := call("new-panel-pass"); got == http.StatusUnauthorized {
		t.Fatal("轮换后新口令应立刻可用")
	}
}

// 高危端点二次校验：口令模式下**不走已验证 token 缓存**，用当前信封重算 PBKDF2。
// 缓存里躺着的旧 token 能开普通端点，但开不了导出/移除/改配置/装更新；导出端点只认 POST。
func TestHighRiskEndpointsReconfirmPassword(t *testing.T) {
	enc, err := auth.HashPanelPassword("panel-secret-pass", auth.DefaultPanelRounds)
	if err != nil {
		t.Fatal(err)
	}
	p := New(Config{Version: "test", Pool: pool.New(""), PasswordHash: enc})
	// 手工塞一个「曾经验过」的 token 摘要进缓存（等价于口令轮换后缓存没清干净的现场）。
	stale := "stale-token"
	p.verified[sha256.Sum256([]byte(stale))] = struct{}{}
	call := func(method, path, tok string) int {
		req := newLoopbackRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := call("GET", "/panel/api/overview", stale); got == http.StatusUnauthorized {
		t.Fatal("缓存命中的 token 应能开普通端点（前置条件）")
	}
	for _, ep := range []struct{ method, path string }{
		{http.MethodPost, "/panel/api/accounts/export"},
		{http.MethodPost, "/panel/api/accounts/u1/remove"},
		{http.MethodPost, "/panel/api/config"},
		{http.MethodPost, "/panel/api/update/install"},
		{http.MethodPost, "/panel/api/accounts/transfer/rollback"},
		{http.MethodPost, "/panel/api/import/cockpit"},
	} {
		if got := call(ep.method, ep.path, stale); got != http.StatusForbidden {
			t.Fatalf("%s %s 应二次校验失败回 403，得到 %d", ep.method, ep.path, got)
		}
		// 正确口令不被二次校验拦下（后续 404/501/500 都算进入 handler）。
		if got := call(ep.method, ep.path, "panel-secret-pass"); got == http.StatusForbidden {
			t.Fatalf("%s %s 正确口令不该被二次校验拦下", ep.method, ep.path)
		}
	}
	// 导出改 POST：GET 必须 405。
	if got := call(http.MethodGet, "/panel/api/accounts/export", "panel-secret-pass"); got != http.StatusMethodNotAllowed {
		t.Fatalf("导出 GET 应 405，得到 %d", got)
	}
}
