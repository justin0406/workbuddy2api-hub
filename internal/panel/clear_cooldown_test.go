package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// cooldownPanel 造一个只有本地池、不打上游的面板。
func cooldownPanel(t *testing.T) (*Panel, *pool.Pool) {
	t.Helper()
	p := pool.New("")
	pn := New(Config{Version: "test", Pool: p, AuthDir: t.TempDir()})
	return pn, p
}

// 面板的「清冷却」必须只清冷却域——这是它与「解冻」的唯一边界。
//
// 变异判据：把 accountClearCooldown 改成调 Pool.Revive + 恒回 cleared=true，
// 则「再点一次 cleared 应为 false」与「不存在的 uid 应 404」两条同时红——这正是
// 面板文案依赖的两个返回值，改坏了用户会看到「本来没冷却」却回「已清除」。
// 「不动禁用」那半条边界由 pool 层的 TestClearCooldownKeepsDisableReason 守住。
func TestPanelClearCooldownIsNarrow(t *testing.T) {
	pn, p := cooldownPanel(t)
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	p.CooldownSoftRate("u1", time.Minute, time.Time{}, "429 too many requests")
	p.CooldownSoftForModel("u1", time.Minute, time.Now().Add(time.Hour), "hy4-preview", "6004 limit")

	rec := httptest.NewRecorder()
	pn.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/clear_cooldown", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		OK      bool `json:"ok"`
		Cleared bool `json:"cleared"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是 JSON：%v / %s", err, rec.Body.String())
	}
	if !got.OK || !got.Cleared {
		t.Fatalf("确有冷却时应回报 cleared=true：%+v", got)
	}

	st, _ := p.Status("u1")
	if !st.Until.IsZero() || st.Cooling {
		t.Errorf("冷却应已清除：until=%v cooling=%v", st.Until, st.Cooling)
	}
	if len(st.RateLimitedModels) != 0 {
		t.Errorf("账号级冷却清掉后模型级冷却应一并清：%+v", st.RateLimitedModels)
	}

	// 再点一次：没有冷却了，cleared 必须是 false（面板据此回「本来就没有冷却」）。
	rec2 := httptest.NewRecorder()
	pn.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/clear_cooldown", nil))
	if err := json.Unmarshal(rec2.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是 JSON：%v", err)
	}
	if got.Cleared {
		t.Error("无冷却时 cleared 应为 false")
	}

	// 不存在的号要 404 而不是 200 ok——脚本按状态码判断时才不会误以为清成功了。
	rec3 := httptest.NewRecorder()
	pn.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/nope/clear_cooldown", nil))
	if rec3.Code != http.StatusNotFound {
		t.Errorf("不存在的 uid 应 404，实际 %d", rec3.Code)
	}
}

// 只清模型级：账号级冷却必须留着，且返回清掉的条数。
func TestPanelClearModelCooldownsCounts(t *testing.T) {
	pn, p := cooldownPanel(t)
	p.Add(&auth.Auth{UID: "u1"})
	p.Cooldown("u1", pool.CoolSoft, 10*time.Minute, "429 too many requests")
	p.CooldownSoftForModel("u1", time.Minute, time.Now().Add(time.Hour), "m-a", "6004 limit")

	rec := httptest.NewRecorder()
	pn.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/clear_model_cooldowns", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
	var got struct {
		Cleared int `json:"cleared"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是 JSON：%v", err)
	}
	if got.Cleared < 1 {
		t.Fatalf("应清掉至少 1 条模型级冷却，实际 %d", got.Cleared)
	}
	st, _ := p.Status("u1")
	if len(st.RateLimitedModels) != 0 {
		t.Errorf("模型级冷却应清空：%+v", st.RateLimitedModels)
	}
	if st.Until.IsZero() {
		t.Error("账号级冷却不该被清——那是 clear_cooldown 的职责")
	}
}

// 免冷却开关的 HTTP 口径：{on:true} 打开并清掉已生效软冷却，{on:false} 关闭，
// 坏 body 400、未知 uid 404——面板按状态码区分「成功」与「号不存在」。
func TestPanelNoCooldownToggle(t *testing.T) {
	pn, p := cooldownPanel(t)
	p.Add(&auth.Auth{UID: "u1"})
	p.CooldownSoftRate("u1", time.Minute, time.Time{}, "429 too many requests")

	rec := httptest.NewRecorder()
	pn.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/no_cooldown", strings.NewReader(`{"on":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		NoCooldown bool `json:"no_cooldown"`
		Cleared    bool `json:"cleared"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是 JSON：%v", err)
	}
	if !got.NoCooldown || !got.Cleared {
		t.Fatalf("应回报 {no_cooldown:true, cleared:true}：%+v", got)
	}
	if st, _ := p.Status("u1"); !st.NoCooldown || !st.Until.IsZero() {
		t.Errorf("应已开启且清掉旧冷却：no_cooldown=%v until=%v", st.NoCooldown, st.Until)
	}

	// 关闭：不再豁免，但不主动补罚。
	rec2 := httptest.NewRecorder()
	pn.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/no_cooldown", strings.NewReader(`{"on":false}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("关闭状态码 %d", rec2.Code)
	}
	if st, _ := p.Status("u1"); st.NoCooldown {
		t.Error("应已关闭")
	}

	// 坏 body → 400（不能静默当 false 处理：运维会以为开了）。
	rec3 := httptest.NewRecorder()
	pn.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/no_cooldown", strings.NewReader(`{`)))
	if rec3.Code != http.StatusBadRequest {
		t.Errorf("坏 body 应 400，实际 %d", rec3.Code)
	}

	// 未知 uid → 404。
	rec4 := httptest.NewRecorder()
	pn.ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/nope/no_cooldown", strings.NewReader(`{"on":true}`)))
	if rec4.Code != http.StatusNotFound {
		t.Errorf("未知 uid 应 404，实际 %d", rec4.Code)
	}
}
