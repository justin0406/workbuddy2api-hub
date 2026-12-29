package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestPackagesSkipsDisabledAccounts：/panel/api/packages 不应为已禁用账号请求上游（PR #463 / #461）。
// 暂停选号（Paused）账号不跳过；全部禁用时返回空账号数组。
func TestPackagesSkipsDisabledAccounts(t *testing.T) {
	useRealmForTest(t)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = fmt.Fprint(w, `{"code":0,"data":{"Response":{"Data":{"Accounts":[]}}}}`)
	}))
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.HTTP, up.ChatBaseCN, up.BillingBaseCN = srv.Client(), srv.URL, srv.URL
	p := pool.New("")
	defer p.Close()
	p.Add(testRealmAuth(t, "u1", "cn"))
	p.Add(testRealmAuth(t, "u2", "cn"))
	p.Disable("u2", "test disabled")
	panel := New(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	panel.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/panel/api/packages", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Accounts []struct {
			UID string `json:"uid"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Accounts) != 1 || out.Accounts[0].UID != "u1" {
		t.Fatalf("want only enabled u1, got %+v", out.Accounts)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (disabled account skipped)", calls.Load())
	}

	// 全部禁用 → 空数组，零上游请求。
	p.Disable("u1", "test disabled")
	calls.Store(0)
	rec = httptest.NewRecorder()
	panel.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/panel/api/packages", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("all-disabled status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Accounts) != 0 || calls.Load() != 0 {
		t.Fatalf("all disabled should return empty and make no calls: accounts=%d calls=%d", len(out.Accounts), calls.Load())
	}
}
