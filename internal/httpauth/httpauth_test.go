package httpauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func req(authz string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	// 默认模拟本机回环直连；非回环用例自行改 RemoteAddr（httptest 默认是
	// 192.0.2.1:1234，那会被 fail-closed 视为有暴露面）。
	r.RemoteAddr = "127.0.0.1:1234"
	if authz != "" {
		r.Header.Set("Authorization", authz)
	}
	return r
}

func TestVerifyBearer(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		authz string
		want  bool
	}{
		{"空 key 放行（未启用鉴权）", "", "", true},
		{"空 key 也放行任意头", "", "Bearer whatever", true},
		{"正确 key", "sk-abc123", "Bearer sk-abc123", true},
		{"错误 key", "sk-abc123", "Bearer sk-wrong", false},
		{"缺 Authorization 头", "sk-abc123", "", false},
		{"缺 Bearer 前缀", "sk-abc123", "sk-abc123", false},
		{"前缀大小写不符（规范要求精确）", "sk-abc123", "bearer sk-abc123", false},
		{"多余空格", "sk-abc123", "Bearer  sk-abc123", false},
		{"前缀相同但内容短", "sk-abc123", "Bearer sk-abc12", false},
		{"前缀相同但内容长", "sk-abc123", "Bearer sk-abc1234", false},
		{"key 恰好是前缀", "sk-abc", "Bearer sk-abcdef", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := VerifyBearer(req(c.authz), c.key); got != c.want {
				t.Errorf("VerifyBearer(key=%q, authz=%q) = %v, want %v", c.key, c.authz, got, c.want)
			}
		})
	}
}

// TestVerifyBearerWithoutHeaderStillCompares 缺头路径不应因"提前返回"而暴露形状差异：
// 这里只验证它确实返回 false 且不 panic（常量时间的性质无法用单测断言，靠实现保证）。
func TestVerifyBearerWithoutHeaderStillCompares(t *testing.T) {
	if VerifyBearer(req(""), "any-key") {
		t.Error("missing header must not pass")
	}
}

func TestDigestIsFixedLength(t *testing.T) {
	// 不同长度输入摘要后应等长（这是常量时间比较的前提）
	if len(digest("")) != len(digest("a-much-longer-secret-value")) {
		t.Error("digest length must not depend on input length")
	}
	if len(digest("x")) != 32 {
		t.Errorf("sha256 digest length = %d, want 32", len(digest("x")))
	}
}

// 弱凭据（空 / 样例 test_key）遇到代理转发头必须 fail-closed；本机直连保持宽松。
func TestVerifyBearerFailClosedBehindProxy(t *testing.T) {
	for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "CF-Connecting-IP"} {
		t.Run(h, func(t *testing.T) {
			r := req("Bearer test_key")
			r.Header.Set(h, "203.0.113.9")
			if VerifyBearer(r, "") {
				t.Fatalf("空 key + %s 头应拒绝", h)
			}
			if VerifyBearer(r, SampleAPIKey) {
				t.Fatalf("样例 key + %s 头应拒绝", h)
			}
			// 真实凭据不受影响。
			r2 := req("Bearer sk-real")
			r2.Header.Set(h, "203.0.113.9")
			if !VerifyBearer(r2, "sk-real") {
				t.Fatalf("真实 key + %s 头应放行", h)
			}
			// 无转发头（本机直连）保持历史宽松行为。
			if !VerifyBearer(req(""), "") {
				t.Fatal("本机直连 + 空 key 应保持放行")
			}
		})
	}
}

// 逃生开关 WB2A_ALLOW_INSECURE=1 整体退回旧行为。
func TestVerifyBearerInsecureEscapeHatch(t *testing.T) {
	t.Setenv(InsecureEnv, "1")
	r := req("")
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	if !VerifyBearer(r, "") {
		t.Fatal("逃生开关打开后空 key 应放行")
	}
	if !VerifyBearer(req("Bearer "+SampleAPIKey), SampleAPIKey) {
		t.Fatal("逃生开关打开后样例 key 应放行")
	}
}

func TestWeakKey(t *testing.T) {
	if !WeakKey("") || !WeakKey(SampleAPIKey) {
		t.Fatal("空串与样例 key 都应判为弱凭据")
	}
	if WeakKey("sk-real") {
		t.Fatal("真实 key 不应判为弱凭据")
	}
}

// 非回环 RemoteAddr 且没有任何代理转发头（端口转发 / 直连）时弱凭据也必须拒绝；
// 真实 key 不受影响，回环直连仍保持宽松。
func TestVerifyBearerFailClosedNonLoopbackRemote(t *testing.T) {
	RequirePeerLoopback(true)
	defer RequirePeerLoopback(false)
	for _, addr := range []string{"203.0.113.9:4321", "[2001:db8::1]:443", "192.168.1.50:5555"} {
		t.Run(addr, func(t *testing.T) {
			r := req("")
			r.RemoteAddr = addr
			if VerifyBearer(r, "") {
				t.Fatalf("空 key + 非回环 %s 应拒绝", addr)
			}
			if VerifyBearer(r, SampleAPIKey) {
				t.Fatalf("样例 key + 非回环 %s 应拒绝", addr)
			}
			r2 := req("Bearer sk-real")
			r2.RemoteAddr = addr
			if !VerifyBearer(r2, "sk-real") {
				t.Fatalf("真实 key + 非回环 %s 应放行", addr)
			}
			if !VerifyBearer(req(""), "") {
				t.Fatal("回环直连 + 空 key 应保持放行")
			}
		})
	}
}

func TestRemoteLoopback(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:80", true},
		{"127.0.0.9:5555", true},
		{"[::1]:443", true},
		{"192.0.2.1:1234", false},
		{"[2001:db8::1]:443", false},
		{"127.0.0.1", true},
		{"", false},
		{"not-an-addr", false},
	}
	for _, c := range cases {
		r := &http.Request{RemoteAddr: c.addr}
		if got := RemoteLoopback(r); got != c.want {
			t.Errorf("RemoteLoopback(%q) = %v, want %v", c.addr, got, c.want)
		}
	}
	if RemoteLoopback(nil) {
		t.Error("nil 请求应按非回环处理")
	}
}

func TestRequestExposed(t *testing.T) {
	loop := &http.Request{RemoteAddr: "127.0.0.1:1000", Header: http.Header{}}
	if RequestExposed(loop) {
		t.Fatal("回环直连不应算暴露")
	}
	fwd := &http.Request{RemoteAddr: "127.0.0.1:1000", Header: http.Header{"X-Forwarded-For": {"203.0.113.9"}}}
	if !RequestExposed(fwd) {
		t.Fatal("带转发头应算暴露")
	}
	nonloop := &http.Request{RemoteAddr: "203.0.113.9:1000", Header: http.Header{}}
	if !RequestExposed(nonloop) {
		t.Fatal("非回环对端（无转发头）应算暴露")
	}
}
