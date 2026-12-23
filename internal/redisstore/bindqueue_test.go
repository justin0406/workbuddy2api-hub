package redisstore

import (
	"testing"
	"time"
)

// 同 key 只留最后一次操作：Set→Del→Set 之后队列里只剩最后一次 Set，
// DelBind 不可能先于 SetBind 到（重启后粘性恢复到死号的根因）。
func TestBindQueueCoalescesPerKey(t *testing.T) {
	u := &Upstash{}
	u.closeOnceGuard()
	// 不启动 flusher：直接看入队结果（用零值 client，flush 也不会触网）。
	u.bindMu.Lock()
	u.bindPending = map[string]bindOp{}
	u.bindMu.Unlock()

	u.enqueueBind("k1", bindOp{uid: "a", ttl: time.Minute})
	u.enqueueBind("k1", bindOp{del: true})
	u.enqueueBind("k1", bindOp{uid: "b", ttl: time.Minute})
	u.enqueueBind("k2", bindOp{uid: "c", ttl: time.Minute})
	u.enqueueBind("k2", bindOp{del: true})

	u.bindMu.Lock()
	pending := u.bindPending
	u.bindMu.Unlock()

	if len(pending) != 2 {
		t.Fatalf("队列应按 key 去重为 2 条，实际 %d: %+v", len(pending), pending)
	}
	if op := pending["k1"]; op.del || op.uid != "b" {
		t.Fatalf("k1 应只留最后一次 Set(b)，实际 %+v", op)
	}
	if op := pending["k2"]; !op.del {
		t.Fatalf("k2 应只留最后一次 Del，实际 %+v", op)
	}

	// flush 把整批取走（client=nil 时不触网），并把 bindWG 归零。
	u.flushBinds()
	u.bindMu.Lock()
	left := len(u.bindPending)
	u.bindMu.Unlock()
	if left != 0 {
		t.Fatalf("flush 后队列应为空，实际 %d", left)
	}
	u.bindWG.Wait() // 5 次入队（3 次被合并）+ 2 条 flush：计数必须全部结清
}

// Close 必须等已入队的绑定写 flush 完（停机镜像完整性）。
func TestCloseDrainsBindQueue(t *testing.T) {
	u := &Upstash{}
	u.SetBind("k", "u", time.Minute)
	u.DelBind("k2")
	if err := u.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	done := make(chan struct{})
	go func() { u.bindWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close 返回后绑定队列仍未排空")
	}
}
