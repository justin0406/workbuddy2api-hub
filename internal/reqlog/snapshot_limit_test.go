package reqlog

import "testing"

// WB-21：SnapshotLimit 按需拷贝——0 不拷贝、>0 只取最新 N 条且顺序最新在前，
// 默认 Snapshot 行为不变。
func TestSnapshotLimitOnDemandCopy(t *testing.T) {
	r := New(Config{})
	for i := 1; i <= 120; i++ {
		r.Record(Event{Status: 200, OK: true, RequestID: idOf(i)})
	}
	if s := r.SnapshotLimit(0); s.Recent != nil || s.Completed != 120 {
		t.Fatalf("limit=0 不应拷贝 Recent: %+v", s)
	}
	s := r.SnapshotLimit(5)
	if len(s.Recent) != 5 || s.Recent[0].RequestID != idOf(120) || s.Recent[4].RequestID != idOf(116) {
		t.Fatalf("limit=5 顺序异常: %+v", s.Recent)
	}
	if len(r.Snapshot().Recent) != recentLimit {
		t.Fatalf("默认 Snapshot 应返回全部 %d 条", recentLimit)
	}
	// 拷贝解耦：改快照不影响后续。
	s.Recent[0].RequestID = "mutated"
	if again := r.SnapshotLimit(1); again.Recent[0].RequestID != idOf(120) {
		t.Fatal("SnapshotLimit 必须是内部缓冲的拷贝")
	}
}
