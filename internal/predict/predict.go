// Package predict 模型级 24h 配额窗口的**预算估计与剩余降权**（预测层）。
//
// 血缘与边界（移植自 niyouqianma/workbuddy2api-hub 的窗口预测体系，按本仓基建裁剪）：
// 基座已实现该体系的另外三段——6004 撞线的模型级冷却（对齐上游重置墙钟）、
// 窗口登记与到点探针（pool/window.go，把新窗口起点钉住）、窗口用量聚合
// （usage.Recorder.ModelWindow）。本包补最后一段：**从撞线历史反推每个
// (账号, 模型) 的 24h 预算，按「剩余占比」给选号降权**——撞线前主动避开
// 快烧完的组合，而不是等 429 才反应。
//
// 设计取舍：
//   - 只降权不排除（除数带 4/3/2/1，最差也不停牌）：预测错了不能把可用账号
//     变成不可用——与 usageDiv「只降权不排除」同一哲学。
//   - 预算的样本 = 撞线时刻往前 24h 的成功用量（上游不告知预算，只能撞线反推）；
//     跨天加权 今天6/昨天3/前天1，同账号多样本先求均值再跨账号平均。
//   - 事件去重键 (uid, model, reset)：一次限流会连撞好几次，同一重置时刻只记一条。
//   - 开关关闭时 Div 恒 1：行为与不装本包逐字节一致（默认关，features 开启）。
//
// 只用标准库。
package predict

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Event 一次 6004 撞线。
type Event struct {
	UID   string    `json:"uid"`
	Model string    `json:"model"` // 裸模型名（不含域前缀），与 pool/window.go 同口径
	Realm string    `json:"realm,omitempty"`
	At    time.Time `json:"at"`    // 撞线时刻（本地时钟）
	Reset time.Time `json:"reset"` // 上游给的恢复墙钟（新窗口起点）
}

// Budget 一个 (realm, model) 的估计预算（token）。
type Budget struct {
	Avg float64 `json:"avg"`
	Min float64 `json:"min"`
	Max float64 `json:"max"`
	N   int     `json:"n"` // 参与平均的账号数
}

// keepDuration 撞线事件保留时长：预算只看 3 天（今天/昨天/前天），事件留 72h
// 足够构建三天的样本；再老的对估计没有贡献。
const keepDuration = 72 * time.Hour

// dayWeights 跨天权重：今天 6 / 昨天 3 / 前天 1（移植自上游 _ESTIMATE_WEIGHTS）。
// 只在有样本的天之间归一——前天没撞线就不参与，不影响今天/昨天的占比。
var dayWeights = [3]float64{6, 3, 1}

// divSnapshotTTL 权重快照的重建间隔。快照由后台协程预计算（Start/Refresh），
// Div 只做一次原子读——选号热路径绝不重建（重建要扫一遍用量桶 + 遍历事件，
// 在 pool 写锁里做会阻塞全站选号）。15s 一换，对「小时级滚动的配额窗口」精度足够。
const divSnapshotTTL = 15 * time.Second

// divCheckInterval 后台协程的检查节拍：到期或事件簿变脏（NoteCap）就重建。
const divCheckInterval = time.Second

// 降权带的分母锚点（移植自上游 apply_remaining_weights）：
//
//	ratio = remaining / budget
//	ratio ≤ 0.05 → 4（几乎烧完：权重除 4）
//	ratio ≤ 0.15 → 3
//	ratio ≤ 0.30 → 2
//	其余         → 1（不猜：预算缺失 / 非有限数 / 剩余为负都落 1）
const (
	bandNear0 = 0.05
	bandNear1 = 0.15
	bandNear2 = 0.30
)

// UsedFn 用量求和闭包：返回 (uid, model) 在 [from, to] 内的 token 消耗。
// 由 main 注入 usage.Recorder（predict 不 import usage，保持单向依赖）。
// to 传撞线时刻即包含该时刻所在的小时桶（近似语义，与上游一致）。
type UsedFn func(uid, model, realm string, from, to time.Time) int64

// EnabledFn 功能开关（nil = 恒开）。关闭时 Div 恒 1，选号行为与未装本包一致。
type EnabledFn func() bool

// Tracker 撞线事件簿 + 预算估计器。
type Tracker struct {
	mu      sync.Mutex
	events  []Event
	now     func() time.Time
	used    UsedFn
	enabled EnabledFn

	// saveMu 串行化落盘，并把「取事件快照」也放进临界区。
	//
	// 此前并发 NoteCap 都往**同一个**固定 t.path+".tmp" 写：交错写入会产出
	// 半截 JSON（rename 出去后 LoadEvents 直接解析失败，事件簿整份丢失），
	// 而且两次 save 的快照顺序与落盘顺序可以相反——旧事件簿覆盖新事件。
	// 锁序：saveMu → mu（NoteCap 只拿 mu，不会与本锁成环）。
	saveMu sync.Mutex

	path string // 持久化文件（空 = 仅内存，测试用）

	// divSnap 除数快照（uid\x00model → 1..4），后台预计算、热路径原子读。
	// nil = 尚未构建（Div 返回 1，不猜）。
	divSnap atomic.Pointer[divSnapshot]
	// divDirty 事件簿变脏（NoteCap 之后）：后台协程下一拍立即重建。
	divDirty atomic.Bool
}

// divSnapshot 一份除数快照。
type divSnapshot struct {
	at  time.Time
	div map[string]int
}

// NewTracker 构造。path 为空时只跑内存（测试）；used 为 nil 时按「无用量账」
// 处理：样本全 0，预算估计退化为 0（Div 恒 1，不出降权带）。
func NewTracker(path string, used UsedFn, enabled EnabledFn) *Tracker {
	return &Tracker{
		now:     time.Now,
		used:    used,
		enabled: enabled,
		path:    path,
	}
}

// SetClock 注入时钟（测试用）。
func (t *Tracker) SetClock(now func() time.Time) { t.now = now }

// Enabled 报告功能开关；未注入 EnabledFn 时恒开。
func (t *Tracker) Enabled() bool {
	if t.enabled == nil {
		return true
	}
	return t.enabled()
}

// NoteCap 登记一次撞线。重复 (uid, model, reset) 不新增（只把 At 刷新到更晚的
// 一次——样本窗口更长、更准）；事件簿裁剪到 72h。持久化 best-effort。
func (t *Tracker) NoteCap(ev Event) {
	now := t.now()
	key := eventKey(ev)
	t.mu.Lock()
	replaced := false
	for i := range t.events {
		if eventKey(t.events[i]) == key {
			if ev.At.After(t.events[i].At) {
				t.events[i].At = ev.At
			}
			replaced = true
			break
		}
	}
	if !replaced {
		if ev.At.IsZero() {
			ev.At = now // 调用方没给撞线时刻就按当前时刻记（预算按撞线日期分桶，不能丢）
		}
		t.events = append(t.events, ev)
	}
	t.trimLocked(now)
	t.divDirty.Store(true) // 事件簿变了：后台协程下一拍重建快照（热路径不重建）
	t.mu.Unlock()
	if err := t.save(); err != nil {
		// 持久化是优化不是正确性：丢了下次撞线重新学。调用方（请求路径）不打日志，
		// 静默降级——与 safefile 的哲学一致，别让辅助层把主链路吵脏。
		_ = err
	}
}

func eventKey(ev Event) string {
	return ev.UID + "\x00" + ev.Model + "\x00" + ev.Reset.UTC().Format(time.RFC3339Nano)
}

// trimLocked 裁掉 72h 前的旧事件（调用方持锁）。
func (t *Tracker) trimLocked(now time.Time) {
	keep := now.Add(-keepDuration)
	out := t.events[:0]
	for _, ev := range t.events {
		if ev.At.After(keep) {
			out = append(out, ev)
		}
	}
	t.events = out
}

// Events 返回事件副本（面板/调试用）。
func (t *Tracker) Events() []Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Event, len(t.events))
	copy(out, t.events)
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// windowStart 撞线样本的窗口起点 = max(上一个重置时刻, reset−24h)。
//
// 上游事实（实测）：窗口起点 = 重置时刻；预算 = 撞线往前 24h 的成功用量。
// 链式撞线（两次重置相隔 <24h）时，旧窗口的用量不进新样本——同一个 24h
// 不能被两份预算各算一遍。
func (t *Tracker) windowStart(ev Event) time.Time {
	var prev time.Time
	for _, other := range t.events {
		if other.UID == ev.UID && other.Model == ev.Model &&
			other.Reset.Before(ev.Reset) && other.Reset.After(prev) {
			prev = other.Reset
		}
	}
	start := ev.Reset.Add(-24 * time.Hour)
	if prev.After(start) {
		start = prev
	}
	return start
}

// sample 撞线样本 = [窗口起点, 撞线时刻] 的用量。调用方必须持锁
// （sample 读 t.events，与 Budget/Remaining 的持锁口径一致）。
func (t *Tracker) sample(ev Event) float64 {
	if t.used == nil {
		return 0
	}
	return float64(t.used(ev.UID, ev.Model, ev.Realm, t.windowStart(ev), ev.At))
}

// Budget 估计 (realm, model) 的 24h 预算。
//
// 算法（移植上游 _remaining_budgets）：
//  1. 样本按撞线当天的本地日期分桶（今天/昨天/前天）；
//  2. 同一天内，同账号多次撞线先求**账号均值**（一个账号算一个样本——同一账号
//     连续撞线是同一份预算的重复观测，不是更大的预算）；
//  3. 跨账号平均 → {avg, min, max, n}；
//  4. 跨天加权 6/3/1，只在有样本的天之间归一。
//
// 必须持锁（读 t.events 并调用 sample）。
func (t *Tracker) budgetLocked(realm, model string, now time.Time) (Budget, bool) {
	perDay := make(map[int]map[string][]float64) // dayOffset → uid → 账号内样本
	for _, ev := range t.events {
		if ev.Model != model || ev.Realm != realm {
			continue
		}
		offset := localDayOffset(now, ev.At)
		if offset < 0 || offset > 2 {
			continue
		}
		day := perDay[offset]
		if day == nil {
			day = map[string][]float64{}
			perDay[offset] = day
		}
		day[ev.UID] = append(day[ev.UID], t.sample(ev))
	}
	if len(perDay) == 0 {
		return Budget{}, false
	}

	var wsum, avgSum float64
	var lo, hi float64
	n := 0
	first := true
	for offset, accounts := range perDay {
		var dayAvg float64
		for _, samples := range accounts {
			var sum float64
			for _, s := range samples {
				sum += s
			}
			mean := sum / float64(len(samples))
			dayAvg += mean
			if first || mean < lo {
				lo = mean
			}
			if first || mean > hi {
				hi = mean
			}
			first = false
		}
		dayAvg /= float64(len(accounts))
		w := dayWeights[offset]
		avgSum += w * dayAvg
		wsum += w
		n += len(accounts)
	}
	if wsum <= 0 {
		return Budget{}, false
	}
	return Budget{Avg: avgSum / wsum, Min: lo, Max: hi, N: n}, true
}

// Budget 是 budgetLocked 的公开口（面板/测试用）。
func (t *Tracker) Budget(realm, model string) (Budget, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.budgetLocked(realm, model, t.now())
}

// localDayOffset ev 相对 now 的本地日期差（0 = 今天，1 = 昨天，2 = 前天）。
func localDayOffset(now, ev time.Time) int {
	nYear, nMon, nDay := now.Date()
	eYear, eMon, eDay := ev.Date()
	nDate := time.Date(nYear, nMon, nDay, 0, 0, 0, 0, now.Location())
	eDate := time.Date(eYear, eMon, eDay, 0, 0, 0, 0, ev.Location())
	return int(nDate.Sub(eDate) / (24 * time.Hour))
}

// remainingLocked 是 Remaining 的无锁内层（调用方必须已持锁——buildDivLocked
// 在锁内逐对调用它，而 sync.Mutex 不可重入，所以公开口与内层必须分开）。
func (t *Tracker) remainingLocked(uid, model string, now time.Time) (used float64, b Budget, ok bool, cooling, estimated bool) {
	var latest, cool Event
	hasLatest, hasCool := false, false
	for _, ev := range t.events {
		if ev.UID != uid || ev.Model != model {
			continue
		}
		if ev.Reset.After(now) {
			if !hasCool || ev.Reset.Before(cool.Reset) {
				cool = ev
				hasCool = true
			}
			continue
		}
		if !hasLatest || ev.Reset.After(latest.Reset) {
			latest = ev
			hasLatest = true
		}
	}

	if hasCool {
		cooling = true
		end := cool.At
		if now.Before(end) {
			end = now
		}
		if t.used != nil {
			used = float64(t.used(uid, model, cool.Realm, t.windowStart(cool), end))
		}
		return used, Budget{}, false, true, false
	}
	if !hasLatest {
		if t.used != nil {
			used = float64(t.used(uid, model, "", now.Add(-24*time.Hour), now))
		}
		return used, Budget{}, false, false, true
	}
	start := latest.Reset
	anchor := latest.Reset
	if s := now.Add(-24 * time.Hour); s.After(start) {
		start = s
	}
	estimated = anchor.Before(now.Add(-24 * time.Hour))
	if t.used != nil {
		used = float64(t.used(uid, model, latest.Realm, start, now))
	}
	b, ok = t.budgetLocked(latest.Realm, model, now)
	return used, b, ok, false, estimated
}

// Remaining 是 remainingLocked 的公开口（面板/调试用）。
func (t *Tracker) Remaining(uid, model string) (used float64, b Budget, ok bool, cooling, estimated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.remainingLocked(uid, model, t.now())
}

// Div 选号除数（1 = 不降权）。选号热路径调用：**只做一次原子读**，绝不重建快照
// （重建由后台协程 Start / Refresh 负责）；快照未就绪时返回 1（不猜）。
func (t *Tracker) Div(uid, model string) int {
	if !t.Enabled() {
		return 1
	}
	snap := t.divSnap.Load()
	if snap == nil {
		return 1
	}
	d, _ := snap.div[uid+"\x00"+model]
	if d < 1 {
		return 1
	}
	return d
}

// Refresh 立即重建一次除数快照（启动预热 / 测试 / 事件簿刚变脏时用）。
func (t *Tracker) Refresh() {
	if !t.Enabled() {
		t.divSnap.Store(nil)
		return
	}
	now := t.now()
	t.mu.Lock()
	m := t.buildDivLocked(now)
	t.mu.Unlock()
	t.divSnap.Store(&divSnapshot{at: now, div: m})
	t.divDirty.Store(false)
}

// Start 后台预计算除数快照：每 divCheckInterval 检查一次，快照过期（divSnapshotTTL）
// 或事件簿变脏就重建。ctx 取消即退出。热路径（Div）因此永远只读原子指针。
func (t *Tracker) Start(ctx context.Context) {
	t.Refresh()
	tk := time.NewTicker(divCheckInterval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			snap := t.divSnap.Load()
			if t.divDirty.Load() || snap == nil || time.Since(snap.at) > divSnapshotTTL {
				t.Refresh()
			}
		}
	}
}

// buildDivLocked 全量重算除数快照（调用方持锁；内层走 remainingLocked，
// 不碰带锁的公开口）。只对出现过的 (uid, model) 对出除数——没撞过线的组合
// 从没进过事件簿，Div 查不到就落 1，正好是「不猜」的语义。
func (t *Tracker) buildDivLocked(now time.Time) map[string]int {
	out := map[string]int{}
	type pair struct{ uid, model, realm string }
	seen := map[pair]bool{}
	for _, ev := range t.events {
		p := pair{ev.UID, ev.Model, ev.Realm}
		if seen[p] {
			continue
		}
		seen[p] = true
		used, b, ok, cooling, _ := t.remainingLocked(p.uid, p.model, now)
		out[p.uid+"\x00"+p.model] = divFrom(used, b, ok, cooling)
	}
	return out
}

// divFrom 由 (用量, 预算, 冷却) 算除数带。独立成函数便于直接表驱动测试。
func divFrom(used float64, b Budget, ok, cooling bool) int {
	if cooling {
		return 4
	}
	if !ok || b.Avg <= 0 {
		return 1
	}
	remaining := b.Avg - used
	if remaining < 0 {
		remaining = 0
	}
	ratio := remaining / b.Avg
	switch {
	case ratio <= bandNear0:
		return 4
	case ratio <= bandNear1:
		return 3
	case ratio <= bandNear2:
		return 2
	default:
		return 1
	}
}

// ---------------------------------------------------------------- 持久化

type stateFile struct {
	Schema int     `json:"schema"`
	Events []Event `json:"events"`
}

const stateSchema = 1

// save 原子落盘（唯一临时文件 + rename）。
//
// 两个并发缺陷都在这里修掉：
//   - 固定 t.path+".tmp" → 两个并发写往同一个文件里交错写，rename 出去的是半截
//     JSON，下次 LoadEvents 解析失败 = 事件簿整份丢失（预算历史清零）。改成
//     os.CreateTemp 同目录唯一名。
//   - 快照在锁外取 → 后落盘的那次可能带着更旧的事件簿覆盖新的。改成在 saveMu
//     内取快照，落盘顺序与快照顺序一致。
func (t *Tracker) save() error {
	if t.path == "" {
		return nil
	}
	t.saveMu.Lock()
	defer t.saveMu.Unlock()

	t.mu.Lock()
	events := make([]Event, len(t.events))
	copy(events, t.events)
	t.mu.Unlock()

	doc := stateFile{Schema: stateSchema, Events: events}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(t.path)
	if dir == "" || dir == "." {
		dir = "."
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(t.path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		cleanup()
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, t.path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// LoadEvents 从盘恢复事件簿（main 启动时调用）。损坏/未知 schema/超龄事件
// 一律拒收，绝不 panic——预测层是辅助功能，不值得为它起不来。
func (t *Tracker) LoadEvents() error {
	if t.path == "" {
		return nil
	}
	raw, err := os.ReadFile(t.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var doc stateFile
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Schema != stateSchema {
		return nil
	}
	now := t.now()
	kept := make([]Event, 0, len(doc.Events))
	for _, ev := range doc.Events {
		if ev.UID == "" || ev.Model == "" || ev.Reset.IsZero() || ev.At.IsZero() {
			continue
		}
		if now.Sub(ev.At) > keepDuration {
			continue
		}
		kept = append(kept, ev)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].At.Before(kept[j].At) })
	t.mu.Lock()
	t.events = kept
	t.mu.Unlock()
	return nil
}
