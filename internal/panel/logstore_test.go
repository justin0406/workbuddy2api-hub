// logstore_test.go 运行日志落盘 / 回填 / 导出的回归钉。
//
// 这些用例守的是「事故现场还在」这件事：内存环每频道 500 条、重启即归零，
// 落盘是唯一能让「昨天下午那波 429」还可查的东西。
package panel

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// dayTS 指定自然日的某个时刻（CST）。
// dayAgo 返回「相对今天 N 天前」的日期字符串（YYYY-MM-DD，CST）。
//
// 为什么不用绝对日期（20261116 修复）：这些用例此前写死 2026-11-08 / -09，
// 而 NewLogStore 会按保留期 cleanup 掉更早的文件 —— 写死的日期一旦越过保留期，
// 用例就会永久失败（实测 11-16 起 TestLogStoreBackfillNewestFirst 必挂）。
// 凡是与「保留期 / 清理」相关的断言，日期都必须相对当下。
func dayAgo(n int) string {
	return cst.Now().AddDate(0, 0, -n).Format("2006-01-02")
}

func dayTS(day string, hour int) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15", day+" "+string(rune('0'+hour/10))+string(rune('0'+hour%10)), cst.Loc)
	if err != nil {
		panic(err)
	}
	return t
}

// TestLogStoreWritesPerDayFiles 跨天必须切文件，且文件名按 CST 自然日。
func TestLogStoreWritesPerDayFiles(t *testing.T) {
	dir := t.TempDir()
	s := NewLogStore(dir, 7, 0)
	if s == nil {
		t.Fatal("NewLogStore 返回 nil")
	}
	defer s.Close()
	s.Append(LogEntry{TS: dayTS(dayAgo(2), 23), Ch: ChChat, Text: "row-a"})
	s.Append(LogEntry{TS: dayTS(dayAgo(1), 1), Ch: ChSys, Text: "row-b"})

	for _, day := range []string{dayAgo(2), dayAgo(1)} {
		path := filepath.Join(dir, "panel-"+day+".jsonl")
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s 未落盘: %v", day, err)
		}
	}
	// 读回来确认内容与频道都在（导出的可读性依赖这两个字段）。
	got := readLogFile(filepath.Join(dir, "panel-"+dayAgo(1)+".jsonl"))
	if len(got) != 1 || got[0].Text != "row-b" || got[0].Ch != ChSys {
		t.Fatalf("前一天文件内容 = %+v", got)
	}
}

// TestLogStoreTotalCapEvictsOldest max_mb 是**目录总量**上限：连续写入超过上限后，
// 按最旧文件优先删除，目录总字节不超过上限，且最新写入仍然可读。
//
// 反向代价：若退回「单文件上限 + 无限序号文件」，磁盘无界增长；若删最新文件，
// 事故现场（刚发生的那几行）就丢了。
func TestLogStoreTotalCapEvictsOldest(t *testing.T) {
	dir := t.TempDir()
	const maxBytes = 400
	// NewLogStore 的 maxMB 是 MiB 单位，这里绕过构造函数手工给一个小上限。
	s := &LogStore{dir: dir, retentionDays: 7, maxBytes: maxBytes}
	s.cleanup()
	// 跨多天写入：每天多行，总字节远超上限。
	for d := 4; d >= 0; d-- {
		ts := dayTS(dayAgo(d), 12)
		for i := 0; i < 6; i++ {
			s.Append(LogEntry{TS: ts.Add(time.Duration(i) * time.Second), Ch: ChSys,
				Text: fmt.Sprintf("day-%d-line-%02d-0123456789012345678901234567890123456789", d, i)})
		}
	}
	s.Close()

	var total int64
	for _, path := range s.files() {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
		if info.Size() > maxBytes {
			t.Fatalf("单个文件 %s 大小 %d 超过总量上限 %d", filepath.Base(path), info.Size(), maxBytes)
		}
	}
	if total > maxBytes {
		t.Fatalf("目录总字节 = %d 超过上限 %d", total, maxBytes)
	}
	// 最旧几天必须已被淘汰，最新一天的内容仍在。
	if _, err := os.Stat(filepath.Join(dir, "panel-"+dayAgo(4)+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("最旧一天的文件应已淘汰: %v", err)
	}
	foundLatest := false
	for _, path := range s.files() {
		for _, e := range readLogFile(path) {
			if strings.Contains(e.Text, "day-0-line-05-") {
				foundLatest = true
			}
		}
	}
	if !foundLatest {
		t.Fatal("最新写入的行应保留（最旧优先删，不能删最新）")
	}
}

// TestLogStoreCleanupEnforcesTotalCap 启动清理也要把历史遗留的超额目录压回上限。
func TestLogStoreCleanupEnforcesTotalCap(t *testing.T) {
	dir := t.TempDir()
	s := &LogStore{dir: dir, retentionDays: 7, maxBytes: 300}
	s.cleanup()
	// 模拟旧配置留下的多天超额文件。
	for d := 3; d >= 1; d-- {
		path := filepath.Join(dir, "panel-"+dayAgo(d)+".jsonl")
		if err := os.WriteFile(path, []byte(strings.Repeat("x", 200)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.cleanup()
	var total int64
	for _, f := range s.scanFiles() {
		total += f.size
	}
	if total > 300 {
		t.Fatalf("cleanup 后目录总字节 = %d 超过上限 300", total)
	}
	if _, err := os.Stat(filepath.Join(dir, "panel-"+dayAgo(3)+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("最旧文件应在 cleanup 中被淘汰: %v", err)
	}
}

// TestScanRangeCappedTruncates ScanRange 的行数护栏：超限截断并返回 truncated，
// 避免 7d 错误汇总在日志爆发时把整段历史拼进内存。
func TestScanRangeCappedTruncates(t *testing.T) {
	dir := t.TempDir()
	s := NewLogStore(dir, 7, 0)
	defer s.Close()
	now := cst.Now()
	for i := 0; i < 10; i++ {
		s.Append(LogEntry{TS: now.Add(-time.Duration(i) * time.Second), Ch: ChSys, Text: fmt.Sprintf("WARN: row %d", i)})
	}
	got := 0
	n, truncated := s.ScanRangeCapped(now.Add(-time.Hour), now.Add(time.Minute), 3, func(e LogEntry) { got++ })
	if n != 3 || got != 3 || !truncated {
		t.Fatalf("n=%d got=%d truncated=%v want 3/3/true", n, got, truncated)
	}
	// 不超过护栏时不应标记截断。
	n, truncated = s.ScanRangeCapped(now.Add(-time.Hour), now.Add(time.Minute), 100, func(e LogEntry) {})
	if n != 10 || truncated {
		t.Fatalf("n=%d truncated=%v want 10/false", n, truncated)
	}
}

// TestLogStoreBackfillNewestFirst 回填按时间升序返回最近的 limit 条。
func TestLogStoreBackfillNewestFirst(t *testing.T) {
	dir := t.TempDir()
	s := NewLogStore(dir, 7, 0)
	// 日期相对今天：重开时 NewLogStore 按真实时钟清理保留期外的文件，写死绝对日期
	// 会在保留期过期的第一天就变红（2026-11-16 起 CI 一直红的就是这条）。
	for i := 0; i < 5; i++ {
		s.Append(LogEntry{TS: dayTS(dayAgo(2), 10).Add(time.Duration(i) * time.Minute), Ch: ChSys, Text: "old-" + string(rune('0'+i))})
	}
	for i := 0; i < 3; i++ {
		s.Append(LogEntry{TS: dayTS(dayAgo(1), 10).Add(time.Duration(i) * time.Minute), Ch: ChSys, Text: "new-" + string(rune('0'+i))})
	}
	s.Close()

	// 重新打开（模拟重启），回填只看落盘文件。
	fresh := NewLogStore(dir, 7, 0)
	got := fresh.Backfill(4)
	if len(got) != 4 {
		t.Fatalf("回填条数 = %d want 4", len(got))
	}
	if got[0].Text != "old-4" || got[3].Text != "new-2" {
		t.Fatalf("回填顺序/内容 = %v ~ %v want old-4 ~ new-2（升序取最近）", got[0].Text, got[3].Text)
	}
	// 升序必须是严格成立的：环里的顺序就是面板展示顺序。
	for i := 1; i < len(got); i++ {
		if got[i].TS.Before(got[i-1].TS) {
			t.Fatalf("回填未按时间升序: %v 在 %v 之前", got[i].TS, got[i-1].TS)
		}
	}
}

// TestLogStoreExportFiltersByRange 导出按区间逐行裁剪，且只含区间内的行。
func TestLogStoreExportFiltersByRange(t *testing.T) {
	dir := t.TempDir()
	s := NewLogStore(dir, 7, 0)
	defer s.Close() // 不关会一直占着文件句柄，TempDir 清理在 Windows 上会失败
	base := dayTS(dayAgo(1), 8)
	for i := 0; i < 6; i++ {
		s.Append(LogEntry{TS: base.Add(time.Duration(i) * time.Hour), Ch: ChSys, Text: "line-" + string(rune('0'+i))})
	}
	s.Append(LogEntry{TS: dayTS(dayAgo(9), 8), Ch: ChSys, Text: "too-old"})

	tmp, err := os.CreateTemp(t.TempDir(), "export-*.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	files, err := s.Export(tmp, base.Add(time.Hour), base.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if files != 1 {
		t.Fatalf("导出文件数 = %d want 1（只该含 11-09 那天）", files)
	}
	entries, err := zip.OpenReader(tmp.Name())
	if err != nil {
		t.Fatalf("打开 zip: %v", err)
	}
	defer entries.Close()
	var lines []string
	for _, f := range entries.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var rec struct{ Text string }
		dec := json.NewDecoder(rc)
		for dec.More() {
			if err := dec.Decode(&rec); err != nil {
				break
			}
			lines = append(lines, rec.Text)
		}
		rc.Close()
	}
	want := []string{"line-1", "line-2", "line-3"}
	if len(lines) != len(want) {
		t.Fatalf("区间内行数 = %d want %d（%v）", len(lines), len(want), lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("第 %d 行 = %q want %q", i, lines[i], want[i])
		}
	}
}

// TestLogStoreCleanupDropsExpired 保留期外的文件必须清掉（否则磁盘只增不减）。
func TestLogStoreCleanupDropsExpired(t *testing.T) {
	dir := t.TempDir()
	oldDay := cst.Now().AddDate(0, 0, -30).Format("2006-01-02")
	oldPath := filepath.Join(dir, "panel-"+oldDay+".jsonl")
	if err := os.WriteFile(oldPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keepDay := cst.Now().Format("2006-01-02")
	keepPath := filepath.Join(dir, "panel-"+keepDay+".jsonl")
	if err := os.WriteFile(keepPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewLogStore(dir, 7, 0)
	if s == nil {
		t.Fatal("NewLogStore 返回 nil")
	}
	defer s.Close()
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("30 天前的文件应被清理: %v", err)
	}
	if _, err := os.Stat(keepPath); err != nil {
		t.Fatalf("当天文件不该被清理: %v", err)
	}
}

// TestRingBackfillsFromLogStore 挂上 store 后，重启的环必须能看到旧行。
//
// 这是「重启后还能查昨天」的端到端断言：只测 LogStore 自己的 Backfill 不够，
// 真正决定面板有没有内容的是一环接不接得上。
func TestRingBackfillsFromLogStore(t *testing.T) {
	dir := t.TempDir()
	store := NewLogStore(dir, 7, 0)
	store.Append(LogEntry{TS: cst.Now().Add(-time.Hour), Ch: ChChat, Text: "| #1 | old row"})
	store.Close()

	// 模拟重启：新 store + 新环，只靠落盘文件回填。
	store2 := NewLogStore(dir, 7, 0)
	defer store2.Close()
	r := NewRing(10)
	if err := r.SetLogStore(store2); err != nil {
		t.Fatalf("SetLogStore: %v", err)
	}
	snap := r.Snapshot()
	if len(snap) != 1 || snap[0].Text != "| #1 | old row" {
		t.Fatalf("回填后的环 = %+v want 一条旧 chat 行", snap)
	}
	// 新写入必须照常入环 + 落盘（回填不能把写路径挂掉）。
	r.Write([]byte("2026-11-09 10:00:00 fresh line\n"))
	r.Flush()
	if got := r.Snapshot(); len(got) != 2 {
		t.Fatalf("新写入后环条数 = %d want 2", len(got))
	}
	// 落盘文件里必须出现刚才那行（回填的旧行同一天也在同一个文件里，故按内容找）。
	found := false
	for _, entry := range readLogFile(filepath.Join(dir, "panel-"+cst.Now().Format("2006-01-02")+".jsonl")) {
		// Ring.Write 只剥 log 包形态的时间戳（斜杠分隔），所以按包含判定。
		if strings.Contains(entry.Text, "fresh line") {
			found = true
		}
	}
	if !found {
		t.Fatal("新写入未落盘（回填不能把写路径挂掉）")
	}
}

// TestLogStoreBackfillTailReadsOnly 回填只尾读最近文件：2 万行日志要 100 条时，
// 读取字节数必须远小于整份文件（与 WB-C-05 的「启动内存/耗时与文件大小解耦」对应）。
func TestLogStoreBackfillTailReadsOnly(t *testing.T) {
	dir := t.TempDir()
	day := dayAgo(0)
	path := filepath.Join(dir, "panel-"+day+".jsonl")
	var b strings.Builder
	base := dayTS(day, 0)
	for i := 0; i < 20000; i++ {
		raw, err := json.Marshal(LogEntry{TS: base.Add(time.Duration(i) * time.Second), Seq: uint64(i + 1), Ch: ChSys, Text: fmt.Sprintf("line-%05d", i)})
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	got, bytesRead := tailReadLogFile(path, 100)
	if len(got) != 100 || got[0].Text != "line-19900" || got[99].Text != "line-19999" {
		t.Fatalf("tail read len=%d first=%q last=%q", len(got), got[0].Text, got[len(got)-1].Text)
	}
	if bytesRead >= 1<<20 {
		t.Fatalf("尾读字节数 = %d，应远小于 1MB（整文件约 %d）", bytesRead, len(b.String()))
	}
	for i := 1; i < len(got); i++ {
		if got[i].TS.Before(got[i-1].TS) {
			t.Fatalf("尾读结果未按时间升序")
		}
	}
	// 超过单窗口（64KB）时仍需跨块拼够：要 5000 条必须翻倍窗口并跳过首行半行。
	got, bytesRead = tailReadLogFile(path, 5000)
	if len(got) != 5000 || got[0].Text != "line-15000" || got[4999].Text != "line-19999" {
		t.Fatalf("multi-window tail read len=%d first=%q last=%q", len(got), got[0].Text, got[len(got)-1].Text)
	}
	if bytesRead >= int64(len(b.String()))*2 {
		t.Fatalf("bytesRead=%d 超过文件大小 2 倍", bytesRead)
	}
	// 环回填只从尾部取 3*cap 条：单频道（sys）环容量 5 → 只留最近 5 条。
	s := NewLogStore(dir, 7, 0)
	r := NewRing(5)
	if err := r.SetLogStore(s); err != nil {
		t.Fatal(err)
	}
	if snap := r.Snapshot(); len(snap) != 5 || snap[4].Text != "line-19999" {
		t.Fatalf("ring backfill len=%d last=%q want 5/line-19999", len(snap), snap[len(snap)-1].Text)
	}
}
