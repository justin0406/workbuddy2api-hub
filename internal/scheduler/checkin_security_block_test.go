package scheduler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

func TestNextCSTMidnight(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"2026-12-28T00:00:00+08:00", "2026-12-29T00:00:00+08:00"},
		{"2026-12-28T23:59:59+08:00", "2026-12-29T00:00:00+08:00"},
		// UTC 16:00 已跨北京日界到次日 00:00，下一个午夜应是北京 12-29 的下一日。
		{"2026-12-28T16:30:00Z", "2026-12-30T00:00:00+08:00"},
	}
	for _, tc := range cases {
		in, _ := time.Parse(time.RFC3339, tc.in)
		got := nextCSTMidnight(in).In(cst.Loc)
		want, _ := time.Parse(time.RFC3339, tc.want)
		if !got.Equal(want.In(cst.Loc)) {
			t.Fatalf("nextCSTMidnight(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestCheckinOneSecurityBlockDayCircuitBreaker(t *testing.T) {
	var checkinCalls atomic.Int32
	var blocked atomic.Bool
	blocked.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			n := checkinCalls.Add(1)
			if blocked.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":10000,"msg":"This check-in was blocked for security reasons"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"credit":100}}`))
			_ = n
		case strings.HasSuffix(r.URL.Path, "/checkin-activity-status"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"active":true,"todayCheckedIn":false,"streakDays":1,"endTime":"2026-12-31"}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer srv.Close()

	p := pool.New("")
	defer p.Close()
	a := &auth.Auth{UID: "u-sec", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	p.Add(a)
	s := New(Config{Pool: p, Upstream: &upstream.Client{
		HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL,
	}})

	// 1. 首次自动签到命中风控：只打 1 次（内联重试被禁），并落当日锁。
	done, err := s.checkinOne(a, a.UID, false)
	if done || err == nil || !upstream.IsCheckinSecurityBlocked(err) {
		t.Fatalf("首次应返回风控拦截错误: done=%v err=%v", done, err)
	}
	if got := checkinCalls.Load(); got != 1 {
		t.Fatalf("风控拦截不应触发内联重试，调用次数=%d want 1", got)
	}
	until, _ := p.CheckinBlockedUntil(a.UID)
	wantMidnight := nextCSTMidnight(cst.Now())
	if until.IsZero() || !until.Equal(wantMidnight) {
		t.Fatalf("熔断截止时刻应指向 CST 次日零点: got %v want %v", until, wantMidnight)
	}

	// 2. 自动任务（排程/补签）在锁定期间再调：零新写请求，返回锁定哨兵。
	for i := 0; i < 3; i++ {
		_, err = s.checkinOne(a, a.UID, false)
		if !errors.Is(err, errCheckinSecurityBlocked) {
			t.Fatalf("锁定期自动签到应返回 errCheckinSecurityBlocked，实际 %v", err)
		}
	}
	if got := checkinCalls.Load(); got != 1 {
		t.Fatalf("锁定期自动签到不应再打上游，累计调用=%d want 1", got)
	}

	// 3. 手动显式重试允许绕过锁定：上游仍拒绝时不解除锁定。
	_, err = s.checkinOne(a, a.UID, true)
	if err == nil || !upstream.IsCheckinSecurityBlocked(err) {
		t.Fatalf("手动重试应真实打到上游并返回风控错误，实际 %v", err)
	}
	if got := checkinCalls.Load(); got != 2 {
		t.Fatalf("手动重试应发起真实写请求，累计调用=%d want 2", got)
	}
	if u, _ := p.CheckinBlockedUntil(a.UID); u.IsZero() {
		t.Fatal("手动重试仍被风控拒绝时不应解除自动锁定")
	}

	// 4. 上游风控解除后手动重试成功：清除锁定。
	blocked.Store(false)
	done, err = s.checkinOne(a, a.UID, true)
	if !done || err != nil {
		t.Fatalf("上游恢复后手动签到应成功: done=%v err=%v", done, err)
	}
	if u, _ := p.CheckinBlockedUntil(a.UID); !u.IsZero() {
		t.Fatal("签到成功后应清除安全风控锁定")
	}
}
