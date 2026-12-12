package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// 11-128 的处理是「同号同 body 重发」而不是「换号」：上游判定不在账号，换号只会
// 让下一个健康号撞同一堵墙；同号重发才能保住前缀缓存。重发预算用完仍被拦时回
// 400 + 上游原文，且**不罚号**（不冷却、不喂连败）。
func TestChatResendsSameAccountOnAdvisoryBlock(t *testing.T) {
	// 只压退避时长，**不覆盖** advisoryResendMax：覆盖了就等于把「重发几次」这条
	// 断言交给测试自己声明，声明里的 2 改成 0 测试照样绿。次数必须由常量决定、
	// 由下面的字面量 3 校验，变异才抓得住。
	oldBase := advisoryResendBase
	advisoryResendBase = time.Millisecond
	defer func() { advisoryResendBase = oldBase }()

	var calls atomic.Int32
	var seenAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"code":"11-128","msg":"Illegal API invocation from an unapproved channel"}`))
	}))
	defer srv.Close()

	p := testPoolWith(
		&auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999},
		&auth.Auth{UID: "b", AccessToken: "at-b", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{
		Pool:         p,
		Upstream:     &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL},
		SoftCooldown: time.Minute,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))

	// 1 次首发 + 2 次重发，全部打在**同一个**账号上。
	//
	// 期望值写字面量 3 而不是 1+advisoryResendMax：后者与常量自指，把
	// advisoryResendMax 变异成 0 时 want 跟着变 1、测试照样通过——那正是这次
	// 要钉的行为（确实重发了 2 次），必须由测试独立声明。
	if got := calls.Load(); got != 3 {
		t.Fatalf("上游调用 %d 次，want 3（1 首发 + 2 重发）", got)
	}
	for i := 1; i < len(seenAuth); i++ {
		if seenAuth[i] != seenAuth[0] {
			t.Fatalf("重发换号了：%v（同号才能保住前缀缓存）", seenAuth)
		}
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "channel_verification_blocked") {
		t.Fatalf("错误码应为 channel_verification_blocked: %s", rec.Body)
	}
	// 不罚号：账号必须仍可服务（没进软冷却）。两号都在池里，随便选一个都该能服务；
	// 真罚了号才会出现「两号全冷却 → 不可服务」。
	if !p.ServableNow() {
		t.Fatal("11-128 是渠道级信号，不该把健康号踢进冷却")
	}
}

// 内容审核复用同一组 code：必须**不**走重发（换 body 才有用，重发只是白打）。
func TestChatDoesNotResendOnContentBlock(t *testing.T) {
	// 只压退避时长，**不覆盖** advisoryResendMax：覆盖了就等于把「重发几次」这条
	// 断言交给测试自己声明，声明里的 2 改成 0 测试照样绿。次数必须由常量决定、
	// 由下面的字面量 3 校验，变异才抓得住。
	oldBase := advisoryResendBase
	advisoryResendBase = time.Millisecond
	defer func() { advisoryResendBase = oldBase }()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"code":11128,"msg":"blocked by security policy"}`))
	}))
	defer srv.Close()

	p := testPoolWith(&auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if got := calls.Load(); got > 3 {
		t.Fatalf("内容审核不该按 advisory 重发（调用 %d 次）", got)
	}
	if strings.Contains(rec.Body.String(), "channel_verification_blocked") {
		t.Fatalf("内容审核不该被判成渠道校验拦截: %s", rec.Body)
	}
}
