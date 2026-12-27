package panel

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestTaskScanAllBoundedConcurrency tasks/scan_all 与 startGrowthQueue 的扫描阶段
// 都受 taskScanConcurrency(=4) 信号量约束：10 个账号同时 in-flight 的账号数
// 不超过 4，且全部账号都能扫完。
func TestTaskScanAllBoundedConcurrency(t *testing.T) {
	fastAutoTaskSleeps(t)
	var inFlight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v2/activity/growth/tasks") {
			http.NotFound(w, r)
			return
		}
		cur := inFlight.Add(1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		_, _ = fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"tasks":[{"task_code":"chat_5","title":"对话5次","target":5,"current":3,"accept_status":"accepted"}]}}`)
	}))
	defer srv.Close()

	mkPanel := func() *Panel {
		accounts := pool.New("")
		for i := 0; i < 10; i++ {
			accounts.Add(&auth.Auth{UID: fmt.Sprintf("scan-u%d", i), Nickname: fmt.Sprintf("u%d", i), AccessToken: "at"})
		}
		client := upstream.New()
		client.HTTP = srv.Client()
		client.ChatBaseCN = srv.URL
		client.BillingBaseCN = srv.URL
		return New(Config{Pool: accounts, Upstream: client})
	}

	p := mkPanel()
	w := httptest.NewRecorder()
	r := newLoopbackRequest(http.MethodPost, "/panel/api/tasks/scan_all", nil)
	p.tasksScanAll(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("scan_all code=%d body=%s", w.Code, w.Body.String())
	}
	if got := peak.Load(); got > taskScanConcurrency {
		t.Fatalf("tasksScanAll 并发峰值 = %d，超过上限 %d", got, taskScanConcurrency)
	}
	if got := inFlight.Load(); got != 0 {
		t.Fatalf("scan_all 结束后仍有 %d 在途请求", got)
	}
	if !strings.Contains(w.Body.String(), `"uid":"scan-u9"`) {
		t.Fatal("scan_all 未覆盖全部账号")
	}

	peak.Store(0)
	p2 := mkPanel()
	started, total, _, msg, scanAccounts, _ := p2.startGrowthQueue(1, false)
	if !started || total != 10 || len(scanAccounts) != 10 {
		t.Fatalf("startGrowthQueue started=%v total=%d accounts=%d msg=%q", started, total, len(scanAccounts), msg)
	}
	if got := peak.Load(); got > taskScanConcurrency {
		t.Fatalf("startGrowthQueue 扫描并发峰值 = %d，超过上限 %d", got, taskScanConcurrency)
	}
	// 等队列执行收尾（不阻塞测试清理）。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && p2.queue().isRunning() {
		time.Sleep(10 * time.Millisecond)
	}
}
