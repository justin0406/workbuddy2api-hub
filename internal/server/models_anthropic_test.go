// models_anthropic_test.go /v1/models 的双协议形状 + 跨域头。
//
// 守四件事：
//  1. Anthropic 调用方（anthropic-version 或 x-api-key）拿到 ModelInfo 形状，
//     OpenAI 系维持 {object:"list"}；
//  2. display_name / created_at 必填（Anthropic SDK 反序列化时缺字段会报错）；
//  3. after_id + limit 的游标语义；
//  4. 跨域：预检不鉴权、错误响应也带允许头、面板与无 Origin 请求不加头。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAnthropicModelListProjection(t *testing.T) {
	entries := []map[string]any{
		{"id": "cn:glm-5.3", "object": "model", "created": 1753600000, "name": "GLM-5.3"},
		{"id": "global:gpt-5.4", "object": "model", "created": 1753600000},
	}
	got := anthropicModelList(entries, httptest.NewRequest("GET", "/v1/models", nil))
	data, _ := got["data"].([]map[string]any)
	if len(data) != 2 {
		t.Fatalf("data 条数=%d want 2", len(data))
	}
	if data[0]["type"] != "model" {
		t.Errorf("type=%v want model", data[0]["type"])
	}
	if data[0]["id"] != "cn:glm-5.3" {
		t.Errorf("id=%v", data[0]["id"])
	}
	// 有 name 用 name，没有就退回 id——Anthropic 的 display_name 必填。
	if data[0]["display_name"] != "GLM-5.3" {
		t.Errorf("display_name=%v want GLM-5.3", data[0]["display_name"])
	}
	if data[1]["display_name"] != "global:gpt-5.4" {
		t.Errorf("缺 name 时应退回 id，got %v", data[1]["display_name"])
	}
	// created_at 必须是 RFC3339（Anthropic 侧是 string，发数字会解析失败）。
	if s, _ := data[0]["created_at"].(string); s == "" {
		t.Fatalf("created_at 缺失：%v", data[0]["created_at"])
	} else if _, err := time.Parse(time.RFC3339, s); err != nil {
		t.Fatalf("created_at=%q 不是 RFC3339：%v", s, err)
	}
	if got["has_more"] != false {
		t.Errorf("has_more=%v want false", got["has_more"])
	}
	if got["first_id"] != "cn:glm-5.3" || got["last_id"] != "global:gpt-5.4" {
		t.Errorf("first_id/last_id=%v/%v", got["first_id"], got["last_id"])
	}
}

func TestAnthropicModelListPagination(t *testing.T) {
	entries := []map[string]any{
		{"id": "a"}, {"id": "b"}, {"id": "c"},
	}
	r := httptest.NewRequest("GET", "/v1/models?after_id=a&limit=1", nil)
	got := anthropicModelList(entries, r)
	data, _ := got["data"].([]map[string]any)
	if len(data) != 1 || data[0]["id"] != "b" {
		t.Fatalf("after_id=a limit=1 应回 [b]，got %v", data)
	}
	if got["has_more"] != true {
		t.Errorf("后面还有 c，has_more 应为 true")
	}
	if got["first_id"] != "b" || got["last_id"] != "b" {
		t.Errorf("first_id/last_id=%v/%v", got["first_id"], got["last_id"])
	}
	// 翻到最后一页：has_more 必须翻回 false，否则客户端会无限拉。
	r2 := httptest.NewRequest("GET", "/v1/models?after_id=b&limit=5", nil)
	if got2 := anthropicModelList(entries, r2); got2["has_more"] != false {
		t.Errorf("末页 has_more=%v want false", got2["has_more"])
	}
}

// 同一 handler、同一把 key：只靠请求头分派形状。
func TestModelsEndpointServesShapeByProtocol(t *testing.T) {
	h := NewHandler(Config{APIKey: "sk-test", Pool: testPoolWith()})

	anthropicReq := httptest.NewRequest("GET", "/v1/models", nil)
	anthropicReq.Header.Set("x-api-key", "sk-test")
	anthropicReq.Header.Set("anthropic-version", "2023-06-01")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, anthropicReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var ant struct {
		Data    []map[string]any `json:"data"`
		HasMore *bool            `json:"has_more"`
		Object  string           `json:"object"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ant); err != nil {
		t.Fatalf("不是 JSON：%v", err)
	}
	if ant.HasMore == nil {
		t.Fatalf("Anthropic 形状必须带 has_more：%s", rec.Body)
	}
	if ant.Object != "" {
		t.Errorf("Anthropic 形状不该带 object 字段，got %q", ant.Object)
	}

	openaiReq := httptest.NewRequest("GET", "/v1/models", nil)
	openaiReq.Header.Set("Authorization", "Bearer sk-test")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, openaiReq)
	if rec2.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec2.Code, rec2.Body)
	}
	var oo struct {
		Object string           `json:"object"`
		Data   []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &oo); err != nil {
		t.Fatalf("不是 JSON：%v", err)
	}
	if oo.Object != "list" {
		t.Errorf("OpenAI 形状 object=%q want list", oo.Object)
	}
}

func TestCORSPreflightNeedsNoAuth(t *testing.T) {
	h := NewHandler(Config{APIKey: "sk-test", Pool: testPoolWith()})
	r := httptest.NewRequest("OPTIONS", "/v1/messages", nil)
	r.Header.Set("Origin", "https://claude.ai")
	r.Header.Set("Access-Control-Request-Method", "POST")
	r.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("预检 code=%d want 204，body=%s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Allow-Origin=%q want *", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got == "" {
		t.Error("Allow-Headers 缺失：浏览器会把 Authorization 判成不允许")
	}
	if got := rec.Header().Get("Access-Control-Max-Age"); got == "" {
		t.Error("预检应带 Max-Age，否则每次请求都多一跳")
	}
}

// 401 也要带允许头：否则浏览器只看到 "CORS error"，看不到 401 与错误文案。
func TestCORSOnAuthError(t *testing.T) {
	h := NewHandler(Config{APIKey: "sk-test", Pool: testPoolWith()})
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.Header.Set("Origin", "https://claude.ai")
	r.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d want 401", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("错误响应也要带 Allow-Origin，got %q", got)
	}
}

func TestCORSNotAppliedOutsideAPI(t *testing.T) {
	h := NewHandler(Config{APIKey: "sk-test", Pool: testPoolWith()})

	// 面板：同源页面，放开跨域等于把运维数据暴露给任意站点。
	r := httptest.NewRequest("GET", "/panel/api/accounts", nil)
	r.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("/panel/ 不该有 Allow-Origin，got %q", got)
	}

	// 命令行客户端不带 Origin：不塞无用的 CORS 头。
	r2 := httptest.NewRequest("GET", "/v1/models", nil)
	r2.Header.Set("Authorization", "Bearer sk-test")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, r2)
	if got := rec2.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("无 Origin 时不该有 Allow-Origin，got %q", got)
	}
}

// 无鉴权时跨域只放行本机 http(s) 页面：file:// / sandbox iframe 的 Origin 都是
// "null"，浏览器无法区分来源，放开等于让任意本地 HTML 读走网关数据。
// 有鉴权时 Authorization 头是边界，维持 "*" 以便前端缓存复用。
func TestCORSAnonymousRestrictedToLocalOrigins(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith()})

	check := func(method, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/v1/models", nil)
		r.Header.Set("Origin", origin)
		if method == http.MethodOptions {
			r = httptest.NewRequest(method, "/v1/messages", nil)
			r.Header.Set("Origin", origin)
			r.Header.Set("Access-Control-Request-Method", "POST")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// 预检：null 来源不给允许头，也不该 204 假装成功。
	if rec := check(http.MethodOptions, "null"); rec.Code == http.StatusNoContent ||
		rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("匿名网关不该放行 null 预检：code=%d allow=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}
	// 实际请求：null / 远端页面都不给 CORS 头。
	for _, origin := range []string{"null", "file:///tmp/x.html", "https://evil.example"} {
		if rec := check(http.MethodGet, origin); rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("匿名网关 Origin=%q 不该有 Allow-Origin", origin)
		}
	}
	// 本机 http 页面仍可跨域（本地 Web UI 的既有用法）。
	if rec := check(http.MethodGet, "http://localhost:3000"); rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("本机 http 来源应放行，got %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if rec := check(http.MethodOptions, "http://127.0.0.1:5173"); rec.Code != http.StatusNoContent ||
		rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("本机预检应 204 + *：code=%d allow=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	// 配了 API Key 后 null 来源恢复放行（鉴权头是边界）。
	auth := NewHandler(Config{APIKey: "sk-test", Pool: testPoolWith()})
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("Origin", "null")
	r.Header.Set("Authorization", "Bearer sk-test")
	rec := httptest.NewRecorder()
	auth.ServeHTTP(rec, r)
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("有鉴权时 null 来源应放行，got %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
}
