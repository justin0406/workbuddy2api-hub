package main

import (
	"context"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// TestAuthAuditFirstTickLogsAndExits 审计循环必须立刻对一次快照，而不是等满 5 分钟
// ——重启后运维要在启动日志里就看到「8 个号 RT 已死」。这里只验证「首轮能进、ctx
// 取消能退出」，不验证推送（mon 传 nil，Notify 分支由 authAudit 内部兜底）。
func TestAuthAuditFirstTickLogsAndExits(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "dead"})
	p.Disable("dead", "12153 session dead")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		authAudit(ctx, p, nil)
		close(done)
	}()
	// 首轮应立即执行完（无 5 分钟等待），随后卡在 ticker 上。
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 authAudit 未退出")
	}
}

// TestAuthAuditSurvivesEmptyPool 空池也要能跑（AuthSummary 零值，差分不 panic）。
func TestAuthAuditSurvivesEmptyPool(t *testing.T) {
	p := pool.New("")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		authAudit(ctx, p, nil)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("空池下 authAudit 未退出")
	}
}
