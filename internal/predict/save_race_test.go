package predict

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestNoteCapConcurrentNoCorruptJSON 并发 NoteCap 不能写坏事件簿。
//
// 此前 save 用固定 t.path+".tmp"：两个并发写往同一个文件里交错写，rename 出去的
// 可能是半截 JSON——下次 LoadEvents 解析失败，事件簿整份丢失（预算历史清零）。
// 同时快照在锁外取，后落盘的那次可能带着更旧的事件簿覆盖新的。
func TestNoteCapConcurrentNoCorruptJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "predict-events.json")
	tr := NewTracker(path, nil, nil)

	const writers = 16
	const perWriter = 40
	base := time.Now().Add(-time.Hour)

	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < perWriter; n++ {
				tr.NoteCap(Event{
					UID:   fmt.Sprintf("u-%02d", i),
					Model: fmt.Sprintf("m-%02d", n%5),
					Realm: "cn",
					At:    base,
					// 每次撞线的重置时刻唯一 → 去重键唯一 → 事件数确定。
					Reset: base.Add(time.Duration(i*perWriter+n) * time.Second),
				})
			}
		}(i)
	}
	wg.Wait()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回事件簿失败: %v", err)
	}
	var doc stateFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("并发 NoteCap 后事件簿不是合法 JSON（半截文件被 rename 出去了）: %v\n%s", err, raw)
	}
	if doc.Schema != stateSchema {
		t.Fatalf("schema = %d, want %d", doc.Schema, stateSchema)
	}
	want := writers * perWriter
	if len(doc.Events) != want {
		t.Fatalf("事件数 = %d, want %d（丢事件 / 旧簿覆盖新簿）", len(doc.Events), want)
	}
	// 内存与磁盘必须一致（落盘顺序 = 快照顺序）。
	if got := len(tr.Events()); got != want {
		t.Fatalf("内存事件数 = %d, want %d", got, want)
	}

	// 重新加载必须还原出同一份事件簿。
	tr2 := NewTracker(path, nil, nil)
	if err := tr2.LoadEvents(); err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	if got := len(tr2.Events()); got != want {
		t.Fatalf("重新加载后事件数 = %d, want %d", got, want)
	}

	// 目录里不该残留临时文件。
	ents, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	for _, e := range ents {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("残留临时文件 %s（失败路径没清理干净）", e.Name())
		}
	}
}

// TestNoteCapConcurrentSameKeyKeepsLatest 并发写同一个去重键：只留一条，且 At
// 取最晚的那次（样本窗口更长更准），磁盘与内存一致。
func TestNoteCapConcurrentSameKeyKeepsLatest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "predict-events.json")
	tr := NewTracker(path, nil, nil)

	base := time.Now().Add(-2 * time.Hour)
	reset := base.Add(24 * time.Hour)

	const writers = 8
	const loops = 50
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < loops; n++ {
				tr.NoteCap(Event{
					UID: "u1", Model: "m1", Realm: "cn",
					At:    base.Add(time.Duration(n) * time.Minute),
					Reset: reset,
				})
			}
		}(i)
	}
	wg.Wait()

	if got := len(tr.Events()); got != 1 {
		t.Fatalf("同一去重键应只留 1 条，得到 %d", got)
	}
	wantAt := base.Add(time.Duration(loops-1) * time.Minute)
	if got := tr.Events()[0].At; !got.Equal(wantAt) {
		t.Fatalf("At 应取最晚一次：got %v want %v", got, wantAt)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回事件簿失败: %v", err)
	}
	var doc stateFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("事件簿不是合法 JSON: %v", err)
	}
	if len(doc.Events) != 1 {
		t.Fatalf("磁盘事件数 = %d, want 1", len(doc.Events))
	}
	if !doc.Events[0].At.Equal(wantAt) {
		t.Fatalf("磁盘 At = %v, want %v（旧快照覆盖了新事件）", doc.Events[0].At, wantAt)
	}
}

// TestNoteCapSaveSnapshotOrderMatchesWriteOrder 落盘顺序必须等于事件簿快照顺序。
//
// 旧实现把「取事件快照」放在锁外、临时文件名固定：先快照的那次可能后 rename，
// 用更旧的事件簿覆盖磁盘上更新的那份。这里先把事件簿垫到很大（让每次 save 的
// 序列化+写盘耗时远大于一次 NoteCap 的内存更新），把窗口撑宽，再并发登记几条新
// 撞线——最后一次落盘必须包含全部新事件。
func TestNoteCapSaveSnapshotOrderMatchesWriteOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "predict-events.json")
	tr := NewTracker(path, nil, nil)

	const seeded = 20000
	now := time.Now()
	tr.mu.Lock()
	tr.events = make([]Event, 0, seeded)
	for i := 0; i < seeded; i++ {
		tr.events = append(tr.events, Event{
			UID:   fmt.Sprintf("seed-%05d", i),
			Model: "seed-model",
			Realm: "cn",
			At:    now.Add(-time.Duration(i%60) * time.Minute),
			Reset: now.Add(time.Duration(i) * time.Second),
		})
	}
	tr.mu.Unlock()

	const writers = 8
	var wg sync.WaitGroup
	// 哨兵：固定的 t.path+".tmp" 一旦出现，说明两个并发写在共用同一个临时文件
	//（旧实现），交错写入会产出半截 JSON。唯一临时名实现下它永远不该存在。
	fixedTmp := path + ".tmp"
	var sawFixedTmp atomic.Bool
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		for {
			select {
			case <-stopWatch:
				return
			default:
			}
			if _, err := os.Stat(fixedTmp); err == nil {
				sawFixedTmp.Store(true)
			}
		}
	}()

	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tr.NoteCap(Event{
				UID:   fmt.Sprintf("new-%02d", i),
				Model: "new-model",
				Realm: "cn",
				At:    now,
				Reset: now.Add(time.Duration(seeded+i) * time.Second),
			})
		}(i)
	}
	close(start)
	wg.Wait()
	close(stopWatch)
	<-watchDone

	if sawFixedTmp.Load() {
		t.Fatalf("并发落盘共用了固定临时文件 %s（临时文件名必须唯一）", fixedTmp)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回事件簿失败: %v", err)
	}
	var doc stateFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("事件簿不是合法 JSON: %v", err)
	}
	want := seeded + writers
	if len(doc.Events) != want {
		t.Fatalf("磁盘事件数 = %d, want %d（旧快照后落盘覆盖了新事件簿）", len(doc.Events), want)
	}
	seen := map[string]bool{}
	for _, ev := range doc.Events {
		seen[ev.UID] = true
	}
	for i := 0; i < writers; i++ {
		if uid := fmt.Sprintf("new-%02d", i); !seen[uid] {
			t.Fatalf("磁盘丢了并发登记的 %s", uid)
		}
	}
}
