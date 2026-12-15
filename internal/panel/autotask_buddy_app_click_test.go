package panel

import (
	"reflect"
	"testing"
)

// TestBuddyAppClickRegistered 钉住新任务码 Buddy_APP_Click（「体验发现应用」，
// 2026-12-15 上线，buddyapp 五连 → +50 分 +5 能量）必须在 autoActions 里登记，
// 且与 Buddy_App 共用 runBuddyApp——否则面板能扫到、达标时只能补领，不会自动跑事件链。
//
// 前后端键集合一致由 TestAutoActionsSyncWithFrontend 覆盖，这里只管后端登记与共用动作。
func TestBuddyAppClickRegistered(t *testing.T) {
	act := autoActionFor("Buddy_APP_Click")
	if act == nil {
		t.Fatal("autoActions 里没有 Buddy_APP_Click —— 任务中心不会自动跑 buddyapp 五连")
	}
	if act.run == nil {
		t.Fatal("Buddy_APP_Click 没有 run 动作")
	}
	if act.ClaimOnly {
		t.Fatal("Buddy_APP_Click 退化成只领奖动作")
	}
	// 与 Buddy_App 共用同一实现：两个码判据是同一组事件，换实现等于另起一套未实测链路。
	base := autoActionFor("Buddy_App")
	if base == nil {
		t.Fatal("Buddy_App 不在 autoActions 里，测试失去意义")
	}
	if reflect.ValueOf(act.run).Pointer() != reflect.ValueOf(base.run).Pointer() {
		t.Fatal("Buddy_APP_Click 没有复用 Buddy_App 的 runBuddyApp")
	}
}
