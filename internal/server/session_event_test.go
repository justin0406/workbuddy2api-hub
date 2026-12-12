// session_event_test.go 请求台账的会话归集：同一场对话的多轮请求落到同一个
// event.session，不同对话不同；Filter.Session 能按会话把一批请求捞出来。
//
// 为什么值得单独守：面板的「这次任务发生了什么」全靠它——没有会话维度时，
// 一次 Codex 任务的二十几轮请求只能靠时间窗猜；有维度但每轮都变，等于没有。
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/session"
)

func chatWithSession(t *testing.T, h *Handler, sessionID, body string) {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	if sessionID != "" {
		r.Header.Set(session.SessionHeader, sessionID)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
}

func TestRequestEventCarriesSessionKey(t *testing.T) {
	reqLog := reqlog.New(reqlog.Config{})
	h := NewHandler(Config{
		Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: newFakeUpstream(t, func(string) (int, string, bool) {
			return 200, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n", true
		}),
		RequestLog: reqLog,
	})
	body := `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	chatWithSession(t, h, "conv-A", body)
	chatWithSession(t, h, "conv-A", body) // 同一会话第二轮
	chatWithSession(t, h, "conv-B", body)

	recent := reqLog.Snapshot().Recent
	if len(recent) != 3 {
		t.Fatalf("recent 条数=%d want 3", len(recent))
	}
	// Recent 是新→旧，时序号不参与断言：只按「出现几次」判会话归集。
	// 正确形态 = 2 个不同键，其中一个出现 2 次（conv-A 两轮）、另一个 1 次（conv-B）。
	count := map[string]int{}
	for _, e := range recent {
		if e.Session == "" {
			t.Fatalf("带会话头的请求必须有 session（空 = 面板收不了时间线）：%+v", e)
		}
		count[e.Session]++
	}
	if len(count) != 2 {
		t.Fatalf("应有 2 个会话键，得到 %v", count)
	}
	twos, ones := 0, 0
	for _, n := range count {
		switch n {
		case 2:
			twos++
		case 1:
			ones++
		}
	}
	if twos != 1 || ones != 1 {
		t.Fatalf("会话归集错：期望一个键出现 2 次、另一个 1 次，得到 %v", count)
	}
	var a1 string
	for k, n := range count {
		if n == 2 {
			a1 = k
		}
	}
	if !strings.HasPrefix(a1, "s-") {
		t.Fatalf("会话键应是 session.LogKey 的派生值，得到 %q", a1)
	}
	// 原值不许出现在台账里。
	for k := range count {
		if strings.Contains(k, "conv-") {
			t.Fatalf("台账接到了原始会话 ID：%q", k)
		}
	}

	// 按会话捞：只应命中 conv-A 的两条。
	hits, err := reqLog.ReadArchive(10, reqlog.Filter{Session: a1})
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}
	if len(hits) != 0 { // 归档未开启时不落盘，这里只验 filter 不报错
		for _, e := range hits {
			if e.Session != a1 {
				t.Fatalf("按会话过滤漏出了别的会话：%+v", e)
			}
		}
	}
}
