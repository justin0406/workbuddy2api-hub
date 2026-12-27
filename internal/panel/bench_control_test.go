package panel

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

// BenchmarkRingAppendFull 日志环满环后的写入热路径（每行一次 Write）：
// 旧实现每写一行扫全环 O(n) + 满环切片搬移；现在按频道固定数组 O(1) 覆盖。
func BenchmarkRingAppendFull(b *testing.B) {
	r := NewRing(500)
	line := []byte("2026-12-27 12:00:00 chat uid=u1 model=glm-5.3 status=200 duration=120ms tokens=2300\n")
	for i := 0; i < 2000; i++ { // 多个频道都写满，进入回绕覆盖态
		_, _ = r.Write(line)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(line)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = r.Write(line)
	}
}

// BenchmarkTaskJobsPersist 任务中心一次落盘：快照（锁内）+ 排序/MarshalIndent +
// safefile.WriteKeep（含 fsync）在锁外执行。数据 = 64 个作业 × 每作业 32 条结果。
func BenchmarkTaskJobsPersist(b *testing.B) {
	m := &taskJobManager{
		path: filepath.Join(b.TempDir(), "task-jobs.json"),
		jobs: make(map[string]TaskJob, 64),
	}
	now := time.Now()
	for i := 0; i < 64; i++ {
		results := make([]map[string]any, 0, 32)
		for j := 0; j < 32; j++ {
			results = append(results, map[string]any{
				"task_code": fmt.Sprintf("task_%d", j), "title": "每日任务标题", "status": "done",
				"message": "执行完成，进度已达标", "progress_before": "0/5", "progress_after": "5/5",
			})
		}
		fin := now.Add(-time.Duration(i) * time.Minute)
		uid := fmt.Sprintf("uid-%02d", i)
		m.jobs[uid] = TaskJob{
			ID: fmt.Sprintf("job-%02d", i), UID: uid, Trigger: "manual", Status: "finished",
			StartedAt: now.Add(-time.Duration(i+1) * time.Minute), UpdatedAt: now.Add(-time.Duration(i) * time.Minute),
			FinishedAt: &fin, Completed: 32, Total: 32, Results: results,
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := m.writeJobs(m.jobsSnapshotLocked()); err != nil {
			b.Fatalf("writeJobs: %v", err)
		}
	}
}

// BenchmarkOverviewJSON30Accounts 面板 5s 轮询主路径：30 个账号的 overview 组装
// 与 JSON 序列化（含 pool.List 状态快照、model_locks、account_proxy 视图）。
func BenchmarkOverviewJSON30Accounts(b *testing.B) {
	pl := pool.New("")
	for i := 0; i < 30; i++ {
		pl.Add(&auth.Auth{
			UID: fmt.Sprintf("bench-uid-%02d", i), Nickname: fmt.Sprintf("账号%d", i),
			AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999,
		})
	}
	p := New(Config{Version: "bench", Pool: pl})
	req := httptest.NewRequest(http.MethodGet, "/panel/api/overview", nil)
	rec := httptest.NewRecorder()
	p.overview(rec, req)
	if rec.Code != http.StatusOK {
		b.Fatalf("overview code=%d body=%s", rec.Code, rec.Body.String())
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		p.overview(rec, req)
	}
}
