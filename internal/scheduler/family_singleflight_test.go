package scheduler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestFamilySingleFlightBlocksConcurrentManualAndScheduled 手动全量批次与排程批次
// 共用每任务族单飞闸：同一族正在跑时，第二个手动入口返回 false，排程 runBatch
// 跳过该族且不算派发（不盖章）；上游只被调用一份。
func TestFamilySingleFlightBlocksConcurrentManualAndScheduled(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-checkin"):
			calls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":500,"CycleCapacityUsed":0}]}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := schedFor(Config{Pool: p, Upstream: up, CheckinHours: []int{9}})

	firstResult := make(chan bool, 1)
	go func() { firstResult <- s.RunCheckinNowContext(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first checkin did not reach upstream")
	}
	if s.RunCheckinNowContext(context.Background()) {
		t.Fatal("第二次手动签到应被单飞闸跳过（返回 false）")
	}
	if dispatched := s.runBatch(context.Background(), []taskKind{taskCheckin}); len(dispatched) != 0 {
		t.Fatalf("排程批次在手动批次进行中应跳过同一任务族，got %v", dispatched)
	}
	close(release)
	select {
	case ok := <-firstResult:
		if !ok {
			t.Fatal("第一批应正常完成并返回 true")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first checkin did not finish")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("daily-checkin 上游调用 = %d，want 1（单飞）", got)
	}
	// 第一批结束后单飞闸已归还：再次触发应当真正执行。
	if !s.RunCheckinNowContext(context.Background()) {
		t.Fatal("闸门应在第一批结束后归还")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("第二批后 daily-checkin 上游调用 = %d，want 2", got)
	}
}

// TestManualEntrypointsRespectContextCancel 手动入口贯穿 ctx：已取消的 ctx 下
// 立即收手，不再逐号打上游（停机不等睡满）。
func TestManualEntrypointsRespectContextCancel(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 1}
	var buddyCalls, refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/buddy/info"):
			buddyCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"buddy":null}}`))
		case strings.HasSuffix(r.URL.Path, "/token/refresh"):
			refreshCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"new","expiresIn":3600}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacitySize":1000,"CycleCapacityRemain":1,"CycleCapacityUsed":0}]}}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{}}`))
		}
	}))
	defer srv.Close()
	_ = f
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s.RunCheckinNowContext(ctx) {
		t.Fatal("ctx 已取消时签到入口应立即返回 false")
	}
	if s.RunTravelNowContext(ctx) {
		t.Fatal("ctx 已取消时旅行入口应立即返回 false")
	}
	if buddyCalls.Load() != 0 {
		t.Fatalf("ctx 取消后仍调用了 buddy/info %d 次", buddyCalls.Load())
	}
	if s.RunKeepaliveNowContext(ctx) {
		t.Fatal("ctx 已取消时保活入口应立即返回 false")
	}
	if refreshCalls.Load() != 0 {
		t.Fatalf("ctx 取消后仍调用了 token/refresh %d 次", refreshCalls.Load())
	}
	if s.RunBalanceRefreshNowManualContext(ctx) {
		t.Fatal("ctx 已取消时余额刷新应立即返回 false")
	}
	if got := f.resourceCalls.Load(); got != 0 {
		t.Fatalf("ctx 取消后仍调用了 get-user-resource %d 次", got)
	}
}
