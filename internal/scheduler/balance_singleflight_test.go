package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// 余额刷新单飞：已有一轮在跑时，后台 ticker / 面板手动再进来必须直接返回，
// 不能把全量刷新叠加成两轮（旧实现无重入保护）。
func TestBalanceRefreshSingleFlight(t *testing.T) {
	s := schedFor(Config{Pool: pool.New("")})
	s.balanceRunning.Store(true) // 模拟「已有一轮在跑」
	s.RunBalanceRefreshNow()     // 必须立刻返回
	if !s.balanceRunning.Load() {
		t.Fatal("占用中的单飞闸不应被本轮清掉（否则重入保护形同虚设）")
	}
	s.balanceRunning.Store(false)
}

// 余额查询并发上限：名额满了就排队，ctx 取消即放弃（不再睡死等）。
func TestBalanceFetchConcurrencyCap(t *testing.T) {
	s := schedFor(Config{Pool: pool.New("")})
	ctx := context.Background()
	for i := 0; i < balanceFetchConcurrency; i++ {
		if !s.acquireBalanceSlot(ctx) {
			t.Fatalf("第 %d 个名额应可获取", i+1)
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if s.acquireBalanceSlot(cctx) {
		t.Fatal("超过并发上限时应排队直到 ctx 取消")
	}
	s.releaseBalanceSlot()
	if !s.acquireBalanceSlot(ctx) {
		t.Fatal("释放一个名额后应可获取")
	}
}
