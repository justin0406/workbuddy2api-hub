package server

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBudgetStateRoundTrip 落盘/读回：day/used/突发样本/缓存连败都要原样回来。
//
// 变异判据：删掉 flushState 里的 `snap := b.stateLocked(...)` 对应字段（例如
// stateLocked 里不写 Used），读回的 used 变 0，本用例红。
func TestBudgetStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budget.json")

	b := newDailyBudget(100)
	b.setStatePath(path)
	defer b.closeState()
	b.setGuards(30, 10)

	tk, ok, _ := b.admit()
	if !ok {
		t.Fatal("首个请求应放行")
	}
	b.settle(tk, 21.5, true) // used=21.5，突发窗口一条样本，reserve 学到 12.3
	b.observeCache(1, 99, true)
	b.observeCache(1, 99, true)
	b.flushState(true)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回 %s: %v", path, err)
	}
	var disc budgetState
	if err := json.Unmarshal(raw, &disc); err != nil {
		t.Fatalf("落盘内容不是合法 JSON: %v\n%s", err, raw)
	}
	if disc.Day != cstDay(time.Now()) {
		t.Fatalf("day=%q want %q", disc.Day, cstDay(time.Now()))
	}
	if disc.Used != 21.5 {
		t.Fatalf("盘上 used=%v want 21.5", disc.Used)
	}
	if len(disc.Burst) != 1 || disc.Burst[0].Credit != 21.5 {
		t.Fatalf("盘上突发样本=%+v want 一条 21.5", disc.Burst)
	}
	if disc.CacheStreak != 2 {
		t.Fatalf("盘上 cache_streak=%d want 2", disc.CacheStreak)
	}

	// 新进程视角：直接 loadState 恢复。
	b2 := newDailyBudget(100)
	b2.loadState(path)
	used, limit, _, _ := b2.snapshot()
	if used != 21.5 || limit != 100 {
		t.Fatalf("恢复后 used=%v limit=%v want 21.5/100", used, limit)
	}
	b2.mu.Lock()
	streak, burstLen := b2.cacheStreak, len(b2.burst)
	b2.mu.Unlock()
	if streak != 2 || burstLen != 1 {
		t.Fatalf("恢复后 cache_streak=%d burst=%d want 2/1", streak, burstLen)
	}
	// pending/reserve 不落盘：重启后预算从 0 起（在途请求已随进程消失）。
	if pending, _ := b2.budgetInflight(); pending != 0 {
		t.Fatalf("恢复后 pending=%v want 0", pending)
	}
}

// TestBudgetStateDayMismatchIgnored 跨日重启不继承昨天额度。
//
// 变异判据：删掉 loadState 里的 `if st.Day != b.day { ...; return }`，
// 昨天的 90 分会被当成今天的 used，本用例红。
func TestBudgetStateDayMismatchIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budget.json")
	yesterday := cstDay(time.Now().Add(-24 * time.Hour))
	if yesterday == cstDay(time.Now()) {
		t.Fatalf("构造失败：-24h 的日键仍是今天（%q）", yesterday)
	}
	raw := fmt.Sprintf(`{"day":%q,"used":90,"burst":[{"at":%q,"credit":90}],"cache_streak":4,"rejected":7,"last_reject":"daily"}`,
		yesterday, time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("写昨日状态: %v", err)
	}

	b := newDailyBudget(100)
	b.loadState(path)
	used, _, rejected, last := b.snapshot()
	if used != 0 || rejected != 0 || last != "" {
		t.Fatalf("跨日恢复 must be 全零：used=%v rejected=%d last=%q", used, rejected, last)
	}
	b.mu.Lock()
	streak, burstLen := b.cacheStreak, len(b.burst)
	b.mu.Unlock()
	if streak != 0 || burstLen != 0 {
		t.Fatalf("跨日恢复不得继承缓存连败/突发窗：streak=%d burst=%d", streak, burstLen)
	}
	if day := b.day; day != cstDay(time.Now()) {
		t.Fatalf("恢复后日键=%q want 今天", day)
	}
	// 昨天的 90 分已经不占额度：今天仍可正常放行。
	if _, ok, _ := b.admit(); !ok {
		t.Fatal("跨日恢复后应放行")
	}
}

// TestBudgetStateCorruptFileTolerated 坏文件当「无历史」：不崩、不阻塞启动，
// 并在下一次落盘时把坏文件覆盖成好的。
func TestBudgetStateCorruptFileTolerated(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budget.json")
	if err := os.WriteFile(path, []byte(`{"day": "2026-12-11", "used": `), 0o600); err != nil {
		t.Fatalf("写坏文件: %v", err)
	}

	b := newDailyBudget(100)
	b.setStatePath(path) // 内部 loadState：解析失败 → 记日志 → 按无历史继续
	defer b.closeState()

	if used, _, _, _ := b.snapshot(); used != 0 {
		t.Fatalf("坏文件恢复后 used=%v want 0", used)
	}
	tk, ok, _ := b.admit()
	if !ok {
		t.Fatal("坏文件不得影响放行")
	}
	b.settle(tk, 4, true)
	b.flushState(true)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("坏文件应被覆盖: %v", err)
	}
	var disc budgetState
	if err := json.Unmarshal(raw, &disc); err != nil {
		t.Fatalf("覆盖后的内容仍不可解析: %v\n%s", err, raw)
	}
	if disc.Used != 4 || disc.Day != cstDay(time.Now()) {
		t.Fatalf("覆盖后 used=%v day=%q，want 4/今天", disc.Used, disc.Day)
	}
}

// TestBudgetStateMissingFileIgnored 首次启动没有 budget.json：静默按无历史走。
func TestBudgetStateMissingFileIgnored(t *testing.T) {
	b := newDailyBudget(100)
	b.loadState(filepath.Join(t.TempDir(), "budget.json"))
	if used, _, _, _ := b.snapshot(); used != 0 {
		t.Fatalf("缺文件时 used=%v want 0", used)
	}
}

// TestBudgetStateRefusesNegativeUsed 手工改坏的负数 used 不得把闸门反向放大。
func TestBudgetStateRefusesNegativeUsed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budget.json")
	raw := fmt.Sprintf(`{"day":%q,"used":-30}`, cstDay(time.Now()))
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("写状态: %v", err)
	}
	b := newDailyBudget(100)
	b.loadState(path)
	if used, _, _, _ := b.snapshot(); used != 0 {
		t.Fatalf("负 used 应被夹到 0，got %v", used)
	}
}

// TestBudgetStateBackgroundFlush 写盘不挂在请求路径上：dirty 之后由 1s 节流的
// 后台 goroutine 落盘（不是每请求同步写）。
func TestBudgetStateBackgroundFlush(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budget.json")
	b := newDailyBudget(100)
	b.setStatePath(path)
	defer b.closeState()

	tk, ok, _ := b.admit()
	if !ok {
		t.Fatal("应放行")
	}
	b.settle(tk, 12.5, true)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), `"used":12.5`) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, _ := os.ReadFile(path)
	t.Fatalf("后台 flush 未在 3s 内写出 budget.json（当前内容 %q）", raw)
}

// TestBudgetReserveNotPersisted 重启后 reserve 回到冷启动基线：宁可保守，
// 也不继承一个可能被异常大扣费抬高的预留额。
func TestBudgetReserveNotPersisted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "budget.json")
	b := newDailyBudget(100)
	b.setStatePath(path)
	defer b.closeState()
	b.settle(nil, 500, true) // reserve 钳到 limit=100
	b.flushState(true)

	b2 := newDailyBudget(100)
	b2.loadState(path)
	if _, reserve := b2.budgetInflight(); math.Abs(reserve-10) > 1e-9 {
		t.Fatalf("重启后 reserve=%v want 冷启动 10", reserve)
	}
}
