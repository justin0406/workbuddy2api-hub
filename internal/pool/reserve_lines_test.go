// 保留积分两道阈值在 /status 上的可见性。
//
// 为什么需要：reserve_blocked 原名看起来像「停牌」，实际按**软线**判（只停新会话，
// 粘性续轮照跑）。运维在面板上看到「保留积分」标签时无从判断这个号是彻底不能用了
// 还是还能接续轮，只能翻 config 手算。这里把两道生效阈值和两个判据一起透出。
package pool

import (
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// TestStatusExposesReserveLines 两档阈值与两个判定一起出现，且口径互不颠倒。
func TestStatusExposesReserveLines(t *testing.T) {
	p := New("")
	p.SetReserveCredits(100)      // 硬线
	p.SetReserveCreditsSoft(1000) // 软线（比硬线高：先停新会话，再彻底停）
	e := &auth.Auth{UID: "u1"}
	auth.BackfillRealmFor(e, "global")
	p.Add(e)
	p.SetCredits("u1", 400, 5000) // 400：低于软线 1000、高于硬线 100

	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("账号应存在")
	}
	if !st.ReserveBlocked {
		t.Fatal("400 <= 软线 1000：应已停新会话（ReserveBlocked）")
	}
	if st.ReserveHardBlocked {
		t.Fatal("400 > 硬线 100：还能接粘性续轮，不该判彻底停牌")
	}
	if st.ReserveCredits != 100 || st.ReserveCreditsSoft != 1000 {
		t.Fatalf("生效阈值应为 100/1000，got %d/%d", st.ReserveCredits, st.ReserveCreditsSoft)
	}

	// 烧到硬线以下：两档同时亮。
	p.SetCredits("u1", 90, 5000)
	st, _ = p.Status("u1")
	if !st.ReserveBlocked || !st.ReserveHardBlocked {
		t.Fatalf("90 <= 硬线 100：两档都应亮，got blocked=%v hard=%v",
			st.ReserveBlocked, st.ReserveHardBlocked)
	}

	// 充值回来：两档同时灭。
	p.SetCredits("u1", 2000, 5000)
	st, _ = p.Status("u1")
	if st.ReserveBlocked || st.ReserveHardBlocked {
		t.Fatalf("2000 > 软线 1000：两档都应灭，got blocked=%v hard=%v",
			st.ReserveBlocked, st.ReserveHardBlocked)
	}
}

// TestStatusReserveLinesFollowUIDOverride 账号级覆盖压过全局软线：
// 配了 reserve_credits_by_uid 的号「要烧到底」，软线不得把它挡回来——
// 两档都等于覆盖值，且该值 <= 硬线时软线不再高于硬线。
func TestStatusReserveLinesFollowUIDOverride(t *testing.T) {
	p := New("")
	p.SetReserveCredits(500)
	p.SetReserveCreditsSoft(1000)
	p.SetReserveCreditsByUID(map[string]int64{"burner": 0}) // 清仓号：允许烧到 0
	e := &auth.Auth{UID: "burner"}
	auth.BackfillRealmFor(e, "global")
	p.Add(e)
	p.SetCredits("burner", 1, 5000)

	st, ok := p.Status("burner")
	if !ok {
		t.Fatal("账号应存在")
	}
	if st.ReserveCredits != 0 || st.ReserveCreditsSoft != 0 {
		t.Fatalf("uid 覆盖 0 应压过全局 500/1000，got %d/%d", st.ReserveCredits, st.ReserveCreditsSoft)
	}
	if st.ReserveBlocked || st.ReserveHardBlocked {
		t.Fatalf("阈值为 0 = 不保留，两档都不该亮，got blocked=%v hard=%v",
			st.ReserveBlocked, st.ReserveHardBlocked)
	}
}

// TestStatusReserveLinesUnknownBalance 余额未知（credits_total = 0）不判停牌：
// 未知不等于没钱，按未知放行是既有口径，面板也不该画出线来。
func TestStatusReserveLinesUnknownBalance(t *testing.T) {
	p := New("")
	p.SetReserveCredits(1000)
	e := &auth.Auth{UID: "unknown"}
	auth.BackfillRealmFor(e, "global")
	p.Add(e)

	st, _ := p.Status("unknown")
	if st.ReserveBlocked || st.ReserveHardBlocked {
		t.Fatal("余额未知时不该判停牌")
	}
	if st.ReserveCredits != 1000 || st.ReserveCreditsSoft != 1000 {
		t.Fatalf("软线未配置时应回落到硬线，got %d/%d", st.ReserveCredits, st.ReserveCreditsSoft)
	}
}
