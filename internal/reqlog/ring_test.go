package reqlog

import (
	"testing"
	"time"
)

// 环形缓冲的三条契约：最新在前、只留最近 recentLimit 条、覆盖最旧一条而不是整体搬移。
func TestRecentRingBufferOrderAndCap(t *testing.T) {
	r := New(Config{})
	for i := 1; i <= 150; i++ {
		r.Record(Event{Status: 200, OK: true, RequestID: idOf(i)})
	}
	s := r.Snapshot()
	if len(s.Recent) != recentLimit {
		t.Fatalf("应只保留最近 %d 条，实际 %d", recentLimit, len(s.Recent))
	}
	if got := s.Recent[0].RequestID; got != idOf(150) {
		t.Fatalf("第一条应是最新一条(150)，实际 %q", got)
	}
	if got := s.Recent[1].RequestID; got != idOf(149) {
		t.Fatalf("第二条应是 149，实际 %q", got)
	}
	if got := s.Recent[len(s.Recent)-1].RequestID; got != idOf(51) {
		t.Fatalf("最后一条应是 51（最旧的 50 条已被覆盖），实际 %q", got)
	}
	// 序号必须严格递减：环形回绕后顺序不能乱。
	for i := 1; i < len(s.Recent); i++ {
		if s.Recent[i-1].RequestID <= s.Recent[i].RequestID {
			t.Fatalf("顺序错乱: [%d]=%q [%d]=%q", i-1, s.Recent[i-1].RequestID, i, s.Recent[i].RequestID)
		}
	}
}

// 未写满时条数等于写入数，且 Snapshot 的拷贝与内部缓冲解耦（改快照不影响后续）。
func TestRecentRingBufferBelowCap(t *testing.T) {
	r := New(Config{})
	for i := 1; i <= 3; i++ {
		r.Record(Event{Status: 200, OK: true, RequestID: idOf(i)})
	}
	s := r.Snapshot()
	if len(s.Recent) != 3 {
		t.Fatalf("未写满时应全量返回，实际 %d", len(s.Recent))
	}
	if s.Recent[0].RequestID != idOf(3) || s.Recent[2].RequestID != idOf(1) {
		t.Fatalf("顺序应为最新在前，实际 %+v", []string{s.Recent[0].RequestID, s.Recent[1].RequestID, s.Recent[2].RequestID})
	}
	s.Recent[0].RequestID = "mutated"
	if again := r.Snapshot(); again.Recent[0].RequestID != idOf(3) {
		t.Fatal("Snapshot 必须是内部缓冲的拷贝")
	}
}

// 记录必须给每条事件盖时间戳（缺省时补 now），否则环形缓冲里会出现零时刻。
func TestRecentRingBufferStampsTime(t *testing.T) {
	r := New(Config{})
	before := time.Now()
	r.Record(Event{Status: 200, OK: true, RequestID: idOf(1)})
	s := r.Snapshot()
	if s.Recent[0].Time.Before(before) {
		t.Fatalf("事件应被盖上当前时间，got %v", s.Recent[0].Time)
	}
}

func idOf(n int) string {
	// 定宽，保证字符串比较与数值顺序一致。
	const digits = "0123456789"
	return string([]byte{digits[(n/100)%10], digits[(n/10)%10], digits[n%10]})
}
