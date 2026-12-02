package ratelimit

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// TestSavePolicyConcurrentNoTornFile 并发写完仍必须是一份可解析的策略。
//
// 此前临时文件名固定为 path+".tmp"：两个并发写会往同一文件里交错写，rename
// 出去的是半截 JSON，下次启动加载失败会退回默认策略（运营配置整份丢失）。
func TestSavePolicyConcurrentNoTornFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	base := DefaultPolicy()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := base
			p.Default.Note = fmt.Sprintf("writer-%02d-%s", i, string(make([]byte, 64)))
			if err := SavePolicy(path, p); err != nil {
				t.Errorf("SavePolicy(%d): %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	if _, err := LoadPolicy(path); err != nil {
		t.Fatalf("并发写后策略文件不可解析（写到一半的文件被 rename 了）: %v", err)
	}
}

// TestUpsertConcurrentKeepsAllEdits 面板上两次并发编辑不能互相覆盖。
//
// 每个 Upsert 都是「读策略 → 改一条 → 落盘」，没有写锁时后写者带着旧快照把
// 前者的改动抹掉（丢更新）。
func TestUpsertConcurrentKeepsAllEdits(t *testing.T) {
	tr := NewTracker(TrackerConfig{Path: filepath.Join(t.TempDir(), "limits.json"), Deps: switchDeps()})
	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := tr.Upsert(ModelLimit{
				Realm: "cn", Model: fmt.Sprintf("m-%02d", i),
				Source: SourceManual, TokenQuotaPerAccount: 100,
			}); err != nil {
				t.Errorf("Upsert(%d): %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	got := map[string]bool{}
	for _, o := range tr.Policy().Overrides {
		got[o.Model] = true
	}
	for i := 0; i < n; i++ {
		if m := fmt.Sprintf("m-%02d", i); !got[m] {
			t.Fatalf("并发 Upsert 丢了 %s（当前 overrides=%v）", m, tr.Policy().Overrides)
		}
	}
}
