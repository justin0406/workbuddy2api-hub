package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
)

// head_keepalive 已提交 200 后轮转全部失败：客户端拿到的是 200 + 协议内 error 帧，
// reqlog/流水也必须按 200 + stream_error 记，而不是 503（否则面板上「客户端成功、
// 流水 503」对不上）。
func TestHeadKeepaliveCommittedErrorRecords200StreamError(t *testing.T) {
	vetoSSE := `data: {"error":{"message":"quota exceeded","type":"upstream_error","code":"quota"}}` + "\n\n" + "data: [DONE]\n\n"
	// 头先回 200、首帧迟到：期间心跳注释帧写出 → 200 已提交。
	up := slowUpstream(0, 40*time.Millisecond, 200, vetoSSE)
	p := testPoolWith(
		&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999},
		&auth.Auth{UID: "u2", AccessToken: "at2", ExpiresAt: 9999999999},
	)
	reqLog := reqlog.New(reqlog.Config{})
	h := NewHandler(Config{Pool: p, Upstream: up, HeadKeepalive: 5 * time.Millisecond, MaxRotate: 2, RequestLog: reqLog})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(headKeepaliveStreamBody)))
	if rec.Code != 200 {
		t.Fatalf("心跳已提交 200，客户端应拿到 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	s := reqLog.Snapshot()
	if len(s.Recent) != 1 {
		t.Fatalf("应记 1 条请求事件，实际 %d", len(s.Recent))
	}
	e := s.Recent[0]
	if e.Status != 200 {
		t.Fatalf("已提交响应应按 200 记，实际 %d", e.Status)
	}
	if e.Outcome != reqlog.OutcomeStreamError {
		t.Fatalf("outcome 应为 stream_error，实际 %q", e.Outcome)
	}
}
