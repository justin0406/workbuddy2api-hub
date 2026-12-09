package usage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------- flush ----

// readReqs 从落盘文件里读回总请求数（测试断言磁盘内容用）。
func readReqs(t *testing.T, path string) int64 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回落盘文件失败: %v", err)
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("落盘文件不是合法 JSON: %v", err)
	}
	var n int64
	for _, b := range f.Buckets {
		n += b.Req
	}
	return n
}

// TestFlushSnapshotOrderMatchesWriteOrder 快照顺序必须等于落盘顺序。
//
// 此前 flush 是「持 mu 快照 → 清 dirty → 放锁 → 写盘」：后台 30s flush 与面板
// Save 并发时，先快照的那次可能**后**落盘，把更新的数据从磁盘上覆盖掉
// （内存是对的、磁盘停在旧快照，崩溃即丢这批 Add）。
//
// 构造方式：adders 写完后立刻 Save()，此时 flushers 仍在并发 flush——没有 flushMu
// 时，某个早已快照完的 flusher 会在 Save 之后 rename 出它的旧快照。
func TestFlushSnapshotOrderMatchesWriteOrder(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		path := filepath.Join(t.TempDir(), "usage.json")
		r := New(path)

		const adders = 4
		const perAdder = 200
		const flushers = 4

		var wg sync.WaitGroup
		var addWG sync.WaitGroup
		for i := 0; i < adders; i++ {
			addWG.Add(1)
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				defer addWG.Done()
				for n := 0; n < perAdder; n++ {
					r.Add(time.Now(), "cn", fmt.Sprintf("u%d", i), "m1",
						Delta{TotalTokens: 1, HasTotal: true}, true)
				}
			}(i)
		}
		stop := make(chan struct{})
		for i := 0; i < flushers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						r.flush(false)
					}
				}
			}()
		}

		addWG.Wait()
		// 所有 Add 已进内存；此刻 flushers 仍在跑，Save 必须赢下「最后落盘」。
		r.Save()

		got := readReqs(t, path)
		want := int64(adders * perAdder)
		close(stop)
		wg.Wait()

		if got != want {
			t.Fatalf("第 %d 轮：磁盘丢了最后一批 Add：got %d want %d（旧快照后落盘覆盖了新快照）", iter, got, want)
		}
	}
}

// TestFlushConcurrentAddSaveNoRace 并发 Add + flush + Save：-race 下无竞争，
// 且落盘内容与内存一致（不丢账、不多账）。
func TestFlushConcurrentAddSaveNoRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)

	const writers = 8
	const loops = 300
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < loops; n++ {
				r.Add(time.Now(), "cn", fmt.Sprintf("u%d", i), "m1",
					Delta{TotalTokens: 3, HasTotal: true}, n%2 == 0)
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 60; n++ {
				r.Save()
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 60; n++ {
				r.flush(false)
			}
		}()
	}
	wg.Wait()

	r.Save()
	want := int64(writers * loops)
	if got := readReqs(t, path); got != want {
		t.Fatalf("并发 Add+flush+Save 后磁盘请求数不符：got %d want %d", got, want)
	}
	if got := r.Snapshot(0, nil).Totals.Requests; got != want {
		t.Fatalf("内存请求数不符：got %d want %d", got, want)
	}
}

// ---------------------------------------------------------------- 日桶淘汰 ----

// TestDayBucketEviction 老日桶必须被淘汰，近期日桶必须完好，超期查询返回空而不报错。
func TestDayBucketEviction(t *testing.T) {
	old := dayKeep
	dayKeep = 30 * 24 * time.Hour
	defer func() { dayKeep = old }()

	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)

	put := func(scope string, tokens int64) {
		key := scope + "|cn|u1|m1|"
		r.mu.Lock()
		r.buckets[key] = &bucket{Scope: scope, Realm: "cn", UID: "u1", Model: "m1", Req: 1, TT: tokens}
		r.dirty = true
		r.version++
		r.mu.Unlock()
	}
	// 超出保留期（> 30 天前）
	put("d:2026-10-01", 111)
	put("d:2026-11-01", 222)
	// 保留期内
	put("d:2026-12-01", 333)
	put("d:2026-12-09", 444)
	// 脏 scope：解析不出时间，一律不淘汰（无法判断年龄）。
	put("d:not-a-date", 555)

	r.Rollup(now)

	r.mu.Lock()
	_, hasOld1 := r.buckets["d:2026-10-01|cn|u1|m1|"]
	_, hasOld2 := r.buckets["d:2026-11-01|cn|u1|m1|"]
	keep1 := r.buckets["d:2026-12-01|cn|u1|m1|"]
	keep2 := r.buckets["d:2026-12-09|cn|u1|m1|"]
	_, hasDirty := r.buckets["d:not-a-date|cn|u1|m1|"]
	r.mu.Unlock()

	if hasOld1 || hasOld2 {
		t.Fatalf("超期日桶没被淘汰：2026-10-01=%v 2026-11-01=%v", hasOld1, hasOld2)
	}
	if keep1 == nil || keep1.TT != 333 {
		t.Fatalf("近期日桶被误删或被改写：%+v", keep1)
	}
	if keep2 == nil || keep2.TT != 444 {
		t.Fatalf("近期日桶被误删或被改写：%+v", keep2)
	}
	if !hasDirty {
		t.Fatalf("脏 scope 日桶不该被淘汰（无法判断年龄）")
	}

	// 淘汰不能破坏统计语义：查超期区间返回空/零，不报错不 panic。
	snap := r.SnapshotWindow(Window{
		From: time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local),
		To:   time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local),
	}, nil, nil)
	if snap.Totals.Requests != 0 || snap.Totals.TotalTokens != 0 {
		t.Fatalf("超期区间查询应为空，得到 %+v", snap.Totals)
	}
	rows := r.ModelWindow(Window{
		From: time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local),
		To:   time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local),
	})
	if len(rows) != 0 {
		t.Fatalf("超期区间 ModelWindow 应为空，得到 %+v", rows)
	}

	// 磁盘同步收缩：落盘文件里不再有被淘汰的 scope。
	r.Save()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回落盘文件失败: %v", err)
	}
	if strings.Contains(string(raw), "2026-10-01") || strings.Contains(string(raw), "2026-11-01") {
		t.Fatalf("磁盘没有跟着收缩，被淘汰的日桶仍在文件里: %s", raw)
	}
	if !strings.Contains(string(raw), "2026-12-09") {
		t.Fatalf("近期日桶没落盘: %s", raw)
	}
}
