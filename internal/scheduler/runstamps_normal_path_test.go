package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// 正常到点的一批也必须盖「今天已跑」的章：否则每次发版/崩溃重启，missedToday 都判
// 「今天的时点全过了、还没跑」，把全池签到/活跃/保活再打一轮（#P1）。
func TestNormalBatchStampsToday(t *testing.T) {
	stamp := filepath.Join(t.TempDir(), "task-runs.json")
	s := schedFor(Config{CheckinHours: []int{9}, RunStampFile: stamp, Pool: pool.New("")})
	now := time.Date(2026, 10, 20, 9, 0, 5, 0, cst.Loc) // 9 点整点刚过（正常到点）

	dispatched := s.runBatch(context.Background(), []taskKind{taskCheckin})
	if len(dispatched) != 1 || dispatched[0] != taskCheckin {
		t.Fatalf("runBatch 应返回真正派发的任务族, got %v", dispatched)
	}
	s.markRan(dispatched, now)

	// 模拟发版重启：同一份标记文件，今天不该再补跑。
	if got := New(Config{CheckinHours: []int{9}, RunStampFile: stamp}).missedToday(now); len(got) != 0 {
		t.Fatalf("正常跑过之后重启不该再补, got %v", got)
	}
	// 次日照旧补。
	if got := New(Config{CheckinHours: []int{9}, RunStampFile: stamp}).missedToday(now.AddDate(0, 0, 1)); !hasKind(got, taskCheckin) {
		t.Fatalf("次日应重新补, got %v", got)
	}
}

// 摊开时「上一批未收尾被跳过」的任务族不算派发，不能盖章（否则重启后连补跑也被吞掉）。
func TestRunBatchSkipsUndispatchedKinds(t *testing.T) {
	s := schedFor(Config{CheckinHours: []int{9}, Pool: pool.New("")})
	s.cfg.AccountSpreadMinutes = 30 // 打开摊开
	if !s.spreadEnabled() {
		t.Skip("摊开未启用（配置形态与预期不符）")
	}
	s.familyRunning[taskCheckin].Store(true)
	defer s.familyRunning[taskCheckin].Store(false)

	dispatched := s.runBatch(context.Background(), []taskKind{taskCheckin})
	if len(dispatched) != 0 {
		t.Fatalf("上一批未收尾被跳过的任务族不应算派发, got %v", dispatched)
	}
}
