package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/proxypool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// doHealthz 打一个探活端点，返回状态码与解析后的 body。
func doHealthz(t *testing.T, h *Handler, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

// TestHealthzAuthReflectsDebt 待重登/封禁任一非零即 503：这两个是「号已经不能用、
// 必须人工介入」的债务，监控该报警；renew_dead 不算失败（那些号现在还能用）。
func TestHealthzAuthReflectsDebt(t *testing.T) {
	p := pool.New("")
	h := NewHandler(Config{Pool: p})

	if code, body := doHealthz(t, h, "/healthz/auth"); code != http.StatusOK {
		t.Fatalf("空池应 200，得到 %d: %v", code, body)
	}

	p.Add(&auth.Auth{UID: "dead"})
	p.Disable("dead", "12153 session dead")
	code, body := doHealthz(t, h, "/healthz/auth")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("有待重登号应 503，得到 %d: %v", code, body)
	}
	if n, _ := body["reauth_required"].(float64); n != 1 {
		t.Fatalf("reauth_required=%v want 1", body["reauth_required"])
	}
}

// TestHealthzAuthRenewDeadIsNotFailure RT 已死但 AT 还有效：现在能用，只是到期会断，
// 不该让探活长期红灯（那些号仍会被 auth-audit 的 ≤7d/≤3d 计数盯住）。
func TestHealthzAuthRenewDeadIsNotFailure(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "rd", ExpiresAt: 9999999999})
	p.MarkRenewDead("rd", "revoked")
	h := NewHandler(Config{Pool: p})
	code, body := doHealthz(t, h, "/healthz/auth")
	if code != http.StatusOK {
		t.Fatalf("renew_dead 不应判失败，得到 %d: %v", code, body)
	}
	if n, _ := body["renew_dead"].(float64); n != 1 {
		t.Fatalf("renew_dead=%v want 1", body["renew_dead"])
	}
}

// TestHealthzProxyNotConfigured 未配代理池：不适用，200 且 configured=false
// （否则所有不用代理的部署都会被监控判红）。
func TestHealthzProxyNotConfigured(t *testing.T) {
	h := NewHandler(Config{Pool: pool.New("")})
	code, body := doHealthz(t, h, "/healthz/proxy")
	if code != http.StatusOK {
		t.Fatalf("未配置代理池应 200，得到 %d: %v", code, body)
	}
	if v, _ := body["configured"].(bool); v {
		t.Fatalf("configured=%v want false", body["configured"])
	}
}

// TestHealthzProxyWarming 启动后第一轮探测未完成（80% 以上节点还是 pending）时
// 不做健康率判定：此刻 healthy=0 是「还没探」而不是「线路全挂」。
func TestHealthzProxyWarming(t *testing.T) {
	m, err := proxypool.New(filepath.Join(t.TempDir(), "proxy-pool.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.Import("http://127.0.0.1:1\nhttp://127.0.0.1:2"); err != nil {
		t.Fatal(err)
	}
	up := upstream.New()
	up.ProxyPool = m
	h := NewHandler(Config{Pool: pool.New(""), Upstream: up})

	code, body := doHealthz(t, h, "/healthz/proxy")
	if code != http.StatusOK {
		t.Fatalf("探测未完成应 200，得到 %d: %v", code, body)
	}
	if v, _ := body["warming_up"].(bool); !v {
		t.Fatalf("warming_up=%v want true", body["warming_up"])
	}
}

// TestHealthzProxyAllUnhealthy 探测过了、健康率 0%：这是真故障，必须 503。
func TestHealthzProxyAllUnhealthy(t *testing.T) {
	m, err := proxypool.New(filepath.Join(t.TempDir(), "proxy-pool.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// 127.0.0.1:1 的 TCP 连接必然被拒（ECONNREFUSED），探测结果确定为 unhealthy。
	if _, err := m.Import("http://127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30e9)
	defer cancel()
	// FailureThreshold 默认 3：单次失败只算 failures=1，状态仍是 pending（还没判死）。
	// 连探 3 轮才会落到 unhealthy——这也正是「探测预算必须大于资源最坏耗时」的场景。
	for range 3 {
		m.CheckAll(ctx)
	}

	up := upstream.New()
	up.ProxyPool = m
	h := NewHandler(Config{Pool: pool.New(""), Upstream: up})
	code, body := doHealthz(t, h, "/healthz/proxy")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("健康率 0%% 应 503，得到 %d: %v", code, body)
	}
	if n, _ := body["healthy"].(float64); n != 0 {
		t.Fatalf("healthy=%v want 0", body["healthy"])
	}
}
