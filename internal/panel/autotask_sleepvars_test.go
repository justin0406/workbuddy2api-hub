package panel

import (
	"testing"
	"time"
)

// fastAutoTaskSleeps 把自动任务的重试/节流等待压到 0（测试用）。
// 断言只看调用次数/结果状态/顺序，不依赖真实等待；需要验证节流的用例
// （如 TestRunAutoAllUniformGapBetweenItems）自行设置 reportGap，不调本函数。
func fastAutoTaskSleeps(t *testing.T) {
	t.Helper()
	oldReport, oldPoll, oldMP, oldMPChat := reportGap, claimPollGap, mpActionGap, mpChatEventGap
	oldAppearance, oldTemplate, oldSummon := appearanceThemeGap, templateUseGap, expertSummonGap
	reportGap, claimPollGap, mpActionGap, mpChatEventGap = 0, 0, 0, 0
	appearanceThemeGap, templateUseGap, expertSummonGap = 0, 0, 0
	t.Cleanup(func() {
		reportGap, claimPollGap, mpActionGap, mpChatEventGap = oldReport, oldPoll, oldMP, oldMPChat
		appearanceThemeGap, templateUseGap, expertSummonGap = oldAppearance, oldTemplate, oldSummon
	})
}

var _ = time.Second
