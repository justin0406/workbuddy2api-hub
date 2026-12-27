package usage

import (
	"encoding/json"
	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// readUsageBuckets 读出目录下全部用量落盘文件（按天分片 + 冷存 usage.json）的桶。
func readUsageBuckets(t *testing.T, path string) []bucket {
	t.Helper()
	var out []bucket
	read := func(p string) {
		raw, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				return
			}
			t.Fatalf("读用量落盘文件 %s 失败: %v", p, err)
		}
		var f file
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("用量落盘文件 %s 不是合法 JSON: %v", p, err)
		}
		out = append(out, f.Buckets...)
	}
	read(path)
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读用量目录 %s 失败: %v", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := parseShardName(e.Name()); ok {
			read(filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// 落盘按本地日历日分片：usage-YYYYMMDD.json 里只有该日的桶。
func TestShardFilesPerLocalDay(t *testing.T) {
	orig := shardKeepDays
	shardKeepDays = 14
	defer func() { shardKeepDays = orig }()

	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	r := New(path)

	at := time.Now().In(cst.Loc)
	prev := at.AddDate(0, 0, -1)
	r.Add(at, "cn", "u1", "m1", Delta{TotalTokens: 11, HasTotal: true}, true)
	r.Add(prev, "cn", "u1", "m1", Delta{TotalTokens: 7, HasTotal: true}, true)
	r.Save()

	dayToday := at.Format(dayLayout)
	dayPrev := prev.Format(dayLayout)
	for _, day := range []string{dayToday, dayPrev} {
		p := shardPathFor(path, day)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("缺少按天分片 %s: %v", p, err)
		}
		var f file
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("分片 %s 不是合法 JSON: %v", p, err)
		}
		if f.Version != fileVersion || f.Day != day {
			t.Fatalf("分片 %s version/day = %d/%q, want %d/%q", p, f.Version, f.Day, fileVersion, day)
		}
		if len(f.Buckets) == 0 {
			t.Fatalf("分片 %s 没有桶", p)
		}
		for _, b := range f.Buckets {
			if got, ok := bucketDay(b.Scope); !ok || got != day {
				t.Fatalf("分片 %s 里混入了别天的桶 scope=%q（解析日=%q ok=%v）", p, b.Scope, got, ok)
			}
		}
	}
	// 冷存里没有桶（全部在分片窗口内）时不应写 usage.json。
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("窗口内只有分片时不应写冷存 usage.json（stat err=%v）", err)
	}

	// 重启恢复：两个分片都读回来，数字不丢不重。
	r2 := New(path)
	if got := r2.Snapshot(0, nil).Totals.TotalTokens; got != 18 {
		t.Fatalf("分片重启恢复 total_tokens=%d, want 18", got)
	}
}

// 分片窗口滚动后：超出 shardKeepDays 的分片被删除，其日桶并入冷存 usage.json，
// 历史仍可查、重启仍在（dayKeep=400 天的口径不变）。
func TestShardRetentionCleanup(t *testing.T) {
	origDays := shardKeepDays
	defer func() { shardKeepDays = origDays }()
	shardKeepDays = 10

	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	r := New(path)

	now := time.Now().In(cst.Loc)
	oldAt := now.AddDate(0, 0, -6) // 6 天前：超过 hourlyKeep(72h)，Rollup 会折成日桶
	r.Add(oldAt, "cn", "u1", "m1", Delta{TotalTokens: 5, HasTotal: true}, true)
	r.Add(now, "cn", "u1", "m1", Delta{TotalTokens: 3, HasTotal: true}, true)

	r.Rollup(now)
	r.Save()

	oldDay := oldAt.Format(dayLayout)
	oldShard := shardPathFor(path, oldDay)
	if _, err := os.Stat(oldShard); err != nil {
		t.Fatalf("前置条件：%s 的分片应存在: %v", oldDay, err)
	}

	// 把窗口缩到 3 天：6 天前的桶滚出分片窗口，应归档到 usage.json 并删除旧分片。
	shardKeepDays = 3
	r.Rollup(now)
	r.Save()

	if _, err := os.Stat(oldShard); !os.IsNotExist(err) {
		t.Fatalf("超出保留期的分片 %s 没被清理（stat err=%v）", oldShard, err)
	}
	foundArchived := false
	for _, b := range readUsageBuckets(t, path) {
		if b.Scope == "d:"+oldDay && b.TT == 5 {
			foundArchived = true
		}
	}
	if !foundArchived {
		t.Fatalf("滚出分片窗口的日桶没有并入冷存 usage.json")
	}
	if got := r.Snapshot(0, nil).Totals.TotalTokens; got != 8 {
		t.Fatalf("清理后内存历史 totals=%d, want 8（不能丢历史）", got)
	}

	// 重启：冷存里的旧日桶 + 今天的窗口内分片都应恢复。
	r2 := New(path)
	if got := r2.Snapshot(0, nil).Totals.TotalTokens; got != 8 {
		t.Fatalf("清理后重启 totals=%d, want 8", got)
	}
	from := time.Date(oldAt.Year(), oldAt.Month(), oldAt.Day(), 0, 0, 0, 0, cst.Loc)
	to := from.Add(23 * time.Hour)
	if got := r2.SnapshotWindow(Window{From: from, To: to}, nil, nil).Totals.TotalTokens; got != 5 {
		t.Fatalf("冷存里的旧日桶窗口查询=%d, want 5", got)
	}
}

// 启动时仍能读旧单文件 usage.json（含 50MB 级历史）：全量进内存、迁移后按分片
// 落盘，重启不重复计数，超过分片窗口的历史留在冷存里。
func TestLegacyUsageFileLoadCompat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")

	now := time.Now().In(cst.Loc)
	oldDay := now.AddDate(0, 0, -100).Format(dayLayout)
	legacy := file{
		Version: 4,
		Saved:   time.Now().Add(-time.Hour).Format(time.RFC3339),
		Buckets: []bucket{
			{Scope: "h:" + now.Format(hourLayout), Realm: "cn", UID: "u1", Model: "m1", Req: 2, TT: 20},
			{Scope: "d:" + oldDay, Realm: "cn", UID: "u1", Model: "m1", Req: 1, TT: 7},
		},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	r := New(path)
	if got := r.Snapshot(0, nil).Totals; got.Requests != 3 || got.TotalTokens != 27 {
		t.Fatalf("旧 usage.json 历史没读全: %+v, want requests=3 tokens=27", got)
	}
	if got := r.Snapshot(24, nil).Totals.TotalTokens; got != 20 {
		t.Fatalf("24h 窗口应只含当前小时桶: got %d want 20", got)
	}

	// Save 后窗口内日期迁到分片、窗口外历史落冷存；旧文件路径仍是冷存。
	r.Save()
	shardRaw, err := os.ReadFile(shardPathFor(path, now.Format(dayLayout)))
	if err != nil {
		t.Fatalf("迁移后应写出当天分片: %v", err)
	}
	var sf file
	if err := json.Unmarshal(shardRaw, &sf); err != nil || len(sf.Buckets) != 1 {
		t.Fatalf("当天分片异常: err=%v buckets=%d", err, len(sf.Buckets))
	}
	archiveRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("冷存 usage.json 应保留旧日桶: %v", err)
	}
	if !json.Valid(archiveRaw) || !containsString(string(archiveRaw), oldDay) {
		t.Fatalf("冷存里缺少 100 天前的历史日桶: %s", archiveRaw)
	}

	// 重启：旧文件 + 新分片同时存在时不能重复计数。
	r2 := New(path)
	if got := r2.Snapshot(0, nil).Totals; got.Requests != 3 || got.TotalTokens != 27 {
		t.Fatalf("旧文件+分片重启后口径漂移: %+v, want requests=3 tokens=27", got)
	}
}

func containsString(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// 同一天同时存在旧 usage.json 与分片（崩溃窗口）时，按 saved 取较新的那份：
// 不重复计数，也不让旧副本盖掉新数据；较新的旧文件会被写回分片。
func TestLoadPrefersNewerSourcePerDay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	now := time.Now().In(cst.Loc)

	r := New(path)
	r.Add(now, "cn", "u1", "m1", Delta{TotalTokens: 5, HasTotal: true}, true)
	r.Save() // 写当天分片

	writeLegacy := func(tokens int64, saved time.Time) {
		f := file{
			Version: 4,
			Saved:   saved.Format(time.RFC3339Nano),
			Buckets: []bucket{{Scope: "h:" + now.Format(hourLayout), Realm: "cn", UID: "u1", Model: "m1", Req: 1, TT: tokens}},
		}
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 旧文件更新 → 以旧文件为准（它通常包含分片崩溃前尚未写入的增量）。
	writeLegacy(100, time.Now().Add(time.Minute))
	r2 := New(path)
	if got := r2.Snapshot(0, nil).Totals.TotalTokens; got != 100 {
		t.Fatalf("较新的 usage.json 应优先: totals=%d, want 100", got)
	}
	r2.Save() // 写回分片
	if got := New(path).Snapshot(0, nil).Totals.TotalTokens; got != 100 {
		t.Fatalf("写回后重启 totals=%d, want 100（不得与旧文件重复计数）", got)
	}

	// 旧文件更旧 → 分片为准，旧副本忽略。
	writeLegacy(50, time.Now().Add(-time.Hour))
	r3 := New(path)
	if got := r3.Snapshot(0, nil).Totals.TotalTokens; got != 100 {
		t.Fatalf("较旧 usage.json 应被分片覆盖: totals=%d, want 100", got)
	}
}
