package server

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
)

// 真实限流事件（issue #339）：HTTP ≥400 的 6004 走完一轮后，事件表里要有一条
// upstream_6004，带上模型、上游重置时刻与结构化 requestId。
//
// 这条链路此前只有「本地台账现在锁了什么」——模型被锁之后没人能回答「什么时候、
// 因为哪一次请求、上游还是本地规则锁的」。
func TestUpstream6004RecordsLimitEvent(t *testing.T) {
	tr := newEventTracker(t)
	h := newEventHandler(t, tr)
	up := &modelAwareUpstream{reply: []struct {
		status int
		body   string
	}{{429, `{"code":6004,"msg":"该模型使用量超限，将在 ` +
		time.Now().Add(2*time.Hour).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05") +
		` 重置","requestId":"req-abc"}`}}}
	h.cfg.Upstream = up.client()

	body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))

	evs := tr.Events()
	if len(evs) == 0 {
		t.Fatal("6004 没有记录限流事件")
	}
	e := evs[0]
	if e.Source != ratelimit.LimitSourceUpstream6004 || e.UpstreamCode != 6004 {
		t.Fatalf("source/code = %s/%d，want upstream_6004/6004", e.Source, e.UpstreamCode)
	}
	if e.Model != "deepseek-v4.1-flash" {
		t.Errorf("model = %q，应记本轮实际出站的模型", e.Model)
	}
	if e.RequestID != "req-abc" {
		t.Errorf("requestId = %q，应取结构化字段", e.RequestID)
	}
	if e.ResetAt.IsZero() {
		t.Error("resetAt 为空：上游给的 time 字段没被解析出来")
	}
	if !strings.Contains(e.Reason, "6004") {
		t.Errorf("reason 应保留上游原文: %q", e.Reason)
	}
}

// 普通 429（不是 6004 模型限流）也记事件，但来源标 upstream_429、code 429：
// #339 的价值就是「上游限流」与「本地规则拦」在账本里可区分，两条信封（HTTP ≥400
// 与首帧否决）口径一致。
func TestPlain429RecordsAsUpstream429(t *testing.T) {
	tr := newEventTracker(t)
	h := newEventHandler(t, tr)
	up := &modelAwareUpstream{reply: []struct {
		status int
		body   string
	}{{429, `{"code":1234,"msg":"rate limited"}`}}}
	h.cfg.Upstream = up.client()

	body := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))

	evs := tr.Events()
	if len(evs) == 0 {
		t.Fatal("普通 429 也应记一条事件（来源 upstream_429）")
	}
	if e := evs[0]; e.Source != ratelimit.LimitSourceUpstream429 || e.UpstreamCode != 429 {
		t.Fatalf("source/code = %s/%d，want upstream_429/429", e.Source, e.UpstreamCode)
	}
}

func newEventTracker(t *testing.T) *ratelimit.Tracker {
	t.Helper()
	return ratelimit.NewTracker(ratelimit.TrackerConfig{
		Path: filepath.Join(t.TempDir(), "model_limits.json"),
		Deps: ratelimit.Deps{
			Usage:    func(time.Duration) []ratelimit.UsageRow { return nil },
			Accounts: func() []ratelimit.Account { return []ratelimit.Account{{UID: "u1", Realm: "cn"}} },
			Realms:   func() []string { return []string{"cn"} },
			Rates:    func(string) map[string]string { return map[string]string{} },
			Models:   func(string) []string { return nil },
			Fallback: func() map[string]string { return nil },
			Now:      time.Now,
		},
	})
}

func newEventHandler(t *testing.T, tr *ratelimit.Tracker) *Handler {
	t.Helper()
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at-u1", ExpiresAt: 9999999999})
	return NewHandler(Config{Pool: p, MaxRotate: 1, ModelLimits: tr})
}
