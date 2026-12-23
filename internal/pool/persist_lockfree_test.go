package pool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// 写盘移到锁外后，序号更小的写必须被丢弃：后发先至时不能让旧字节覆盖新字节。
func TestWriteStateDropsStaleSequence(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)

	p.Add(&auth.Auth{UID: "old", AccessToken: "a", ExpiresAt: 9999999999})
	p.mu.Lock()
	j1 := p.marshalStateLocked()
	p.mu.Unlock()

	p.Add(&auth.Auth{UID: "new", AccessToken: "a", ExpiresAt: 9999999999})
	p.mu.Lock()
	j2 := p.marshalStateLocked()
	p.mu.Unlock()

	if j2.seq <= j1.seq {
		t.Fatalf("序号应递增: %d -> %d", j1.seq, j2.seq)
	}
	// 故意反序写：新的先写完，旧的后到。
	if !p.writeState(j2) {
		t.Fatal("新序号应写成功")
	}
	if !p.writeState(j1) {
		t.Fatal("被丢弃的旧写不算失败")
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"new"`) {
		t.Fatalf("旧字节覆盖了新字节: %s", raw)
	}
	var sf stateFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		t.Fatalf("state.json 应仍是合法 JSON: %v", err)
	}
}

// 并发落盘不破坏文件：单飞 + 序号丢弃下，最终内容必须是某一次完整快照。
func TestWriteStateConcurrentKeepsFileValid(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		p.Add(&auth.Auth{UID: string(rune('a' + i%20)), AccessToken: "a", ExpiresAt: 9999999999})
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.mu.Lock()
			j := p.marshalStateLocked()
			p.mu.Unlock()
			p.writeState(j)
		}()
	}
	wg.Wait()
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	var sf stateFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		t.Fatalf("并发落盘后 state.json 必须是合法 JSON: %v", err)
	}
	if len(sf.Accounts) != 20 {
		t.Fatalf("最终快照应含全部 20 个账号，实际 %d", len(sf.Accounts))
	}
}
