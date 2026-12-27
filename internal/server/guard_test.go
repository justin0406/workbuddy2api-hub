package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 声明了 Content-Length 且已超限：不该把 body 读进内存（先判头，再排空有限字节）。
func TestReadBodyEarlyRejectOnDeclaredLength(t *testing.T) {
	h := NewHandler(Config{MaxPayloadBytes: 1 << 10})
	cr := &countingReader{r: strings.NewReader(strings.Repeat("a", 64<<10))}
	req := httptest.NewRequest("POST", "/v1/chat/completions", cr)
	req.ContentLength = 64 << 10
	_, berr := h.readBody(httptest.NewRecorder(), req)
	if berr == nil || !berr.TooLarge {
		t.Fatalf("声明超限应判 413, berr=%v", berr)
	}
	if cr.n > 1<<10+4<<10 {
		t.Fatalf("声明超限仍读了 %d 字节（上限 1KB）：应先判头再排空有限字节", cr.n)
	}
}

// 全局在途 body 字节预算：占满后新请求回 503（Overloaded），归还后恢复。
func TestReadBodyGlobalBudgetOverloaded(t *testing.T) {
	const limit = 8 << 20
	h := NewHandler(Config{MaxPayloadBytes: limit, MaxInflightBodyBytes: limit})
	body := strings.Repeat("a", limit)
	tr := &bodyTracker{}
	r1 := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)).
		WithContext(context.WithValue(context.Background(), bodyTrackerKey{}, tr))
	if _, berr := h.readBody(httptest.NewRecorder(), r1); berr != nil {
		t.Fatalf("第一个请求应读成功: %v", berr)
	}
	if got := h.inflightBody.Load(); got != limit {
		t.Fatalf("在途预算记账 = %d, want %d（读到的 body 在请求期间一直占预算）", got, limit)
	}
	r2 := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	_, berr := h.readBody(httptest.NewRecorder(), r2)
	if berr == nil || !berr.Overloaded {
		t.Fatalf("预算占满时应回 Overloaded(503)，berr=%v", berr)
	}
	h.releaseTrackedBody(tr)
	if got := h.inflightBody.Load(); got != 0 {
		t.Fatalf("归还后在途预算 = %d, want 0", got)
	}
	if _, berr := h.readBody(httptest.NewRecorder(), r2); berr != nil {
		t.Fatalf("预算归还后应恢复: %v", berr)
	}
	// Overloaded 的响应形状：503 + Retry-After。
	rec := httptest.NewRecorder()
	h.writeBodyError(rec, &bodyReadError{Overloaded: true}, false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("Overloaded 应回 503，得到 %d", rec.Code)
	}
}

// 请求链路 panic 隔离：不再让 handler 协程的 panic 掐连接 / 记成 200。
func TestServeHTTPRecoversPanicAs500(t *testing.T) {
	h := NewHandler(Config{})
	h.mux.HandleFunc("GET /__panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/__panic", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic 应回 500，得到 %d body=%s", rec.Code, rec.Body)
	}
	// 记账口径：崩溃请求不得被记成 200（reqlog 的 status 缺省值）。
	obs := &responseObserver{ResponseWriter: httptest.NewRecorder()}
	h.mux.HandleFunc("GET /__panic2", func(http.ResponseWriter, *http.Request) { panic("boom") })
	h.serveWithRecover(obs, httptest.NewRequest("GET", "/__panic2", nil), obs)
	if obs.status != http.StatusInternalServerError {
		t.Fatalf("panic 后 obs.status = %d, want 500（否则 reqlog 记成成功）", obs.status)
	}
}

// http.ErrAbortHandler 是业务主动 abort（视频成品超限掐连接），必须原样抛出。
func TestServeWithRecoverPassesAbortHandler(t *testing.T) {
	h := NewHandler(Config{})
	h.mux.HandleFunc("GET /__abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	defer func() {
		rec := recover()
		if rec == nil {
			t.Fatal("ErrAbortHandler 应原样抛出给 net/http")
		}
		if err, ok := rec.(error); !ok || err != http.ErrAbortHandler {
			t.Fatalf("recover 到 %v, want http.ErrAbortHandler", rec)
		}
	}()
	h.serveWithRecover(httptest.NewRecorder(), httptest.NewRequest("GET", "/__abort", nil), nil)
}

// 全局在途请求上限：业务流量打满时面板（在线恢复入口）/metrics/healthz 与 IP 黑名单
// 豁免同口径，不被一起 503；普通业务路径照旧 503 + Retry-After。
func TestInFlightRequestCapExemptsOpsEndpoints(t *testing.T) {
	h := NewHandler(Config{MaxConcurrentRequests: 1})
	if !h.admitRequest(httptest.NewRecorder(), httptest.NewRequest("GET", "/__hold", nil)) {
		t.Fatal("首个请求应占住唯一名额")
	}
	for _, path := range []string{"/panel/", "/panel/api/status", "/metrics", "/healthz", "/healthz/ready"} {
		if !h.admitRequest(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil)) {
			t.Errorf("%s 应豁免在途上限（运维恢复/监控入口不能被业务流量锁死）", path)
		}
	}
	rec := httptest.NewRecorder()
	if h.admitRequest(rec, httptest.NewRequest("GET", "/v1/models", nil)) {
		t.Error("普通业务路径超过上限应被拒")
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Errorf("超限应回 503 + Retry-After: 1，得到 %d / %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	h.inflightReq.Add(-1)
}

// 全局在途请求上限：超限回 503；/healthz 豁免（探活不能被业务流量挤掉）。
func TestInFlightRequestCapReturns503(t *testing.T) {
	h := NewHandler(Config{MaxConcurrentRequests: 1})
	entered := make(chan struct{})
	release := make(chan struct{})
	h.mux.HandleFunc("GET /__slow", func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	})
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/__slow", nil))
		close(done)
	}()
	<-entered
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/__slow", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("超过在途上限应回 503，得到 %d", rec.Code)
	}
	hrec := httptest.NewRecorder()
	h.ServeHTTP(hrec, httptest.NewRequest("GET", "/healthz", nil))
	if hrec.Code == http.StatusServiceUnavailable && strings.Contains(hrec.Body.String(), "in-flight") {
		t.Fatal("/healthz 不该被在途上限拦下")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("放行后请求未结束")
	}
}
