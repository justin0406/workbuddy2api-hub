package server

import (
	"context"
	"testing"
	"time"
)

func TestNewRotateStateInitializesFields(t *testing.T) {
	s := newRotateState(4)
	if s.tried == nil || s.fallbackTried == nil {
		t.Fatal("tried/fallbackTried 必须初始化，避免调用方写 nil map")
	}
	if s.activeFallbackTried == nil {
		t.Fatal("activeFallbackTried 必须指向空 UID 的预检查表")
	}
	// 空 UID 的预检查表与 fallbackTriedFor("") 必须是同一张表。
	s.markFallbackTried("t1")
	if !s.fallbackTriedFor("")["t1"] {
		t.Fatal("activeFallbackTried 未指向空 UID 的预检查表")
	}
	if got, want := s.maxUpstreamTries, 4+rotateTryBudgetExtra; got != want {
		t.Fatalf("maxUpstreamTries=%d, want %d", got, want)
	}
	if s.upstreamTries != 0 || s.rotateStep != 0 || s.accountTries != 0 || s.accountBudgetSpent {
		t.Fatalf("新状态计数应为零值: %+v", s)
	}
}

func TestRotateStateTriedPerModel(t *testing.T) {
	s := newRotateState(4)
	s.markTried("a1", "m1")
	s.markTried("a2", "m1")
	s.markTried("a1", "m2")

	if !s.isTried("a1", "m1") || !s.isTried("a2", "m1") {
		t.Fatal("m1 上的 a1/a2 都应记为已试")
	}
	if s.isTried("a3", "m1") {
		t.Fatal("未试过的账号不应出现在 m1 的 tried 里")
	}
	if !s.isTried("a1", "m2") || s.isTried("a2", "m2") {
		t.Fatal("模型降级后新旧模型必须各用一张 tried 表")
	}

	// untry 只影响指定模型，不清别的模型。
	s.untry("a1", "m1")
	if s.isTried("a1", "m1") || !s.isTried("a2", "m1") {
		t.Fatal("untry(a1,m1) 只应移除 a1@m1，不能动到 a2@m1")
	}
	if !s.isTried("a1", "m2") {
		t.Fatal("untry(a1,m1) 不应影响 a1@m2")
	}

	// clearTried 清空所有模型（全池降级改道时重新选号）。
	s.clearTried()
	if len(s.tried) != 0 {
		t.Fatalf("clearTried 后 tried 应为空，剩余 %v", s.tried)
	}
	if s.isTried("a2", "m1") || s.isTried("a1", "m2") {
		t.Fatal("clearTried 后不应还有已试账号")
	}
}

func TestRotateStateFallbackTriedPerAccount(t *testing.T) {
	s := newRotateState(4)
	// 还没选中账号：写入空 UID 的预检查表。
	s.markFallbackTried("t0")
	if !s.fallbackTriedFor("")["t0"] {
		t.Fatal("未选号时 markFallbackTried 应记到空 UID 的预检查表")
	}

	s.setActiveAccount("a1")
	s.markFallbackTried("t1")
	if s.activeFallbackTried["t0"] {
		t.Fatal("切到 a1 后不应再看到预检查表的降级目标")
	}
	if !s.fallbackTriedFor("a1")["t1"] {
		t.Fatal("a1 的降级目标应记在 a1 自己的表里")
	}
	if len(s.fallbackTriedFor("a2")) != 0 {
		t.Fatal("a1 试过的降级目标不能污染 a2 的表")
	}

	// 切回预检查表：原来记录的 t0 还在，a1 的 t1 不在。
	s.setActiveAccount("")
	if !s.activeFallbackTried["t0"] || s.activeFallbackTried["t1"] {
		t.Fatalf("切回空 UID 预检查表后内容不对: %v", s.activeFallbackTried)
	}
	if !s.fallbackTriedFor("a1")["t1"] {
		t.Fatal("切换 active 表不应清空账号自己的历史")
	}
}

func TestRotateStatePinUIDIsOneShot(t *testing.T) {
	s := newRotateState(4)
	if got := s.takePinUID(); got != "" {
		t.Fatalf("空 pin 应返回空串，got %q", got)
	}
	s.pinUID = "a1"
	if got := s.takePinUID(); got != "a1" {
		t.Fatalf("takePinUID=%q, want a1", got)
	}
	if s.pinUID != "" || s.takePinUID() != "" {
		t.Fatal("takePinUID 必须消费即清，第二次取不到")
	}
}

func TestRotateStateParamInvalidRetryIsOneShot(t *testing.T) {
	s := newRotateState(4)
	if uid, pinned := s.takeParamInvalidRetry(); uid != "" || pinned {
		t.Fatalf("无提示时应返回 ('', false)，got (%q, %v)", uid, pinned)
	}
	s.paramInvalidRetryUID = "a2"
	if uid, pinned := s.takeParamInvalidRetry(); uid != "a2" || !pinned {
		t.Fatalf("takeParamInvalidRetry=(%q,%v), want (a2,true)", uid, pinned)
	}
	if s.paramInvalidRetryUID != "" {
		t.Fatal("takeParamInvalidRetry 必须清空字段，防止下一轮再次钉死同号")
	}
	if uid, pinned := s.takeParamInvalidRetry(); uid != "" || pinned {
		t.Fatalf("第二次取应为 ('', false)，got (%q, %v)", uid, pinned)
	}
}

func TestRotateStateAccountBudget(t *testing.T) {
	s := newRotateState(4)
	s.setAccountBudget(0)
	if s.accountBudget != 1 {
		t.Fatalf("accountBudget<=0 应钳到 1，got %d", s.accountBudget)
	}
	s.setAccountBudget(-3)
	if s.accountBudget != 1 {
		t.Fatalf("负数 accountBudget 应钳到 1，got %d", s.accountBudget)
	}
	s.setAccountBudget(3)
	if s.accountBudget != 3 {
		t.Fatalf("accountBudget=%d, want 3", s.accountBudget)
	}

	for i := 1; i <= 3; i++ {
		if got := s.bumpAccountTry(); got != i {
			t.Fatalf("bumpAccountTry 第 %d 次返回 %d", i, got)
		}
		wantSpent := i >= 3
		if s.accountBudgetSpent != wantSpent {
			t.Fatalf("第 %d 次 bumpAccountTry 后 spent=%v, want %v", i, s.accountBudgetSpent, wantSpent)
		}
	}
	if s.accountTries != 3 {
		t.Fatalf("accountTries=%d, want 3", s.accountTries)
	}

	s.resetAccountTries()
	if s.accountTries != 0 || s.accountBudgetSpent {
		t.Fatalf("resetAccountTries 后应清零: tries=%d spent=%v", s.accountTries, s.accountBudgetSpent)
	}
	if s.accountBudget != 3 {
		t.Fatalf("resetAccountTries 不应改预算，got %d", s.accountBudget)
	}
}

func TestRotateStateHardGateTries(t *testing.T) {
	s := newRotateState(2)
	now := time.Now()
	s.markStart(now)
	if s.hardGateTripped(now) {
		t.Fatal("新状态不应触发硬闸")
	}
	for i := 1; i < s.maxUpstreamTries; i++ {
		s.bumpUpstreamTry()
		if s.hardGateTripped(now) {
			t.Fatalf("upstreamTries=%d 未达上限 %d，不应触发硬闸", i, s.maxUpstreamTries)
		}
	}
	s.bumpUpstreamTry()
	if s.upstreamTries != s.maxUpstreamTries {
		t.Fatalf("upstreamTries=%d, want %d", s.upstreamTries, s.maxUpstreamTries)
	}
	if !s.hardGateTripped(now) {
		t.Fatal("upstreamTries 达到 maxUpstreamTries 必须触发硬闸（>= 而非 >）")
	}
}

func TestRotateStateHardGateWallClock(t *testing.T) {
	s := newRotateState(2)
	start := time.Unix(1000, 0)
	s.markStart(start)
	if s.hardGateTripped(start.Add(rotateWallBudget - time.Nanosecond)) {
		t.Fatal("墙钟未到 rotateWallBudget 不应触发硬闸")
	}
	if !s.hardGateTripped(start.Add(rotateWallBudget)) {
		t.Fatal("墙钟达到 rotateWallBudget 必须触发硬闸（>= 而非 >）")
	}
	// 墙钟到点时即使上游尝试数还没用完也要停（或关系）。
	s2 := newRotateState(1000)
	s2.markStart(start)
	if !s2.hardGateTripped(start.Add(10 * rotateWallBudget)) {
		t.Fatal("上游尝试未到上限也应被墙钟闸门拦住")
	}
}

func TestRotateStateNextBackoffAdvancesStep(t *testing.T) {
	saved := rotateBackoffBase
	rotateBackoffBase = 0 // 测试不睡真实退避
	defer func() { rotateBackoffBase = saved }()

	s := newRotateState(2)
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		if !s.nextBackoff(ctx) {
			t.Fatalf("第 %d 次 nextBackoff 在活跃 ctx 下不应返回 false", i)
		}
		if s.rotateStep != i {
			t.Fatalf("第 %d 次 nextBackoff 后 rotateStep=%d", i, s.rotateStep)
		}
	}

	// ctx 已取消：返回 false，但退避序号仍前进（与原闭包逐字一致）。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if s.nextBackoff(canceled) {
		t.Fatal("已取消的 ctx 下 nextBackoff 应返回 false")
	}
	if s.rotateStep != 4 {
		t.Fatalf("取消后 rotateStep=%d, want 4", s.rotateStep)
	}
}
