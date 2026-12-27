package server

import "testing"

// attemptAction 枚举：只有零值 actionConsumeSlot 消耗 MaxRotate 槽位，其余动作与
// 旧 `i--; continue`（净不推进 i）逐字等价。
func TestAttemptActionSlotConsumption(t *testing.T) {
	cases := []struct {
		name     string
		action   attemptAction
		consumes bool
	}{
		{"普通一轮（完成/失败换号）", actionConsumeSlot, true},
		{"同号修复/抢救重试（11153/11133/rescue）", actionNextSameAcct, false},
		{"换号（account-first 6004）", actionNextAcct, false},
		{"换模型（无号降级/链尾回原模型/全池改道）", actionNextModel, false},
		{"等资源（busy-wait/slot-wait/queue-wait）", actionWaitAndRetry, false},
		{"终止轮转", actionStop, false},
	}
	for _, c := range cases {
		if got := c.action.consumesSlot(); got != c.consumes {
			t.Errorf("%s: consumesSlot=%v want %v", c.name, got, c.consumes)
		}
	}
}

// rotationCursor 驱动语义：非消费动作等价旧 i--（slots 不前进），消费动作推进；
// 终止条件仍是 slots < max（与旧 for i < MaxRotate 一致）。
func TestRotationCursorStepSemantics(t *testing.T) {
	cur := newRotationCursor(3)
	type step struct {
		act  attemptAction
		want int
	}
	steps := []step{
		{actionConsumeSlot, 1},
		{actionNextModel, 1},
		{actionWaitAndRetry, 1},
		{actionNextSameAcct, 1},
		{actionNextAcct, 1},
		{actionConsumeSlot, 2},
		{actionNextSameAcct, 2},
		{actionConsumeSlot, 3},
	}
	for i, s := range steps {
		if !cur.more() {
			t.Fatalf("step %d: 不应提前终止", i)
		}
		cur.action = s.act
		cur.step()
		if cur.slots != s.want {
			t.Fatalf("step %d act=%d: slots=%d want %d", i, s.act, cur.slots, s.want)
		}
	}
	if cur.more() {
		t.Fatal("slots 达到 max 后循环应结束")
	}
}

// 15 类轮转重试形态归一到 4 类非消费动作（覆盖旧 15 处 i-- 的全部意图分组）。
func TestRotationCursorAllRetryFormsKeepBudget(t *testing.T) {
	forms := []attemptAction{
		actionNextModel, actionNextModel, actionNextModel, // 无号降级 / model_fallback / 链尾回原模型
		actionWaitAndRetry, actionWaitAndRetry, actionWaitAndRetry, // 14003 busy / slot-wait / 6020 queue
		actionNextSameAcct, actionNextSameAcct, // 11153 / 11133
		actionNextModel, actionNextSameAcct, // HTTP 6004 settle / content_blocked rescue
		actionNextModel,                                   // 6004 v4.1→v4 全池改道
		actionNextSameAcct,                                // 首帧否决 content_blocked rescue
		actionNextModel, actionNextModel, actionNextModel, // 首帧否决 / 伪流 / 同步 errframe 的 6004 settle
	}
	if len(forms) != 15 {
		t.Fatalf("应覆盖 15 处旧 i-- 形态, got %d", len(forms))
	}
	for i, act := range forms {
		if act.consumesSlot() {
			t.Errorf("形态 %d (%v) 不应消耗 MaxRotate 槽位", i, act)
		}
	}
	// 全部非消费形态串行执行：整个序列不消耗槽位，硬闸（upstreamTries）仍独立裁决。
	cur := newRotationCursor(1)
	for _, act := range forms {
		cur.action = act
		cur.step()
	}
	if cur.slots != 0 || !cur.more() {
		t.Fatalf("非消费动作序列不应推进槽位: slots=%d", cur.slots)
	}
}
