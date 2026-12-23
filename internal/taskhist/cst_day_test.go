package taskhist

import (
	"os"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// 切日必须按 CST：UTC 容器里按宿主时区切会让面板「今天」与调度/补跑口径错位 8 小时。
func TestRecordCutsDayByCST(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir, 30, 100)
	if s == nil {
		t.Fatal("Open nil")
	}
	defer s.Close()

	// 2026-10-20 17:30 UTC = 2026-10-21 01:30 CST：宿主时区（UTC）会切到 10-20。
	now := time.Date(2026, 10, 20, 17, 30, 0, 0, time.UTC)
	s.mu.Lock()
	err := s.recordLocked(Entry{UID: "u", Task: TaskCheckin, Status: StatusOK, OK: true}, now)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	want := cst.Day(now) // 2026-10-21
	if want != "2026-10-21" {
		t.Fatalf("前提：UTC 17:30 应是 CST 次日，got %s", want)
	}
	if _, err := os.Stat(s.pathFor(want)); err != nil {
		t.Fatalf("应写到 CST 当天的文件 %s: %v", want, err)
	}
	if _, err := os.Stat(s.pathFor("2026-10-20")); err == nil {
		t.Fatal("不应写按宿主时区切出的 2026-10-20 文件")
	}
}
