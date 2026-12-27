package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// WB-17：同号重发（11-128 渠道拦截）复用 prepareBody memo —— 1 次首发 + 2 次重发
// 只做 1 次整树解析/序列化。
func TestAdvisoryResendReusesPreparedMemo(t *testing.T) {
	oldBase := advisoryResendBase
	advisoryResendBase = time.Millisecond
	defer func() { advisoryResendBase = oldBase }()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"code":"11-128","msg":"Illegal API invocation from an unapproved channel"}`))
	}))
	defer srv.Close()

	p := testPoolWith(&auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool:         p,
		Upstream:     &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL},
		SoftCooldown: time.Minute,
	})
	upstream.ResetPrepareBodyParseCount()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if got := calls.Load(); got != 3 {
		t.Fatalf("上游调用 %d 次 want 3", got)
	}
	if n := upstream.PrepareBodyParseCount(); n != 1 {
		t.Fatalf("同号重发应命中 memo（prepareBody 1 次），got %d", n)
	}
}

// WB-17：续写换段真正发起上游调用前回调计数；构造函数清空 meta.Memo（避免跨
// goroutine 共享非并发安全的 memo）。
func TestContinueSegmentCountsUpstreamAndClearsMemo(t *testing.T) {
	up, reqs := fakeContinueUpstream(t, func(call int) (int, string) { return 200, testSeg2Text })
	meta := upstream.ChatMeta{Memo: &upstream.PreparedBodyMemo{}}
	r := newContinueReader(context.Background(), up, &auth.Auth{UID: "u1", AccessToken: "at-1", ExpiresAt: 9999999999},
		[]byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`), "1.2.3.4", meta,
		io.NopCloser(strings.NewReader(testSeg1Text)))
	if r.meta.Memo != nil {
		t.Fatal("续写层不应携带请求级 memo（跨 goroutine 非并发安全）")
	}
	var segCalls atomic.Int32
	r.setUpstreamCallHook(func() { segCalls.Add(1) })
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(*reqs) != 1 || segCalls.Load() != 1 {
		t.Fatalf("续写段上游调用计数=%d reqs=%d want 1", segCalls.Load(), len(*reqs))
	}
}

// WB-17：异步换段计数纳入 rotateState 总上游调用预算与硬闸判定。
func TestRotateStateCountsAsyncUpstreamTries(t *testing.T) {
	s := newRotateState(3)
	s.markStart(time.Now())
	for i := 0; i < 4; i++ {
		s.bumpUpstreamTry()
	}
	s.bumpUpstreamTryAsync()
	s.bumpUpstreamTryAsync()
	if got := s.totalUpstreamTries(); got != 6 {
		t.Fatalf("totalUpstreamTries=%d want 6", got)
	}
	for i := 0; i < s.maxUpstreamTries-6; i++ {
		s.bumpUpstreamTryAsync()
	}
	if s.totalUpstreamTries() != s.maxUpstreamTries {
		t.Fatalf("total=%d want %d", s.totalUpstreamTries(), s.maxUpstreamTries)
	}
	if !s.hardGateTripped(time.Now()) {
		t.Fatal("续写段计数计入后达到上限应触发硬闸")
	}
}
