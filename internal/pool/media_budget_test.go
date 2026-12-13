// 媒体派发的保留线保护：图片/视频单次成本远大于聊天，光看「当前余额 vs 阈值」
// 不够——余额 150、保留 100 的账号接一条 128 分的视频，一次就落到 22，之后 chat
// 被硬线整号摘掉。这里守三件事：
//  1. 有样本时按「余额 - 预估 >= 保留线」判，越线就不派；
//  2. 没样本（首次调用）/余额未知/免费模型/没配保留线时放行；
//  3. 峰值只升不降，且不吃亚积分余量（1 次 0.1 分不会被舍成 0）。
package pool

import (
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

func mediaTestPool(t *testing.T) *Pool {
	t.Helper()
	p := New("")
	p.SetReserveCredits(100)
	e := &auth.Auth{UID: "u1"}
	auth.BackfillRealmFor(e, "global")
	p.Add(e)
	p.SetCredits("u1", 150, 5000)
	return p
}

func TestMediaBudgetBlocksCostThatBreachesReserve(t *testing.T) {
	p := mediaTestPool(t)
	ok, why := p.MediaBudgetOK("u1", "kling-v2", 128)
	if ok {
		t.Fatal("150 - 128 = 22 < 保留线 100，应拦")
	}
	if why == "" {
		t.Fatal("拦截必须带理由（面板/日志要能解释为什么没派）")
	}
	// 恰好落在线上：150 - 50 = 100，不越线，放行。
	if ok, _ := p.MediaBudgetOK("u1", "kling-v2", 50); !ok {
		t.Fatal("150 - 50 = 100 恰好在保留线上，应放行")
	}
	if ok, _ := p.MediaBudgetOK("u1", "kling-v2", 50.01); ok {
		t.Fatal("越线 0.01 也要拦（线上不是缓冲）")
	}
}

func TestMediaBudgetAllowsWhenNoEstimateOrNoReserve(t *testing.T) {
	p := mediaTestPool(t)
	if ok, _ := p.MediaBudgetOK("u1", "kling-v2", 0); !ok {
		t.Fatal("没有样本（预估 0）应放行")
	}
	if ok, _ := p.MediaBudgetOK("nobody", "kling-v2", 128); !ok {
		t.Fatal("未知账号由选号判，预算不该拦")
	}

	// 没配保留线：烧到 0 也不管。
	q := New("")
	e := &auth.Auth{UID: "u2"}
	auth.BackfillRealmFor(e, "global")
	q.Add(e)
	q.SetCredits("u2", 150, 5000)
	if ok, _ := q.MediaBudgetOK("u2", "kling-v2", 128); !ok {
		t.Fatal("reserve=0 时应放行")
	}

	// 余额未知（0）：与 chat 侧「余额未知不拦」同一口径。
	r := New("")
	r.SetReserveCredits(100)
	e2 := &auth.Auth{UID: "u3"}
	auth.BackfillRealmFor(e2, "global")
	r.Add(e2)
	if ok, _ := r.MediaBudgetOK("u3", "kling-v2", 128); !ok {
		t.Fatal("余额未知时应放行")
	}
}

func TestMediaPeakKeepsMaxObserved(t *testing.T) {
	p := mediaTestPool(t)
	if got := p.MediaPeak("u1", "kling-v2"); got != 0 {
		t.Fatalf("没样本应为 0，got %v", got)
	}
	p.NoteMediaSpend("u1", "kling-v2", 57.14)
	p.NoteMediaSpend("u1", "kling-v2", 128)
	p.NoteMediaSpend("u1", "kling-v2", 40) // 更便宜的一次不能把上界拉低
	if got := p.MediaPeak("u1", "kling-v2"); got != 128 {
		t.Fatalf("峰值应为 128，got %v", got)
	}
	if got := p.MediaPeak("u1", "hunyuan-image-alpha"); got != 0 {
		t.Fatalf("不同模型各自计数，got %v", got)
	}
	// 非法值不落库（NaN/Inf/负数会把比较写坏）。
	p.NoteMediaSpend("u1", "kling-v2", 0)
	if got := p.MediaPeak("u1", "kling-v2"); got != 128 {
		t.Fatalf("0 分消耗不该覆盖峰值，got %v", got)
	}
}

// 免费模型豁免：与 reserve_blocked 的 modelFree 口径一致，免费档不该被预算拦。
func TestMediaBudgetExemptsFreeModel(t *testing.T) {
	p := mediaTestPool(t)
	p.SetModelRateOf(rates(map[string]map[string]string{"global": {"free-image": "0.00"}}))
	if ok, why := p.MediaBudgetOK("u1", "free-image", 128); !ok {
		t.Fatalf("免费模型应豁免，got %v", why)
	}
}
