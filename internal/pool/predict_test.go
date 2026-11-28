package pool

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// 剩余配额预测降权（internal/predict）的池侧集成：
//  1. NoteQuotaCap 把撞线喂给注入的 OnQuotaCap（realm 由池内条目补齐）；
//  2. PredictDivisor 返回 >1 时选号真的改道（进抽签，不只进排序）。
//
// 结构复用 balance_window_test.go 的套路：两号完全并列，randInt64N=0 恒取权重最高者。
func TestPredictQuotaCapFeedsHookWithRealm(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "cn-1"})
	p.Add(&auth.Auth{UID: "cn-2"})
	var got struct {
		uid, model, realm string
		at, reset         time.Time
		calls             int
	}
	p.OnQuotaCap = func(uid, model, realm string, at, reset time.Time) {
		got.uid, got.model, got.realm = uid, model, realm
		got.at, got.reset = at, reset
		got.calls++
	}
	reset := time.Now().Add(3 * time.Hour)
	p.NoteQuotaCap("cn-1", "m", reset, time.Now())
	if got.calls != 1 || got.uid != "cn-1" || got.model != "m" || got.realm == "" {
		t.Fatalf("hook got %+v (want cn-1/m/realm非空, 1 call)", got)
	}
	if !got.reset.Equal(reset) {
		t.Fatalf("reset passthrough broken: %v vs %v", got.reset, reset)
	}
	// 未知账号不喂（没有选号意义）。
	p.NoteQuotaCap("ghost", "m", reset, time.Now())
	if got.calls != 1 {
		t.Fatalf("unknown uid should not reach hook, calls=%d", got.calls)
	}
	// 未注入 hook 时静默 no-op。
	p2 := New("")
	p2.NoteQuotaCap("cn-1", "m", reset, time.Now()) // 不 panic 即可
}

func TestPredictDivisorLeansOffExhaustedAccount(t *testing.T) {
	withNoPickGap(t)
	now := time.Now()
	newPool := func() *Pool {
		p := New("")
		p.SetCostExploreInterval(0)
		for _, uid := range []string{"a1", "a2"} {
			p.Add(&auth.Auth{UID: uid})
			p.SetCreditsDetailed(uid, 100, 100, 0, time.Time{}, 0)
			p.NoteModelCost(uid, "m", 0, 1) // 免费观测：两边都不进 tier 1
			p.mu.Lock()
			p.byUID[uid].lastUsed = now.Add(-2 * time.Hour)
			p.mu.Unlock()
		}
		p.randInt64N = func(int64) int64 { return 0 } // 恒取第一个候选 = 权重最高者
		return p
	}

	// 基线：无预测除数（nil）→ uid 兜底选 a1。
	if got := newPool().Pick(); got == nil || got.UID != "a1" {
		t.Fatalf("nil divisor baseline should pick a1, got %v", got)
	}

	// a1 被预测层标成「几乎烧完」（除数 4），a2 正常（除数 1）→ 改选 a2。
	p := newPool()
	p.PredictDivisor = func(uid, model string) int {
		if uid == "a1" && model == "m" {
			return 4
		}
		return 1
	}
	if got := p.PickExcludingForModel(nil, "m"); got == nil || got.UID != "a2" {
		t.Fatalf("exhausted account should lose the pick, got %v", got)
	}
	// 预测只按 (账号, 模型) 键生效：别的模型查询不受 a1 的 m 账拖累。
	p.PredictDivisor = func(uid, model string) int {
		if uid == "a1" && model == "m" {
			return 4
		}
		return 1
	}
	if got := p.PickExcludingForModel(nil, "other"); got == nil || got.UID != "a1" {
		t.Fatalf("other model should keep baseline a1, got %v", got)
	}
}
