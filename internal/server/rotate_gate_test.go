// rotate_gate_test.go 钉住轮转硬闸：for 条件里的 i 会被十几处 i-- 退回，循环真正的
// 终止条件退化成「账号被试完」。两个与 i 无关的闸门（上游尝试总数、墙钟预算）任一
// 到点必须立刻走末端错误，不能再发上游调用。
package server

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// 上游尝试总数闸门：预算用完后不再发调用，直接末端错误。
func TestRotateHardGateOnUpstreamTries(t *testing.T) {
	saved := rotateTryBudgetExtra
	rotateTryBudgetExtra = 1 // MaxRotate=2 → 预算 3 次
	defer func() { rotateTryBudgetExtra = saved }()

	var calls atomic.Int32
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls.Add(1)
		// 429 软限流：换号重试（消耗槽位），池里有 5 个号可轮。
		return 429, `{"code":6004,"msg":"rate limited","requestId":"rid"}`, false
	})
	p := testPoolWith(
		&auth.Auth{UID: "a1", Domain: "www.workbuddy.cn", AccessToken: "a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a2", Domain: "www.workbuddy.cn", AccessToken: "a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a3", Domain: "www.workbuddy.cn", AccessToken: "a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a4", Domain: "www.workbuddy.cn", AccessToken: "a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "a5", Domain: "www.workbuddy.cn", AccessToken: "a", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 2})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.3","messages":[]}`)))
	if n := calls.Load(); n > 3 {
		t.Fatalf("上游尝试数必须被硬闸封顶（预算 3），实际 %d", n)
	}
	if rec.Code == 200 {
		t.Fatalf("闸门到点必须走末端错误，got 200 body=%s", rec.Body.String())
	}
}

// 墙钟预算闸门：预算为 0 时一轮都不发（零上游调用），直接末端错误。
func TestRotateHardGateOnWallBudget(t *testing.T) {
	saved := rotateWallBudget
	rotateWallBudget = 0
	defer func() { rotateWallBudget = saved }()

	var calls atomic.Int32
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls.Add(1)
		return 200, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`, false
	})
	p := testPoolWith(&auth.Auth{UID: "a1", Domain: "www.workbuddy.cn", AccessToken: "a", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up, MaxRotate: 3})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.3","messages":[]}`)))
	if n := calls.Load(); n != 0 {
		t.Fatalf("墙钟预算已到点时不得再发上游调用，实际 %d", n)
	}
	if rec.Code == 200 {
		t.Fatalf("闸门到点必须走末端错误，got 200 body=%s", rec.Body.String())
	}
}

// 默认预算必须留足余量：正常多形态重试（换号 + 降级链 + 同号重试）不被误伤。
func TestRotateHardGateDefaults(t *testing.T) {
	if rotateTryBudgetExtra < 8 {
		t.Fatalf("rotateTryBudgetExtra=%d 太小，会误伤正常的降级链/同号重试", rotateTryBudgetExtra)
	}
	if rotateWallBudget < 30*time.Second {
		t.Fatalf("rotateWallBudget=%v 太小，慢模型首字节（240~600s）会被误伤", rotateWallBudget)
	}
}
