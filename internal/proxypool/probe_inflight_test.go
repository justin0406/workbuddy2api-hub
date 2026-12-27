package proxypool

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 同一节点已在探测中时，Probe / CheckAll 必须跳过而不是叠加第二个健康请求；
// 原抖动用例靠轮询 CheckAll 间接触发这条路径，这里用可控闸门直接锁定语义。
func TestCheckAllSkipsInFlightNode(t *testing.T) {
	var calls atomic.Int64
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			w.WriteHeader(200)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	m := testManager(t, "")
	id := addProxy(t, m, srv.URL)

	firstDone := make(chan struct{})
	go func() { _ = m.Probe(context.Background(), id); close(firstDone) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		releaseFn()
		t.Fatal("首个探测未到达健康端点")
	}

	secondDone := make(chan error, 1)
	go func() { secondDone <- m.Probe(context.Background(), id) }()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("在途节点的重复 Probe 应直接返回 nil，实得 %v", err)
		}
	case <-time.After(3 * time.Second):
		releaseFn()
		t.Fatal("重复 Probe 阻塞，未跳过在途节点")
	}

	checkDone := make(chan struct{})
	go func() { m.CheckAll(context.Background()); close(checkDone) }()
	select {
	case <-checkDone:
	case <-time.After(3 * time.Second):
		releaseFn()
		t.Fatal("CheckAll 阻塞，未跳过在途节点")
	}
	if got := calls.Load(); got != 1 {
		releaseFn()
		t.Fatalf("在途节点被重复探测 %d 次，want 1", got)
	}

	releaseFn()
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("首个探测未结束")
	}
	if got := m.Snapshot().Proxies[0].Status; got != "healthy" {
		t.Fatalf("首个探测完成后 status = %q, want healthy", got)
	}
}
