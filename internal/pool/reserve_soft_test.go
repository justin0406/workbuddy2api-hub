package pool

import (
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// TestReserveSoftStopsNewSessionsOnly 软线只停新会话：余额跌破软线时 Pick（新会话）
// 选不到它，但粘性命中（PickByUID / PickByUIDForModel，= 已绑定在该号上的会话）仍
// 可用——上游前缀缓存按账号算，临界点换号等于整段重算。
func TestReserveSoftStopsNewSessionsOnly(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetCredits("a", 50, 500) // 已知余额 50
	p.SetReserveCredits(10)    // 硬线 10
	p.SetReserveCreditsSoft(100)

	if got := p.Pick(); got != nil {
		t.Fatalf("跌破软线不该接新会话，选出 %+v", got)
	}
	if got := p.PickByUID("a"); got == nil {
		t.Fatal("已绑定的会话仍应可用（软线只停新会话）")
	}
	if got := p.PickByUIDForModel("a", "glm-5.2"); got == nil {
		t.Fatal("已绑定的会话仍应可用（PickByUIDForModel 同口径）")
	}
	// 跌破硬线 → 连已绑定的会话也换号。
	p.SetCredits("a", 10, 500)
	if got := p.PickByUID("a"); got != nil {
		t.Fatalf("跌破硬线连已绑定会话也该换号，选出 %+v", got)
	}
}

// TestReserveSoftZeroKeepsOldBehavior 软线 0（缺省）= 关闭：新旧会话都按硬线判，
// 与旧版逐字一致。
func TestReserveSoftZeroKeepsOldBehavior(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetCredits("a", 50, 500)
	p.SetReserveCredits(10)

	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("软线关闭时余额高于硬线应可接单: %+v", got)
	}
	if got := p.PickByUID("a"); got == nil {
		t.Fatal("粘性命中应可用")
	}
}

// TestReserveSoftLowerThanHardFallsBackToHard 软线配得比硬线低时不放宽：按 max(软,硬)
// 判，否则「软线 5、硬线 100」会把硬线悄悄改小。
func TestReserveSoftLowerThanHardFallsBackToHard(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetCredits("a", 50, 500)
	p.SetReserveCredits(100)
	p.SetReserveCreditsSoft(5)

	if got := p.Pick(); got != nil {
		t.Fatalf("软线低于硬线时按硬线判，不该接单，选出 %+v", got)
	}
}

// TestReserveByUIDOverridesSoft 账号级覆盖优先于软线：配了 reserve_credits_by_uid
// 的号（含 0 = 允许烧到 0 的「清仓号」）照旧烧到底，不被软线挡回来。
func TestReserveByUIDOverridesSoft(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "burn"})
	p.Add(&auth.Auth{UID: "keep"})
	p.SetCredits("burn", 50, 500)
	p.SetCredits("keep", 50, 500)
	p.SetReserveCredits(10)
	p.SetReserveCreditsSoft(100)
	p.SetReserveCreditsByUID(map[string]int64{"burn": 0})

	for i := 0; i < 10; i++ {
		got := p.Pick()
		if got == nil || got.UID != "burn" {
			t.Fatalf("清仓号应照旧接单（软线不该挡），选出 %+v", got)
		}
	}
	if st, _ := p.Status("burn"); st.ReserveBlocked {
		t.Fatal("清仓号不该被判保留积分停牌")
	}
	if st, _ := p.Status("keep"); !st.ReserveBlocked {
		t.Fatal("未覆盖的号跌破软线应停牌")
	}
}

// TestReserveByUIDNegativeActsLikeZero 负数与 0 同效（「允许烧到 0」）：归零在
// config 层做，pool 这层判据是 t > 0，负数自然落到「关闭」分支，不会把清仓号拦掉。
func TestReserveByUIDNegativeActsLikeZero(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "a"})
	p.SetCredits("a", 50, 500)
	p.SetReserveCredits(10)
	p.SetReserveCreditsSoft(100)
	p.SetReserveCreditsByUID(map[string]int64{"a": -3})

	if got := p.Pick(); got == nil || got.UID != "a" {
		t.Fatalf("负值归零后应视为清仓号可接单: %+v", got)
	}
}
