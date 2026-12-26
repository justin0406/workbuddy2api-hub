package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
)

// 上游以 finish_reason=abort/aborted 收流时，HTTP 语义仍是 200（字节早就发出去、
// 改不了），但记账不能记 success——否则这类「回答到一半停了」的流在面板里永远是 0，
// 用户报障时无从对上号（吸收上游 #387）。finish_reason 同时归档，便于事后区分
// 「上游主动剪流」与「SSE 错误帧」「工具流被剪」三种收尾形态。
func TestStreamFinishAbortIsNotSuccess(t *testing.T) {
	cases := []struct{ finish, want string }{
		{"abort", reqlog.OutcomeStreamError},
		{"aborted", reqlog.OutcomeStreamError},
		{"error", reqlog.OutcomeStreamError},
		{"network_error", reqlog.OutcomeStreamError},
		{"stop", reqlog.OutcomeSuccess},
	}
	for _, c := range cases {
		t.Run(c.finish, func(t *testing.T) {
			sse := `data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n\n" +
				`data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"` + c.finish + `"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13}}` + "\n\ndata: [DONE]\n\n"
			reqLog := reqlog.New(reqlog.Config{})
			t.Cleanup(reqLog.Close)
			h := NewHandler(Config{
				Pool:       testPoolWith(&auth.Auth{UID: "u1", AccessToken: "fixture", ExpiresAt: 9999999999}),
				Upstream:   newFakeUpstream(t, func(string) (int, string, bool) { return http.StatusOK, sse, true }),
				RequestLog: reqLog,
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"synthetic"}]}`)))
			// 线上可见语义不动：200、末帧 finish_reason 原样、一个 [DONE] 收尾。
			if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), "data: [DONE]") != 1 ||
				!strings.Contains(rec.Body.String(), `"finish_reason":"`+c.finish+`"`) {
				t.Fatalf("wire status=%d body=%s", rec.Code, rec.Body)
			}
			recent := reqLog.Snapshot().Recent
			if len(recent) != 1 {
				t.Fatalf("recent = %+v", recent)
			}
			if recent[0].Outcome != c.want {
				t.Fatalf("outcome = %q, want %q", recent[0].Outcome, c.want)
			}
			if c.want == reqlog.OutcomeSuccess {
				return
			}
			if recent[0].OK || recent[0].Status != http.StatusOK {
				t.Fatalf("abort 必须是「200 + 非 OK」：%+v", recent[0])
			}
			if recent[0].FinishReason != c.finish {
				t.Fatalf("finish_reason = %q, want %q", recent[0].FinishReason, c.finish)
			}
		})
	}
}

// 非流式（聚合）路径同样把 abort/error 终态记成 stream_error：此前这里无条件记
// success，客户端报 finish_reason=abort 时面板里查不到失败请求（issue #432）。
func TestSyncFinishAbortIsNotSuccess(t *testing.T) {
	for _, finish := range []string{"abort", "aborted", "error", "network_error", "stop"} {
		t.Run(finish, func(t *testing.T) {
			sse := `data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"partial"}}]}` + "\n\n" +
				`data: {"id":"demo","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"` + finish + `"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"total_tokens":13}}` + "\n\ndata: [DONE]\n\n"
			up := newFakeUpstream(t, func(string) (int, string, bool) { return http.StatusOK, sse, true })
			reqLog := reqlog.New(reqlog.Config{})
			t.Cleanup(reqLog.Close)
			h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "fixture", ExpiresAt: 9999999999}), Upstream: up, RequestLog: reqLog})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
				strings.NewReader(`{"model":"glm-5.2","stream":false,"messages":[{"role":"user","content":"synthetic"}]}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
			}
			recent := reqLog.Snapshot().Recent
			expected := reqlog.OutcomeSuccess
			if abnormalFinishReason(finish) {
				expected = reqlog.OutcomeStreamError
			}
			if len(recent) != 1 || recent[0].Outcome != expected || recent[0].FinishReason != finish {
				t.Fatalf("request result=%+v, want outcome=%s finish=%q", recent, expected, finish)
			}
		})
	}
}
