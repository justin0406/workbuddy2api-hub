package panel

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// 口令模式的 HTTP 层门禁：PBKDF2 校验、api_key 不再放行、失败限速 429、
// 首验后缓存（第二轮不重跑 KDF 也能过）。

// remoteIP 判据：Docker Desktop / 反代背后（对端私网）采信 XFF——不同 XFF 各自
// 独立分桶，互不连坐；直连公网（对端公网 IP）则无视 XFF 防伪造。
func TestRemoteIPTrustsXFFOnlyFromPrivatePeer(t *testing.T) {
	mk := func(remoteAddr, xff string) string {
		req := httptest.NewRequest("GET", "/panel/api/overview", nil)
		req.RemoteAddr = remoteAddr
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		return remoteIP(req)
	}
	// Docker Desktop 桥接：对端恒 192.168.65.1（私网）→ 信 XFF。
	if got := mk("192.168.65.1:54321", "2409:8a34::1"); got != "2409:8a34::1" {
		t.Fatalf("private peer should trust XFF, got %q", got)
	}
	// XFF 缺失回落对端。
	if got := mk("192.168.65.1:54321", ""); got != "192.168.65.1" {
		t.Fatalf("private peer without XFF falls back to peer, got %q", got)
	}
	// 直连公网：XFF 不可信（防伪造换桶/栽赃）。
	if got := mk("203.0.113.7:4444", "10.0.0.1"); got != "203.0.113.7" {
		t.Fatalf("public peer must NOT trust XFF, got %q", got)
	}
	// 回环对端（本机反代）同样信 XFF。
	if got := mk("127.0.0.1:5000", "10.1.1.9"); got != "10.1.1.9" {
		t.Fatalf("loopback peer should trust XFF, got %q", got)
	}
}

func TestPanelPasswordHTTPGating(t *testing.T) {
	enc, err := auth.HashPanelPassword("panel-secret-pass", auth.DefaultPanelRounds)
	if err != nil {
		t.Fatal(err)
	}
	p := New(Config{Version: "test", Pool: pool.New(""), PasswordHash: enc})
	call := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/panel/api/overview", nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	const good = "panel-secret-pass"

	// 正确口令 → 200；api_key 即便对也进不来（两把钥匙分开）。
	if got := call(good); got.Code != http.StatusOK {
		t.Fatalf("correct password: %d %s", got.Code, got.Body.String())
	}
	if got := call(good); got.Code != http.StatusOK {
		t.Fatalf("cached second call: %d", got.Code)
	}
	if got := call("sk-whatever-api-key"); got.Code != http.StatusUnauthorized {
		t.Fatalf("api_key must not open panel in password mode: %d", got.Code)
	}
	// 无头 → 401。
	if got := call(""); got.Code != http.StatusUnauthorized {
		t.Fatalf("no auth: %d", got.Code)
	}
}

func TestPanelPasswordHTTPThrottle(t *testing.T) {
	enc, _ := auth.HashPanelPassword("panel-secret-pass", auth.DefaultPanelRounds)
	p := New(Config{Version: "test", Pool: pool.New(""), PasswordHash: enc})
	attempt := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/panel/api/overview", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	const good = "panel-secret-pass"
	// 前 maxFails-1 次错口令 → 401；第 maxFails 次起封禁 → 连对口令也 429。
	for i := 0; i < loginMaxFails-1; i++ {
		if got := attempt("wrong-pass-x"); got.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: want 401, got %d", i+1, got.Code)
		}
	}
	if got := attempt("wrong-pass-x"); got.Code != http.StatusUnauthorized {
		t.Fatalf("threshold attempt: want 401, got %d", got.Code)
	}
	got := attempt(good)
	if got.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled correct password: want 429, got %d", got.Code)
	}
	if ra := got.Header().Get("Retry-After"); ra == "" {
		t.Fatal("missing Retry-After on 429")
	} else if n, err := strconv.Atoi(ra); err != nil || n <= 0 {
		t.Fatalf("bad Retry-After: %q", ra)
	}
}

// api_key 模式（未配置口令）不限速：既有客户端在 401 后会原样重试，
// 连续失败不能把正常重试也拦住（基座行为保持）。
func TestPanelAPIKeyModeNotThrottled(t *testing.T) {
	p := New(Config{Version: "test", Pool: pool.New(""), APIKey: "panel-key"})
	attempt := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/panel/api/overview", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	for i := 0; i < loginMaxFails*3; i++ {
		if got := attempt("wrong"); got.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: want 401, got %d", i+1, got.Code)
		}
	}
	if got := attempt("panel-key"); got.Code != http.StatusOK {
		t.Fatalf("valid key after many failures: want 200, got %d", got.Code)
	}
}
