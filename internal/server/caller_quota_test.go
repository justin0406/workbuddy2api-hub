package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// 模型白名单的三条匹配规则。这是最容易配错的地方：写成 cn:xxx 却用 global 号调，
// 或者拿裸名配置、以为只对 cn 生效。
func TestCallerAllowsModel(t *testing.T) {
	g := newCallerGates([]CallerLimit{
		{Name: "prefix", Key: "k1", AllowedModels: []string{"cn:deepseek-v4-flash", " global:glm-5.3-flash "}},
		{Name: "bare", Key: "k2", AllowedModels: []string{"deepseek-v4-flash"}},
		{Name: "open", Key: "k3"},
		{Name: "odd", Key: "k4", AllowedModels: []string{"vendor:model-x"}},
	})
	for _, tc := range []struct {
		caller, realm, bare string
		want                bool
	}{
		{"prefix", "cn", "deepseek-v4-flash", true},
		{"prefix", "global", "deepseek-v4-flash", false}, // cn: 前缀不能跨域
		{"prefix", "global", "glm-5.3-flash", true},      // 条目首尾空白被归一
		{"prefix", "cn", "glm-5.3-flash", false},
		{"bare", "cn", "deepseek-v4-flash", true}, // 裸名两域都算
		{"bare", "global", "deepseek-v4-flash", true},
		{"bare", "cn", "glm-5.3-flash", false},
		{"open", "cn", "anything", true},      // 未配白名单 = 不限
		{"odd", "cn", "vendor:model-x", true}, // 未知前缀当裸名
		{"odd", "cn", "model-x", false},
		{"", "cn", "anything", true}, // 全局 key 不在表里 → 放行
	} {
		if got := g.allowsModel(tc.caller, tc.realm, tc.bare); got != tc.want {
			t.Errorf("allowsModel(%q,%q,%q) = %v, want %v", tc.caller, tc.realm, tc.bare, got, tc.want)
		}
	}
	if !(*callerGates)(nil).allowsModel("x", "cn", "m") {
		t.Fatal("nil gates 必须放行")
	}
}

// 额度：used 到线即拒、给次日零点、observed=false 不记、热重载不抹当日用量。
func TestCallerCreditQuota(t *testing.T) {
	g := newCallerGates([]CallerLimit{
		{Name: "a", Key: "ka", DailyCreditLimit: 10},
		{Name: "b", Key: "kb"}, // 0 = 不限
	})
	// 缺失 credit（observed=false）不记账：缺失不等于 0，记 0 会让额度永远用不完。
	g.addCredit("a", 5, false)
	if used, _, _ := g.by["a"].creditSnapshot(); used != 0 {
		t.Fatalf("observed=false 不该记账，used=%v", used)
	}
	g.addCredit("a", 6, true)
	if err := g.checkCredit("a"); err != nil {
		t.Fatalf("6/10 还没到线，不该拒: %v", err)
	}
	g.addCredit("a", 4, true) // 正好 10
	ge, ok := g.checkCredit("a").(*callerGateError)
	if !ok {
		t.Fatal("用满 10 应当拒绝")
	}
	if ge.reason != "key_quota_exceeded" || ge.retry == "" {
		t.Fatalf("拒绝原因/Retry-After 不对: %+v", ge)
	}
	// b 不限：无论用多少都放行。
	g.addCredit("b", 1e6, true)
	if err := g.checkCredit("b"); err != nil {
		t.Fatalf("limit=0 应当不限: %v", err)
	}
	// 全局 key（空名字）不归任何额度。
	g.addCredit("", 1e6, true)
	if err := g.checkCredit(""); err != nil {
		t.Fatalf("全局 key 不该受限: %v", err)
	}

	// 热重载保留当日用量（改阈值不能顺手把今天的账抹掉，那等于一键解封）。
	g.replace([]CallerLimit{{Name: "a", Key: "ka", DailyCreditLimit: 100}})
	if used, _, _ := g.by["a"].creditSnapshot(); used != 10 {
		t.Fatalf("replace 抹掉了当日用量: used=%v", used)
	}
	if err := g.checkCredit("a"); err != nil {
		t.Fatalf("上限抬到 100 后不该再拒: %v", err)
	}
}

// 跨日清零：模拟昨天用满，把 day 拨回去，roll 后必须归零。
func TestCallerCreditRollsAtCSTMidnight(t *testing.T) {
	g := newCallerGates([]CallerLimit{{Name: "a", Key: "ka", DailyCreditLimit: 1}})
	g.addCredit("a", 1, true)
	if g.checkCredit("a") == nil {
		t.Fatal("应当已用满")
	}
	g.by["a"].mu.Lock()
	g.by["a"].day = "2000-01-01"
	g.by["a"].mu.Unlock()
	if err := g.checkCredit("a"); err != nil {
		t.Fatalf("跨日后应清零: %v", err)
	}
	st := g.stats()[0]
	if st.CreditUsed != 0 || st.CreditRejected != 0 || st.DailyCreditLimit != 1 {
		t.Fatalf("跨日后统计不对: %+v", st)
	}
}

// 额度拒绝要写进 ctx 之外的 HTTP 形状：429 + Retry-After 秒数，且必须退掉预留，
// 否则闸关后再开时 pending 里挂着幽灵请求。
func TestAdmitBudgetRejectsOnPerKeyQuota(t *testing.T) {
	h := &Handler{callers: newCallerGates([]CallerLimit{{Name: "a", Key: "ka", DailyCreditLimit: 1}})}
	h.budget = newDailyBudget(100)
	h.callers.addCredit("a", 1, true)

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r = r.WithContext(context.WithValue(context.Background(), callerNameKey{}, "a"))
	w := httptest.NewRecorder()
	tk, ok := h.admitBudget(w, r)
	if ok || tk != nil {
		t.Fatal("额度用尽必须拒绝")
	}
	if w.Code != 429 {
		t.Fatalf("code=%d", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("缺 Retry-After")
	}
	if pending, _ := h.budget.budgetInflight(); pending != 0 {
		t.Fatalf("预留没退干净: pending=%v", pending)
	}

	// 全局 key（无 caller）照样放行，额度不拦它。
	w2 := httptest.NewRecorder()
	t2, ok2 := h.admitBudget(w2, httptest.NewRequest("POST", "/v1/chat/completions", nil))
	if !ok2 {
		t.Fatal("全局 key 不该被 per-key 额度拦")
	}
	h.budget.settle(t2, 0, false)
}

// 端到端：具名 key 点名白名单外的模型 → 403 且不打上游；白名单内照常 200；
// 全局 api_key 不受这条闸约束（它没有「这个 key 能看什么」的概念）。
func TestCallerModelAllowlistEndToEnd(t *testing.T) {
	resetDynamicModelsCache()
	var chatBodies []string
	up := newCatalogChatUpstream(t, &chatBodies)
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}),
		Upstream: up,
		APIKey:   "global-key",
		Callers: []CallerLimit{{
			Name: "team-a", Key: "key-a",
			AllowedModels: []string{"glm-5.2"},
		}},
	})

	post := func(key, model string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := post("key-a", "kimi-k3-1"); rec.Code != 403 {
		t.Fatalf("白名单外应 403，实际 %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(post("key-a", "kimi-k3-1").Body.String(), "model_not_allowed") {
		t.Fatal("错误码应为 model_not_allowed")
	}
	if len(chatBodies) != 0 {
		t.Fatalf("被拒的请求不该打到上游：%v", chatBodies)
	}
	if rec := post("key-a", "glm-5.2"); rec.Code != 200 {
		t.Fatalf("白名单内应放行，实际 %d %s", rec.Code, rec.Body)
	}
	if rec := post("global-key", "kimi-k3-1"); rec.Code != 200 {
		t.Fatalf("全局 key 不受 per-key 白名单约束，实际 %d %s", rec.Code, rec.Body)
	}
}
