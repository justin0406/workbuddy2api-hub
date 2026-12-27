package taskhist

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 尾读正确性：文件远大于 64KiB 块、跨多个块边界，筛选+limit 仍返回最新匹配；
// 行跨块边界、无结尾换行、坏行、空行都不影响结果。
func TestReadTailAcrossChunks(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir, 30, 100000)
	if s == nil {
		t.Fatal("Open nil")
	}
	defer s.Close()
	day := "2026-12-10"
	path := filepath.Join(dir, filePrefix+day+fileSuffix)

	var b strings.Builder
	const total = 4000
	for i := 0; i < total; i++ {
		uid := "u1"
		if i%3 == 1 {
			uid = "u2"
		}
		task := TaskCheckin
		if i%2 == 1 {
			task = TaskTravel
		}
		fmt.Fprintf(&b, `{"ts":"2026-12-10T12:%02d:%02d+08:00","uid":"%s","task":"%s","ok":true,"note":"row-%05d-padding-to-make-lines-larger-than-tiny"}`+"\n",
			(i/60)%60, i%60, uid, task, i)
		if i%1000 == 999 {
			b.WriteString("{broken json}\n\n")
		}
	}
	if b.Len() < 3*readTailChunk {
		t.Fatalf("测试前提：文件应跨多个块，实际 %d 字节", b.Len())
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := s.Read(Filter{Day: day, UID: "u1", Task: TaskCheckin, Limit: 7})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 7 {
		t.Fatalf("应返回 7 条，得到 %d", len(got))
	}
	for i, e := range got {
		if e.UID != "u1" || e.Task != TaskCheckin {
			t.Fatalf("过滤失效: %+v", e)
		}
		if i > 0 && got[i-1].Time < e.Time {
			t.Fatalf("应按时间倒序: %q 在 %q 之前", got[i-1].Time, e.Time)
		}
	}
	// 最新一条匹配应是 i = total-2（total-1 被 u2/TaskTravel 过滤掉）。
	if !strings.Contains(got[0].Note, "row-03998-") {
		t.Fatalf("最新匹配不对: %+v", got[0])
	}

	all, err := s.Read(Filter{Day: day, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("limit=3 应返回 3 条，得到 %d", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].Time < all[i].Time {
			t.Fatalf("不限过滤也应按时间倒序: %+v", all)
		}
	}
}

// 没有结尾换行、行跨块边界、不存在文件：尾读同样成立。
func TestReadTailEdgeCases(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir, 30, 100000)
	if s == nil {
		t.Fatal("Open nil")
	}
	defer s.Close()
	day := "2026-12-11"
	// 不存在文件 → 空结果不报错。
	if got, err := s.Read(Filter{Day: day}); err != nil || len(got) != 0 {
		t.Fatalf("不存在日文件应返回空: %v %v", got, err)
	}

	// 构造一条恰好跨 64KiB 边界的长行 + 末尾无换行。
	long := strings.Repeat("x", readTailChunk+100)
	content := fmt.Sprintf(`{"ts":"2026-12-11T01:00:00+08:00","uid":"u1","task":"checkin","ok":true,"note":"%s"}`+"\n", long) +
		`{"ts":"2026-12-11T02:00:00+08:00","uid":"u1","task":"checkin","ok":true,"note":"last-no-newline"}`
	if err := os.WriteFile(filepath.Join(dir, filePrefix+day+fileSuffix), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(Filter{Day: day, UID: "u1", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Note != "last-no-newline" {
		t.Fatalf("应取末尾无换行的一行，得到 %+v", got)
	}
	got2, err := s.Read(Filter{Day: day, UID: "u1", Limit: 5})
	if err != nil || len(got2) != 2 {
		t.Fatalf("跨块长行应被完整读出: n=%d err=%v", len(got2), err)
	}
	if len(got2) == 2 && got2[1].Note != long {
		t.Fatalf("跨块长行内容不完整（len=%d）", len(got2[1].Note))
	}
}

// 读取只扫尾部：limit=1 时即便前面有几万行，也只解析末尾少量行（用坏前缀验证：
// 若整文件读取会被坏行拖累逻辑不变，但耗时不同——这里用统计回调条数验证）。
func TestScanLinesBackwardStopsEarly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.jsonl")
	var b strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, `{"n":%d}`+"\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := 0
	if err := scanLinesBackward(path, func(string) bool { seen++; return seen < 3 }); err != nil {
		t.Fatal(err)
	}
	if seen != 3 {
		t.Fatalf("回调应在第 3 行停止，实际 %d", seen)
	}
}
