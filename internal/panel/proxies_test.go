package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/proxypool"
)

func TestProxyAPIAuthenticationBindingAndRemoval(t *testing.T) {
	manager, err := proxypool.New(filepath.Join(t.TempDir(), "proxy-pool.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	accounts := pool.New("")
	accounts.Add(&auth.Auth{UID: "u1", AccessToken: "token"})
	p := New(Config{Pool: accounts, ProxyPool: manager, APIKey: "panel-key"})
	call := func(method, path, body, key string) *httptest.ResponseRecorder {
		t.Helper()
		req := newLoopbackRequest(method, "/panel/api/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "proxies"}, {"POST", "proxies"}, {"PATCH", "proxies/missing"},
		{"DELETE", "proxies/missing"}, {"POST", "proxies/check"}, {"POST", "proxies/missing/check"},
		{"PUT", "proxies/health"}, {"PUT", "accounts/u1/proxy"}, {"PUT", "proxies/realm/cn"},
	} {
		if got := call(route.method, route.path, "{}", "wrong"); got.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized %s %s: %d", route.method, route.path, got.Code)
		}
	}
	imported := call("POST", "proxies", `{"lines":"http://user:TOPSECRET@localhost:8080\nbad://host\nhttp://user:TOPSECRET@localhost:8080"}`, "panel-key")
	if imported.Code != 200 || strings.Contains(imported.Body.String(), "TOPSECRET") {
		t.Fatalf("import: %d %s", imported.Code, imported.Body.String())
	}
	var data struct {
		Results []proxypool.ImportResult `json:"results"`
	}
	if err := json.Unmarshal(imported.Body.Bytes(), &data); err != nil || len(data.Results) != 3 {
		t.Fatalf("results=%+v err=%v", data, err)
	}
	id := data.Results[0].ID
	for _, route := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "proxies", "", 200},
		{"PATCH", "proxies/" + id, `{"name":"Office","password":""}`, 200},
		{"PUT", "accounts/u1/proxy", `{"mode":"fixed","proxy_id":"` + id + `"}`, 200},
		{"DELETE", "proxies/" + id, "", 409},
		{"POST", "proxies/" + id + "/check", "", 202},
		{"POST", "proxies/check", "", 202},
		{"POST", "proxies/missing/check", "", 404},
		{"POST", "proxies", `{"lines":"http://localhost:1234"} {}`, 400},
		{"PUT", "accounts/missing/proxy", `{"mode":"direct"}`, 404},
		{"PUT", "accounts/u1/proxy", `{"mode":"fixed","proxy_id":"missing"}`, 404},
		{"PUT", "accounts/u1/proxy", `{"mode":"bogus"}`, 400},
		{"PUT", "proxies/health", `{"url":"file:///tmp/check","interval_seconds":60}`, 400},
		// realm 默认出口（issue #39 P3）：只认 cn/global，绑不存在的代理 404。
		{"PUT", "proxies/realm/cn", `{"mode":"fixed","proxy_id":"` + id + `"}`, 200},
		{"PUT", "proxies/realm/global", `{"mode":"direct"}`, 200},
		{"PUT", "proxies/realm/us", `{"mode":"direct"}`, 400},
		{"PUT", "proxies/realm/global", `{"mode":"fixed","proxy_id":"missing"}`, 404},
		// 绑了 realm 默认的代理不许直接删（删掉等于整域静默掉回随机池）。
		{"DELETE", "proxies/" + id, "", 409},
		{"PUT", "proxies/realm/cn", `{"mode":"random"}`, 200},
		{"POST", "accounts/u1/remove", "", 200},
		{"DELETE", "proxies/" + id, "", 200},
	} {
		got := call(route.method, route.path, route.body, "panel-key")
		if got.Code != route.want || strings.Contains(got.Body.String(), "TOPSECRET") {
			t.Fatalf("%s %s: %d %s; want %d", route.method, route.path, got.Code, got.Body.String(), route.want)
		}
	}
	if len(manager.Snapshot().Bindings) != 0 {
		t.Fatal("account removal retained binding")
	}
}

func TestProxyAPIRejectsOversizedBody(t *testing.T) {
	m, err := proxypool.New("", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	p := New(Config{Pool: pool.New(""), ProxyPool: m})
	body := `{"lines":"` + strings.Repeat("x", 1<<20) + `"}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, newLoopbackRequest("POST", "/panel/api/proxies", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest || len(m.Snapshot().Proxies) != 0 {
		t.Fatalf("oversized request: %d", rec.Code)
	}
}

func TestProxyAPIRegionSettingsAndValidation(t *testing.T) {
	m, err := proxypool.New(filepath.Join(t.TempDir(), "proxy-pool.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	p := New(Config{Pool: pool.New(""), ProxyPool: m, APIKey: "panel-key"})
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := newLoopbackRequest(method, "/panel/api/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer panel-key")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	base := `"url":"https://www.workbuddy.cn/","interval_seconds":60,"timeout_seconds":10,"failure_threshold":3,"success_threshold":2`
	rec := call("PUT", "proxies/health", `{`+base+`,"max_bindings_per_proxy":2,"rebind_minutes":30}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save region settings: %d %s", rec.Code, rec.Body)
	}
	if s := m.Snapshot().Health; s.MaxBindingsPerProxy != 2 || s.RebindMinutes != 30 {
		t.Fatalf("region settings not saved: %+v", s)
	}
	for _, body := range []string{
		`{` + base + `,"max_bindings_per_proxy":1001}`,
		`{` + base + `,"rebind_minutes":-1}`,
	} {
		if rec := call("PUT", "proxies/health", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid region settings should be 400: %d %s", rec.Code, rec.Body)
		}
	}
	p.cfg.Pool.Add(&auth.Auth{UID: "u1", AccessToken: "token"})
	for _, body := range []string{
		`{"mode":"region"}`,
		`{"mode":"region","region":"CN|广东"}`,
		`{"mode":"fixed","proxy_id":"missing","region":"CN|广东"}`,
	} {
		if rec := call("PUT", "accounts/u1/proxy", body); rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Fatalf("invalid region binding should fail (%s): %d %s", body, rec.Code, rec.Body)
		}
	}
}

// TestOverviewUsesCompactAccountProxy overview 不再内嵌全量 proxy_pool，只带紧凑
// account_proxy（uid → 绑定摘要：节点名/地区/直连）；代理 URL/凭据不外泄。
func TestOverviewUsesCompactAccountProxy(t *testing.T) {
	m, err := proxypool.New(filepath.Join(t.TempDir(), "proxy-pool.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	results, err := m.Import("http://user:TOPSECRET@localhost:8080")
	if err != nil || len(results) != 1 || results[0].Status != "added" {
		t.Fatalf("import: %+v err=%v", results, err)
	}
	id := results[0].ID
	if err := m.Update(id, proxypool.Input{Name: "Office"}); err != nil {
		t.Fatal(err)
	}
	accounts := pool.New("")
	accounts.Add(&auth.Auth{UID: "u1", AccessToken: "token-1"})
	accounts.Add(&auth.Auth{UID: "u2", AccessToken: "token-2"})
	if err := m.Bind("u1", proxypool.Binding{Mode: "fixed", ProxyID: id}); err != nil {
		t.Fatal(err)
	}
	if err := m.Bind("u2", proxypool.Binding{Mode: "direct"}); err != nil {
		t.Fatal(err)
	}
	p := New(Config{Pool: accounts, ProxyPool: m})
	rec := httptest.NewRecorder()
	p.overview(rec, newLoopbackRequest("GET", "/panel/api/overview", nil))
	if rec.Code != 200 {
		t.Fatalf("overview status=%d body=%s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	if strings.Contains(raw, "TOPSECRET") || strings.Contains(raw, "proxy_pool") || strings.Contains(raw, "localhost:8080") {
		t.Fatalf("overview 不应内嵌全量 proxy_pool 或代理地址: %s", raw)
	}
	var body struct {
		AccountProxy map[string]struct {
			Mode    string `json:"mode"`
			Label   string `json:"label"`
			ProxyID string `json:"proxy_id"`
		} `json:"account_proxy"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	u1, ok := body.AccountProxy["u1"]
	if !ok || u1.Mode != "fixed" || u1.ProxyID != id || u1.Label != "Office" {
		t.Fatalf("u1 account_proxy = %+v ok=%v", u1, ok)
	}
	u2, ok := body.AccountProxy["u2"]
	if !ok || u2.Mode != "direct" || u2.Label != "直连" {
		t.Fatalf("u2 account_proxy = %+v ok=%v", u2, ok)
	}
}
