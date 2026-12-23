package predict

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// usageLog 合成用量账：Used 闭包按 (uid, model, ts) 记账，求 [from, to] 的和。
type usageLog struct {
	mu      sync.Mutex
	records []usageRec
}

type usageRec struct {
	uid, model string
	ts         time.Time
	tokens     int64
}

func (l *usageLog) add(uid, model string, ts time.Time, tokens int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, usageRec{uid, model, ts, tokens})
}

func (l *usageLog) used(uid, model, _ string, from, to time.Time) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var sum int64
	for _, r := range l.records {
		if r.uid == uid && r.model == model && !r.ts.Before(from) && !r.ts.After(to) {
			sum += r.tokens
		}
	}
	return sum
}

func newTestTracker(log *usageLog) (*Tracker, *time.Time) {
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.Local)
	t := NewTracker("", log.used, nil)
	cur := base
	t.SetClock(func() time.Time { return cur })
	return t, &cur
}

// TestWindowStartAnchorsToPreviousReset 窗口起点 = max(上一重置, reset−24h)。
func TestWindowStartAnchorsToPreviousReset(t *testing.T) {
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.Local)
	tr := NewTracker("", nil, nil)
	prev := base.Add(-30 * time.Hour)
	ev := Event{UID: "u1", Model: "m1", Reset: base.Add(-6 * time.Hour), At: base}
	tr.events = []Event{
		{UID: "u1", Model: "m1", Reset: prev, At: prev.Add(time.Hour)},
		ev,
	}
	if got := tr.windowStart(ev); !got.Equal(prev) {
		t.Fatalf("windowStart = %v, want previous reset %v", got, prev)
	}
	// 没有更早的重置时 → reset−24h。
	tr2 := NewTracker("", nil, nil)
	tr2.events = []Event{ev}
	if got := tr2.windowStart(ev); !got.Equal(ev.Reset.Add(-24 * time.Hour)) {
		t.Fatalf("windowStart = %v, want reset-24h", got)
	}
}

// TestChainedCapSampleExcludesPreviousWindow 链式撞线（两次重置相隔 <24h）：
// 第二次样本从上一重置锚点起算，reset−24h 的多余段不算旧窗口用量。
func TestChainedCapSampleExcludesPreviousWindow(t *testing.T) {
	log := &usageLog{}
	tr, cur := newTestTracker(log)
	t0 := *cur
	// 链式场景：窗口起点 R1=T0+30h，撞线在 T0+20h；下一个窗口起点 R2=T0+40h
	//（与 R1 相隔仅 10h < 24h），撞线在 T0+35h。
	tr.NoteCap(Event{UID: "u1", Model: "m1", Realm: "cn", Reset: t0.Add(30 * time.Hour), At: t0.Add(20 * time.Hour)})
	// R_old 落在 evB 的 reset−24h 区间 [T0+16h, T0+35h] 内，但**早于锚点 R1**：
	// 若锚点不生效，它会被错误地算进第二次样本。
	log.add("u1", "m1", t0.Add(20*time.Hour), 777)
	tr.NoteCap(Event{UID: "u1", Model: "m1", Realm: "cn", Reset: t0.Add(40 * time.Hour), At: t0.Add(35 * time.Hour)})
	log.add("u1", "m1", t0.Add(32*time.Hour), 500)

	tr.mu.Lock()
	var evB Event
	for _, ev := range tr.events {
		if ev.Reset.After(t0.Add(39 * time.Hour)) {
			evB = ev
		}
	}
	start := tr.windowStart(evB)
	tr.mu.Unlock()
	if !start.Equal(t0.Add(30 * time.Hour)) {
		t.Fatalf("chained windowStart = %v, want previous reset %v", start, t0.Add(30*time.Hour))
	}
	if got := log.used("u1", "m1", "", start, evB.At); got != 500 {
		t.Fatalf("chained sample = %d, want 500 (old window excluded)", got)
	}
}

// TestBudgetAveragesAccountsNotEvents 同账号多样本先均值再跨账号平均。
func TestBudgetAveragesAccountsNotEvents(t *testing.T) {
	log := &usageLog{}
	tr, cur := newTestTracker(log)
	now := *cur
	// 账号 A 今天撞两次：样本 600、800 → 账号均值 700；如果是「事件平均」直接
	// 丢进跨账号池，N 会从 2 变 3，权重口径漂移——这条测试钉死均值口径。
	log.add("a", "m", now.Add(-time.Hour), 600)
	tr.NoteCap(Event{UID: "a", Model: "m", Realm: "cn", Reset: now.Add(3 * time.Hour), At: now.Add(-time.Hour)})
	tr.NoteCap(Event{UID: "a", Model: "m", Realm: "cn", Reset: now.Add(2 * time.Hour), At: now.Add(-30 * time.Minute)})
	log.add("a", "m", now.Add(-30*time.Minute), 800)
	// 账号 B 今天撞一次：样本 300。
	log.add("b", "m", now.Add(-2*time.Hour), 300)
	tr.NoteCap(Event{UID: "b", Model: "m", Realm: "cn", Reset: now.Add(4 * time.Hour), At: now.Add(-2 * time.Hour)})

	b, ok := tr.Budget("cn", "m")
	if !ok {
		t.Fatal("budget missing")
	}
	if want := (700.0 + 300.0) / 2; b.Avg != want {
		t.Fatalf("avg = %v, want %v (account mean then cross-account)", b.Avg, want)
	}
	if b.Min != 300 || b.Max != 700 {
		t.Fatalf("min/max = %v/%v, want 300/700", b.Min, b.Max)
	}
	if b.N != 2 {
		t.Fatalf("n = %d, want 2 (accounts, not events)", b.N)
	}
}

// TestBudgetWeightsLastThreeDaysSixThreeOne 跨天加权 6/3/1，三天外不参与。
func TestBudgetWeightsLastThreeDaysSixThreeOne(t *testing.T) {
	log := &usageLog{}
	tr, cur := newTestTracker(log)
	now := *cur
	day := 24 * time.Hour
	// 每天 1000/500/200 → (6*1000+3*500+1*200)/10 = 770。
	cases := []struct {
		age    time.Duration
		tokens int64
	}{
		{1 * time.Hour, 1000},
		{day + 2*time.Hour, 500},
		{2*day + 3*time.Hour, 200},
	}
	for _, c := range cases {
		at := now.Add(-c.age)
		log.add("u", "m", at, c.tokens)
		tr.NoteCap(Event{UID: "u", Model: "m", Realm: "cn", Reset: at.Add(time.Hour), At: at})
	}
	b, ok := tr.Budget("cn", "m")
	if !ok {
		t.Fatal("budget missing")
	}
	if want := (6*1000 + 3*500 + 1*200) / 10; b.Avg != float64(want) {
		t.Fatalf("avg = %v, want %d", b.Avg, want)
	}
	// 超过前天的事件不参与：4 天前撞线不影响今天的估计。
	old := now.Add(-4 * day)
	log.add("u", "m", old, 99999)
	tr.NoteCap(Event{UID: "u", Model: "m", Realm: "cn", Reset: old.Add(time.Hour), At: old})
	b2, _ := tr.Budget("cn", "m")
	if b2.Avg != b.Avg {
		t.Fatalf("4-day-old event leaked into budget: %v vs %v", b2.Avg, b.Avg)
	}
}

// TestDivBands 降权带的边界值（与上游 weight_bands 的断言口径对齐）。
func TestDivBands(t *testing.T) {
	mk := func(used, budget float64) int {
		return divFrom(used, Budget{Avg: budget}, true, false)
	}
	if got := mk(950, 1000); got != 4 { // ratio 0.05
		t.Fatalf("ratio 0.05 → %d, want 4", got)
	}
	if got := mk(851, 1000); got != 3 { // ratio 0.149
		t.Fatalf("ratio 0.149 → %d, want 3", got)
	}
	if got := mk(701, 1000); got != 2 { // ratio 0.299
		t.Fatalf("ratio 0.299 → %d, want 2", got)
	}
	if got := mk(699, 1000); got != 1 { // ratio 0.301
		t.Fatalf("ratio 0.301 → %d, want 1", got)
	}
	if got := mk(2000, 1000); got != 4 { // 超烧：剩余钳 0
		t.Fatalf("over budget → %d, want 4", got)
	}
	if got := divFrom(100, Budget{}, false, false); got != 1 { // 预算缺失
		t.Fatalf("no budget → %d, want 1", got)
	}
	if got := divFrom(0, Budget{}, false, true); got != 4 { // 冷却中
		t.Fatalf("cooling → %d, want 4", got)
	}
}

// TestDivEndToEnd 事件簿 → Div 的端到端口径。
func TestDivEndToEnd(t *testing.T) {
	log := &usageLog{}
	tr, cur := newTestTracker(log)
	now := *cur
	// 烧了 96%：ratio 0.04 → 4。
	log.add("hot", "m", now.Add(-time.Hour), 960)
	tr.NoteCap(Event{UID: "hot", Model: "m", Realm: "cn", Reset: now.Add(6 * time.Hour), At: now.Add(-time.Hour)})
	// 冷却中：reset 在未来。
	tr.NoteCap(Event{UID: "cold", Model: "m", Realm: "cn", Reset: now.Add(2 * time.Hour), At: now.Add(-time.Minute)})
	// 快照由后台预计算（main 起 go predictor.Start(ctx)）；热路径 Div 只读原子指针，
	// 这里显式重建一次再断言。
	tr.Refresh()
	if got := tr.Div("hot", "m"); got != 4 {
		t.Fatalf("hot div = %d, want 4", got)
	}
	if got := tr.Div("cold", "m"); got != 4 {
		t.Fatalf("cooling div = %d, want 4", got)
	}
	if got := tr.Div("unknown", "m"); got != 1 {
		t.Fatalf("unknown pair div = %d, want 1", got)
	}
}

// TestDivSnapshotCachedWithinTTL 快照在 TTL 内复用，不重跑用量闭包。
func TestDivSnapshotCachedWithinTTL(t *testing.T) {
	tr, cur := newTestTracker(nil)
	calls := 0
	tr.used = func(uid, model, realm string, from, to time.Time) int64 {
		calls++
		return 950 // ratio 0.05 → 4
	}
	now := *cur
	tr.NoteCap(Event{UID: "u", Model: "m", Reset: now.Add(time.Hour), At: now.Add(-time.Hour)})
	tr.Refresh() // 后台预计算一次；之后 Div 永远只读快照
	before := calls
	first := tr.Div("u", "m")
	if calls != before {
		t.Fatalf("Div 不该在热路径重算: usage fn calls %d → %d", before, calls)
	}
	_ = tr.Div("u", "m") // 第二次同样不重算
	if calls != before {
		t.Fatalf("snapshot not cached: usage fn calls %d → %d", before, calls)
	}
	if first != 4 {
		t.Fatalf("div = %d, want 4", first)
	}
}

func TestDisabledTrackerAlwaysOne(t *testing.T) {
	tr := NewTracker("", nil, func() bool { return false })
	tr.NoteCap(Event{UID: "u", Model: "m", Reset: time.Now().Add(time.Hour)})
	if got := tr.Div("u", "m"); got != 1 {
		t.Fatalf("disabled div = %d, want 1", got)
	}
}

func TestNoteCapDedupSameReset(t *testing.T) {
	tr, _ := newTestTracker(nil)
	reset := time.Now().Add(3 * time.Hour)
	tr.NoteCap(Event{UID: "u", Model: "m", Reset: reset})
	tr.NoteCap(Event{UID: "u", Model: "m", Reset: reset}) // 同一窗口连撞第二次
	if got := len(tr.Events()); got != 1 {
		t.Fatalf("events = %d, want 1 (same reset deduped)", got)
	}
}

func TestPersistenceRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "predict-events.json")
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.Local)
	tr := NewTracker(path, nil, nil)
	tr.SetClock(func() time.Time { return base })
	tr.NoteCap(Event{UID: "u1", Model: "m1", Realm: "cn", Reset: base.Add(3 * time.Hour), At: base.Add(-time.Hour)})
	tr.NoteCap(Event{UID: "u2", Model: "m2", Reset: base.Add(4 * time.Hour), At: base.Add(-2 * time.Hour)})

	// 新实例从盘恢复。
	tr2 := NewTracker(path, nil, nil)
	tr2.SetClock(func() time.Time { return base })
	if err := tr2.LoadEvents(); err != nil {
		t.Fatalf("load: %v", err)
	}
	got := tr2.Events()
	if len(got) != 2 {
		t.Fatalf("restored %d events, want 2", len(got))
	}
	// Events() 按 At 升序：u2（10:00）在前。
	if got[0].UID != "u2" || got[1].UID != "u1" {
		t.Fatalf("restored order wrong: %+v", got)
	}

	// 损坏文件 → 当不存在，不报错、不 panic。
	os.WriteFile(path, []byte("{broken"), 0o600)
	tr3 := NewTracker(path, nil, nil)
	if err := tr3.LoadEvents(); err != nil {
		t.Fatalf("broken file should be ignored, got %v", err)
	}
	if len(tr3.Events()) != 0 {
		t.Fatal("broken file should restore nothing")
	}
}

func TestStateSchemaRejectsUnknown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "predict-events.json")
	os.WriteFile(path, []byte(`{"schema":99,"events":[{"uid":"u","model":"m","at":"2026-01-01T00:00:00Z","reset":"2026-01-01T01:00:00Z"}]}`), 0o600)
	tr := NewTracker(path, nil, nil)
	if err := tr.LoadEvents(); err != nil {
		t.Fatalf("unknown schema should be ignored, got %v", err)
	}
	if len(tr.Events()) != 0 {
		t.Fatal("unknown schema events must not load")
	}
}

// 选号热路径绝不重建快照：Div 只做原子读，快照未就绪返回 1（不猜）。
// 重建（扫用量桶 + 遍历事件）只能由后台 Start / 显式 Refresh 触发。
func TestDivNeverRebuildsOnHotPath(t *testing.T) {
	tr, cur := newTestTracker(nil)
	calls := 0
	tr.used = func(uid, model, realm string, from, to time.Time) int64 {
		calls++
		return 950
	}
	now := *cur
	tr.NoteCap(Event{UID: "u", Model: "m", Reset: now.Add(time.Hour), At: now.Add(-time.Hour)})
	if got := tr.Div("u", "m"); got != 1 {
		t.Fatalf("快照未就绪时 Div 应返回 1，得到 %d", got)
	}
	if calls != 0 {
		t.Fatalf("Div 触发了用量闭包（%d 次）：热路径必须零重算", calls)
	}
	tr.Refresh()
	if got := tr.Div("u", "m"); got != 4 {
		t.Fatalf("Refresh 后 Div = %d, want 4", got)
	}
	before := calls
	for i := 0; i < 100; i++ {
		_ = tr.Div("u", "m")
	}
	if calls != before {
		t.Fatalf("Div 重算了快照：usage fn calls %d → %d", before, calls)
	}
}

// 后台协程：事件簿变脏（NoteCap）后下一拍自动重建。
func TestStartRefreshesAfterNoteCap(t *testing.T) {
	tr, cur := newTestTracker(nil)
	tr.used = func(uid, model, realm string, from, to time.Time) int64 { return 950 }
	now := *cur
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go tr.Start(ctx)
	tr.NoteCap(Event{UID: "u", Model: "m", Reset: now.Add(time.Hour), At: now.Add(-time.Hour)})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if tr.Div("u", "m") == 4 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("后台协程未在 NoteCap 后重建快照")
}
