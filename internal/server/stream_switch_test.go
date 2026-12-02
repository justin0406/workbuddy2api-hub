package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
)

// TestStreamFirstFrame6004FollowsModelFirst 同一个 6004 的两种信封必须同口径。
//
// 「HTTP 200 + 首帧 error 帧」（HeadVeto）此前只实现了 v4.1→v4 一个特例就换号，
// 不走 limit_order / model_fallback 链：流式请求会把整池烧完才失败，而同样的
// 6004 以 HTTP 429 形态到达时一次降级就能成功。本测试钉住两条路径共用
// settleModelRateLimit 后的行为。
func TestStreamFirstFrame6004FollowsModelFirst(t *testing.T) {
	errFrame := `data: {"error":{"code":6004,"message":"使用量已超出频率限制"}}` + "\n\ndata: [DONE]\n\n"
	okStream := `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}` + "\n\n" +
		`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"

	up := &switchUpstream{replies: []struct {
		status int
		body   string
	}{{200, errFrame}, {200, okStream}}}
	tr := newSwitchTracker(t, ratelimit.OrderModelFirst, []string{"m2"}, func() []ratelimit.UsageRow { return nil })
	h := newSwitchHandler(tr, up.client(), 3)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))

	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s，首帧 6004 应降级后成功", rec.Code, rec.Body)
	}
	got := up.seenModels()
	if len(got) != 2 || got[0] != "m1" || got[1] != "m2" {
		t.Fatalf("模型序列=%v want [m1 m2]（首帧 6004 必须走 model_first 降级链）", got)
	}
}

// Test6004ModelFirstKeepsSameAccount 「先换模型」的语义是**同账号**换模型（换模型
// 比换号代价小）。旧实现只 releaseHeld 后 continue，靠普通轮换重新选号：多账号池里
// 很可能落到另一个号上，降级链与 fallbackTried 的归属都会错。pinUID 保证回到原号。
func Test6004ModelFirstKeepsSameAccount(t *testing.T) {
	up := &switchUpstream{replies: []struct {
		status int
		body   string
	}{{429, rateLimit6004Body}, {200, okChatSSE}}}
	tr := newSwitchTracker(t, ratelimit.OrderModelFirst, []string{"m2"}, func() []ratelimit.UsageRow { return nil })
	h := newSwitchHandler(tr, up.client(), 3)

	rec := doFallbackChat(h, "m1")
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	up.mu.Lock()
	calls := append([]switchCall(nil), up.calls...)
	up.mu.Unlock()
	if len(calls) < 2 {
		t.Fatalf("上游调用次数=%d want >=2", len(calls))
	}
	if calls[0].auth != calls[1].auth {
		t.Fatalf("先换模型必须在同一账号上重试：%q → %q（换到了别的号）", calls[0].auth, calls[1].auth)
	}
	if calls[1].model != "m2" {
		t.Fatalf("第二个请求模型=%q want m2", calls[1].model)
	}
}
