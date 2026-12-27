package usage

import (
	"encoding/json"
	"fmt"
	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readFileSaved(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("解析 %s: %v", path, err)
	}
	return f.Saved
}

// TestSaveWritesOnlyDirtyShard Save() 不再强制重写全部分片/冷存：只有变脏的
// 当日分片被改写，其它日期分片与冷存 usage.json 原样不动。
func TestSaveWritesOnlyDirtyShard(t *testing.T) {
	orig := shardKeepDays
	shardKeepDays = 14
	defer func() { shardKeepDays = orig }()

	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	r := New(path)
	now := time.Now().In(cst.Loc)
	oldDay := now.AddDate(0, 0, -30)

	// 三天窗口内桶 + 一天窗口外历史（写冷存）。
	r.Add(oldDay, "cn", "u1", "m1", Delta{TotalTokens: 1, HasTotal: true}, true)
	r.Add(now.AddDate(0, 0, -2), "cn", "u1", "m1", Delta{TotalTokens: 2, HasTotal: true}, true)
	r.Add(now.AddDate(0, 0, -1), "cn", "u1", "m1", Delta{TotalTokens: 3, HasTotal: true}, true)
	r.Add(now, "cn", "u1", "m1", Delta{TotalTokens: 4, HasTotal: true}, true)
	r.Save()

	dayToday := now.Format(dayLayout)
	day1 := now.AddDate(0, 0, -1).Format(dayLayout)
	day2 := now.AddDate(0, 0, -2).Format(dayLayout)
	savedToday := readFileSaved(t, shardPathFor(path, dayToday))
	saved1 := readFileSaved(t, shardPathFor(path, day1))
	saved2 := readFileSaved(t, shardPathFor(path, day2))
	savedArchive := readFileSaved(t, path)

	// 只改今天：再 Save 时其它分片与冷存的 saved 必须不变。
	time.Sleep(2 * time.Millisecond)
	r.Add(now, "cn", "u1", "m1", Delta{TotalTokens: 5, HasTotal: true}, true)
	r.Save()
	if got := readFileSaved(t, shardPathFor(path, dayToday)); got == savedToday {
		t.Fatalf("今天的分片应被重写（saved 未变）")
	}
	if got := readFileSaved(t, shardPathFor(path, day1)); got != saved1 {
		t.Fatalf("Save() 重写了未变脏的昨天分片：%s → %s", saved1, got)
	}
	if got := readFileSaved(t, shardPathFor(path, day2)); got != saved2 {
		t.Fatalf("Save() 重写了未变脏的前天分片：%s → %s", saved2, got)
	}
	if got := readFileSaved(t, path); got != savedArchive {
		t.Fatalf("Save() 在冷存未变脏时重写了 usage.json：%s → %s", savedArchive, got)
	}
	// 数据完整：今天 4+5，其余照旧。
	r2 := New(path)
	if got := r2.Snapshot(24, nil).Totals.TotalTokens; got != 9 {
		t.Fatalf("今天用量 = %d want 9", got)
	}
	if got := r2.Snapshot(0, nil).Totals.TotalTokens; got != 15 {
		t.Fatalf("全部用量 = %d want 15", got)
	}
}

// TestByDayIndexConsistent Rollup 折叠/淘汰后按日二级索引与 buckets 一致，
// flush 靠索引只取脏日期的桶仍能写出完整数据。
func TestByDayIndexConsistent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	now := time.Now().In(cst.Loc)
	oldHour := now.Add(-80 * time.Hour) // 超 hourlyKeep，Rollup 折成日桶
	r.Add(oldHour, "cn", "u1", "m1", Delta{TotalTokens: 7, HasTotal: true}, true)
	r.Add(oldHour.Add(2*time.Hour), "cn", "u1", "m1", Delta{TotalTokens: 8, HasTotal: true}, true)
	r.Add(now, "cn", "u1", "m1", Delta{TotalTokens: 3, HasTotal: true}, true)
	r.Rollup(now)

	r.mu.Lock()
	indexed := 0
	for day, keys := range r.byDay {
		for key := range keys {
			b := r.buckets[key]
			if b == nil {
				t.Fatalf("索引 %s 指向不存在的桶 %q", day, key)
			}
			gotDay, ok := bucketDay(b.Scope)
			if !ok {
				gotDay = ""
			}
			if gotDay != day {
				t.Fatalf("桶 %q 归日 %q，索引挂在 %q", key, gotDay, day)
			}
			indexed++
		}
	}
	if indexed != len(r.buckets) || indexed == 0 {
		t.Fatalf("索引桶数 %d != buckets %d", indexed, len(r.buckets))
	}
	r.mu.Unlock()

	r.Save()
	r2 := New(path)
	if got := r2.Snapshot(0, nil).Totals.TotalTokens; got != 18 {
		t.Fatalf("折叠后落盘/恢复 total=%d want 18", got)
	}
}

// BenchmarkFlush20k 钉住 2 万桶规模下一次 flush(false)（仅一个日期分片变脏）的
// 耗时与分配：旧实现每轮都在 r.mu 内遍历全部桶并 time.Parse。
func BenchmarkFlush20k(b *testing.B) {
	const total = 20000
	dir := b.TempDir()
	r := New(filepath.Join(dir, "usage.json"))
	now := time.Now().In(cst.Loc)
	today := "h:" + now.Format(hourLayout)
	r.mu.Lock()
	for i := 0; i < total; i++ {
		var scope string
		if i < 1200 {
			scope = today
		} else {
			day := now.AddDate(0, 0, -(i % 14)).Format(dayLayout)
			scope = "d:" + day
		}
		key := fmt.Sprintf("%s|cn|u%d|m%d|1", scope, i, i)
		r.buckets[key] = &bucket{Scope: scope, Realm: "cn", UID: fmt.Sprintf("u%d", i), Model: fmt.Sprintf("m%d", i), Rate: "1", Req: 1, TT: 10}
	}
	r.rebuildByDayLocked()
	r.rebuildSummaryLocked()
	r.mu.Unlock()
	day := now.Format(dayLayout)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.mu.Lock()
		r.dirty = true
		r.dirtyShards[day] = true
		r.mu.Unlock()
		r.flush(false)
	}
}
