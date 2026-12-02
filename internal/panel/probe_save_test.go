package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestProbeBanPersistsRotatedRefreshToken 面板探活走 VerifySessionByRefresh 求证，
// refresh 成功时上游已经把 RT 轮换掉了——必须立刻落盘。否则进程在保活/其它保存动作
// 之前重启，磁盘上留的是已作废的旧 RT，下次刷新直接判死（与 server 网关 401 求证
// 路径同一口径，那里一直有 SaveAtomicRetry）。
//
// 变异判据：去掉 probe VerifyAlive 分支里的 SaveAtomicRetry，本用例会红。
func TestProbeBanPersistsRotatedRefreshToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workbuddy-u1.json")
	old := &auth.Auth{UID: "u1", AccessToken: "old-at", RefreshToken: "old-rt",
		ExpiresAt: time.Now().Add(72 * time.Hour).Unix(), FilePath: path}
	if err := old.SaveAtomic(); err != nil {
		t.Fatalf("prepare credential: %v", err)
	}
	pl := pool.New("")
	pl.Add(old)

	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc2(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(
						`{"code":0,"data":{"accessToken":"new-at","refreshToken":"new-rt","expiresIn":7200}}`)),
				}, nil
			}
			// 业务请求：网关 401 HTML 页（无 `"code":` 信封）→ ErrSessionDead → 触发求证。
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(strings.NewReader(`<html><head><title>401 Authorization Required</title></head></html>`)),
			}, nil
		})},
		ChatBaseCN: "https://cn.example", WebBaseCN: "https://cn.example", BillingBaseCN: "https://cn.example",
	}
	pn := New(Config{Pool: pl, Upstream: up, AuthDir: dir})

	rec := httptest.NewRecorder()
	pn.ServeHTTP(rec, httptest.NewRequest("POST", "/panel/api/accounts/u1/probe_ban", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body)
	}
	if got, _ := resp["verdict"].(string); got != "blocked" {
		t.Fatalf("verdict=%q want blocked（refresh 成功 = 会话仍活）body=%s", got, rec.Body)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read credential: %v", err)
	}
	if !strings.Contains(string(saved), "new-rt") {
		t.Fatalf("refresh 轮换后的 RT 没落盘（重启即真死）：%s", saved)
	}
}
