package panel

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestPanel() *Panel {
	// 启用鉴权：未带 key 的请求一律 401，不进入依赖 Pool/Upstream 的 handler。
	return New(Config{Version: "test", APIKey: "test-key"})
}

// 默认拒绝：页面静态资源之外一律要密钥，包括尚未注册的路径。
// 将来新增路由即便忘了包鉴权，也不会静默公开。
func TestPanelDefaultDeny(t *testing.T) {
	p := newTestPanel()
	for _, path := range []string{"/panel/api/overview", "/panel/api/config", "/panel/api/nonexistent"} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, newLoopbackRequest("GET", path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: code=%d, want 401", path, rec.Code)
		}
	}
	static := []string{"/panel/", "/panel/app.js", "/panel/theme.js"}
	for _, name := range panelJSSourceFiles(t)[1:] {
		static = append(static, "/panel/"+name)
	}
	for _, path := range static {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, newLoopbackRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: code=%d, want 200", path, rec.Code)
		}
	}
}

// 面板安全响应头必须覆盖：页面、静态脚本、鉴权失败响应。
func TestSecurityHeadersOnAllPanelResponses(t *testing.T) {
	p := newTestPanel()
	paths := []struct{ method, path string }{
		{"GET", "/panel/"},
		{"GET", "/panel/theme.js"},
		{"GET", "/panel/app.js"},
		{"GET", "/panel/js/core.js"},
		{"GET", "/panel/api/overview"}, // 401（未提供 key）
		{"POST", "/panel/api/config"},  // 401
		{"GET", "/panel/api/nonexistent"},
	}
	for _, c := range paths {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, newLoopbackRequest(c.method, c.path, nil))
		h := rec.Header()
		if got := h.Get("Content-Security-Policy"); got == "" {
			t.Errorf("%s %s: missing CSP", c.method, c.path)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s %s: X-Content-Type-Options=%q", c.method, c.path, h.Get("X-Content-Type-Options"))
		}
		if h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s %s: X-Frame-Options=%q", c.method, c.path, h.Get("X-Frame-Options"))
		}
		if h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s %s: Referrer-Policy=%q", c.method, c.path, h.Get("Referrer-Policy"))
		}
		// 禁收录：面板是公网部署时的可发现入口，抓取要挡在响应头这一层。
		if h.Get("X-Robots-Tag") != "noindex, nofollow" {
			t.Errorf("%s %s: X-Robots-Tag=%q", c.method, c.path, h.Get("X-Robots-Tag"))
		}
	}
}

// CSP 必须禁止内联脚本与 iframe 嵌套（严格策略的核心约束）。
func TestCSPDisallowsInlineScriptAndFraming(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, newLoopbackRequest("GET", "/panel/", nil))
	csp := rec.Header().Get("Content-Security-Policy")

	for _, must := range []string{
		"script-src 'self'",
		"frame-ancestors 'none'",
		"base-uri 'none'",
		"default-src 'none'",
	} {
		if !strings.Contains(csp, must) {
			t.Errorf("CSP missing %q; got: %s", must, csp)
		}
	}
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") || strings.Contains(csp, "script-src 'unsafe-inline'") {
		t.Errorf("CSP must not allow unsafe-inline scripts; got: %s", csp)
	}
}

// 页面必须引用外部脚本（内联脚本会被上面的 CSP 拦掉，页面将完全不可用）。
func TestIndexReferencesExternalScript(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, newLoopbackRequest("GET", "/panel/", nil))
	body := rec.Body.String()

	// ES modules 入口必须标 type="module"：浏览器要把 app.js 及其 import 的 js/*.js
	// 都按模块执行（CSP 仍是 script-src 'self'，无内联、无 CDN）。
	if !strings.Contains(body, `<script type="module" src="app.js?v=`) {
		t.Error("index.html must load app.js as an external module with content fingerprint (inline script is blocked by CSP)")
	}
	// 反例保护：出现内联 <script>...</script> 内容块即为回归
	if strings.Contains(body, "<script>\n") || strings.Contains(body, "<script> ") {
		t.Error("index.html still contains an inline <script> block; CSP would block it")
	}
}

// app.js 必须能作为同源脚本取到且类型正确（否则页面白屏）。
func TestAppScriptServed(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, newLoopbackRequest("GET", "/panel/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("Content-Type=%q want javascript", ct)
	}
	if !strings.Contains(rec.Body.String(), "'use strict'") {
		t.Error("app.js body looks wrong")
	}
	if rec.Header().Get("Cache-Control") != immutableCacheControl {
		t.Errorf("Cache-Control=%q want immutable（URL 已带内容指纹）", rec.Header().Get("Cache-Control"))
	}
}

// 拆分后的 js/*.js 模块：全部由同源白名单路由提供，类型/缓存头与入口一致，
// 且 app.js 里的 import URL 必须带「所服务模块字节」的内容指纹。
func TestModuleScriptsServedAndFingerprinted(t *testing.T) {
	p := newTestPanel()

	appRec := httptest.NewRecorder()
	p.ServeHTTP(appRec, newLoopbackRequest("GET", "/panel/app.js", nil))
	if appRec.Code != http.StatusOK {
		t.Fatalf("app.js code=%d want 200", appRec.Code)
	}
	entry := appRec.Body.String()
	names, err := panelJSModuleNames()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("app.js 未 import 任何 js/*.js 模块")
	}
	for _, name := range names {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, newLoopbackRequest("GET", "/panel/js/"+name, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("/panel/js/%s code=%d want 200", name, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
			t.Errorf("/panel/js/%s Content-Type=%q want javascript", name, ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != immutableCacheControl {
			t.Errorf("/panel/js/%s Cache-Control=%q want immutable", name, cc)
		}
		body := rec.Body.String()
		// 显式 ESM（WB-C-19）：模块不再向 globalThis 挂命名空间导出；模块间 import
		// 说明符必须带依赖闭包指纹（immutable 长缓存下依赖变更也会换 URL）。
		if strings.Contains(body, "globalThis.") || strings.Contains(body, "/* wb-export */") || strings.Contains(body, "/* wb-state */") {
			t.Errorf("/panel/js/%s 仍残留 globalThis 命名空间写法", name)
		}
		if body != string(panelScripts[name]) && !strings.Contains(body, "?v=") {
			t.Errorf("/panel/js/%s 含 import 但说明符未注入内容指纹", name)
		}
		sum := sha256.Sum256(rec.Body.Bytes())
		quote := `import './js/` + name + `?v=` + hex.EncodeToString(sum[:8]) + `';`
		if !strings.Contains(entry, quote) {
			t.Errorf("app.js 缺少带模块内容指纹的 import：%s", quote)
		}
	}
	// 未嵌入的路径不公开（默认拒绝；带鉴权时不会 200）。
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, newLoopbackRequest("GET", "/panel/js/nope.js", nil))
	if rec.Code == http.StatusOK {
		t.Error("/panel/js/nope.js 不得被服务")
	}
}

// 页面里的脚本 URL 必须带内容指纹，且指纹与真发的脚本内容对得上（issue #33）。
// 钉的是：URL 查询串里的 v= 就是所服务脚本的 sha256 前 8 字节——指纹算错/
// 接错内容等于没防，这条断言把它钉死。
func TestScriptURLsCarryContentFingerprint(t *testing.T) {
	p := newTestPanel()

	page := httptest.NewRecorder()
	p.ServeHTTP(page, newLoopbackRequest("GET", "/panel/", nil))
	body := page.Body.String()

	appRec := httptest.NewRecorder()
	p.ServeHTTP(appRec, newLoopbackRequest("GET", "/panel/app.js", nil))
	themeRec := httptest.NewRecorder()
	p.ServeHTTP(themeRec, newLoopbackRequest("GET", "/panel/theme.js", nil))
	cssRec := httptest.NewRecorder()
	p.ServeHTTP(cssRec, newLoopbackRequest("GET", "/panel/panel.css", nil))
	if cssRec.Code != http.StatusOK || !strings.Contains(cssRec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("panel.css code=%d content-type=%q", cssRec.Code, cssRec.Header().Get("Content-Type"))
	}

	for _, c := range []struct {
		name string
		src  string
		data string
	}{
		{"app.js", `src="app.js?v=`, appRec.Body.String()},
		{"theme.js", `src="theme.js?v=`, themeRec.Body.String()},
		{"panel.css", `href="panel.css?v=`, cssRec.Body.String()},
	} {
		i := strings.Index(body, c.src)
		if i < 0 {
			t.Fatalf("%s 引用未带指纹: %s", c.name, c.src)
		}
		rest := body[i+len(c.src):]
		j := strings.IndexByte(rest, '"')
		if j < 8 {
			t.Fatalf("%s 指纹形态异常: %q", c.name, rest[:min(j, len(rest))])
		}
		sum := sha256.Sum256([]byte(c.data))
		want := hex.EncodeToString(sum[:8])
		if got := rest[:j]; got != want {
			t.Errorf("%s URL 指纹=%s 内容实算=%s（两者必须一致）", c.name, got, want)
		}
	}
}

// 首屏主题预热脚本：必须能同源取到，且引用的位置早于样式表。
// 顺序是这个问题唯一的关键——放到 <body> 或 <style> 之后，就会退回到
// 「刷新先按默认深色画一帧，再翻成用户选的主题」的老毛病（用户可见的闪烁）。
func TestThemeBootScriptRunsBeforeStyles(t *testing.T) {
	p := newTestPanel()

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, newLoopbackRequest("GET", "/panel/theme.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("theme.js code=%d want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("theme.js Content-Type=%q want javascript", ct)
	}
	// 键名与 app.js 的 LS_THEME 必须一致，否则预热读不到用户偏好、白闪照旧。
	if !strings.Contains(rec.Body.String(), "wb2api.theme") {
		t.Error("theme.js 未读取 wb2api.theme，与 app.js 的存储键对不上")
	}

	page := httptest.NewRecorder()
	p.ServeHTTP(page, newLoopbackRequest("GET", "/panel/", nil))
	body := page.Body.String()
	iScript := strings.Index(body, `<script src="theme.js?v=`)
	if iScript < 0 {
		t.Fatal("index.html 未引用 theme.js")
	}
	iStyle := strings.Index(body, `<link rel="stylesheet" href="panel.css?v=`)
	if iStyle < 0 || iScript > iStyle {
		t.Errorf("theme.js 必须早于样式表 panel.css 加载: script@%d style@%d", iScript, iStyle)
	}
	if strings.Contains(body, "<style>") {
		t.Error("index.html 不应再有内联 <style>（样式已外提到 panel.css）")
	}
}

// UID 白名单：拒绝路径穿越与异常字符，放行真实 UUID 形态。
func TestValidUID(t *testing.T) {
	ok := []string{
		"248890d9-bb26-4131-87a7-4ec74d472344",
		"abc_123-XYZ",
		"a",
	}
	bad := []string{
		"",
		"../../evil",
		"x/../../y",
		`..\..\evil`,
		"a/b",
		"a\\b",
		"uid with space",
		"uid\nnewline",
		"uid\x00null",
		"café",
		strings.Repeat("a", 65), // 超长
	}
	for _, u := range ok {
		if !validUID(u) {
			t.Errorf("validUID(%q) = false, want true", u)
		}
	}
	for _, u := range bad {
		if validUID(u) {
			t.Errorf("validUID(%q) = true, want false", u)
		}
	}
}

// 未带密钥的 API 请求必须 401；携带正确密钥则通过鉴权层（不再是 401）。
func TestAuthLayerBehavior(t *testing.T) {
	p := newTestPanel()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, newLoopbackRequest("GET", "/panel/api/overview", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: code=%d want 401", rec.Code)
	}
	// 用不存在的路由验证"带正确 key 已过鉴权"（避免触碰依赖 nil 的 handler）。
	rec2 := httptest.NewRecorder()
	req2 := newLoopbackRequest("GET", "/panel/api/nonexistent", nil)
	req2.Header.Set("Authorization", "Bearer test-key")
	p.ServeHTTP(rec2, req2)
	if rec2.Code == http.StatusUnauthorized {
		t.Error("valid key must pass the auth layer")
	}
}
