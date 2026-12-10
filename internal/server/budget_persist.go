// budget_persist.go 当日积分闸的落盘与恢复。
//
// 为什么必须落盘：budget 原先是纯内存，进程一重启 used 归零，当日上限可以靠
// 「重启一次」绕过——运维随手重启就等于给自己发了一份新额度。落盘后重启接着算，
// 跨日重启仍然从 0 起（day 校验），口径不变。
//
// 路径沿用 stateSibling(cfg.StateFile, "budget.json") 的约定，不新增配置项。
// 写盘频率：dirty 标志 + 1s 节流的后台 goroutine + safefile.WriteKeep
// （同目录 .tmp → fsync → rename，并留 .bak）。不做每请求同步写：那是把积分闸
// 变成磁盘闸，SSE 长连接下每请求一次 fsync 会直接拖垮吞吐。
//
// 读坏文件一律容错：解析失败当作「无历史」继续（闸不能因为状态文件坏了就拒绝
// 启动），但在日志里说一句，别让「额度被悄悄清零」成为排查黑洞。
package server

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/safefile"
)

// budgetFlushInterval 落盘节流间隔。1s 足够把重启损失压到「最多 1 秒的扣费」，
// 又远小于任何一次真实请求的结算周期。
const budgetFlushInterval = time.Second

// budgetState 落盘内容。字段与 budget.go 的运行时字段一一对应，
// pending/reserve 不落盘：在途请求随进程一起消失（它们没结算，也没有依据重放），
// reserve 是自学习值，重启回到冷启动基线更保守。
type budgetState struct {
	Day           string              `json:"day"`
	Used          float64             `json:"used"`
	Burst         []budgetStateSample `json:"burst,omitempty"`
	CacheStreak   int                 `json:"cache_streak,omitempty"`
	CacheCoolTill string              `json:"cache_cool_till,omitempty"`
	Rejected      int64               `json:"rejected,omitempty"`
	LastReject    string              `json:"last_reject,omitempty"`
}

type budgetStateSample struct {
	At     string  `json:"at"`
	Credit float64 `json:"credit"`
}

// SetBudgetState 由 main 装配期调用：挂上落盘路径、恢复当日历史、起后台 flush。
// 恢复失败只记日志（见 loadState），装配继续。
func (h *Handler) SetBudgetState(path string) {
	if h == nil || h.budget == nil {
		return
	}
	h.budget.setStatePath(path)
}

// FlushBudget 立即落盘（进程退出/监听失败兜底；与 pool.Flush 的用法对齐）。
func (h *Handler) FlushBudget() {
	if h == nil {
		return
	}
	h.budget.flushState(true)
}

// CloseBudget 停掉后台 flush 并做最后一次落盘。进程退出前调用：
// 先停 goroutine 再 flush，避免「最后一次快照被更早的 tick 覆盖写回」。
func (h *Handler) CloseBudget() {
	if h == nil {
		return
	}
	h.budget.closeState()
}

func (b *dailyBudget) setStatePath(path string) {
	if b == nil || path == "" {
		return
	}
	b.loadState(path)
	b.mu.Lock()
	b.statePath = path
	start := b.stopFlush == nil
	if start {
		b.stopFlush = make(chan struct{})
		b.flushDone = make(chan struct{})
	}
	b.mu.Unlock()
	if !start {
		return
	}
	go b.flushLoop()
}

func (b *dailyBudget) flushLoop() {
	defer close(b.flushDone)
	t := time.NewTicker(budgetFlushInterval)
	defer t.Stop()
	for {
		select {
		case <-b.stopFlush:
			return
		case <-t.C:
			b.flushState(false)
		}
	}
}

// closeState 幂等：停 goroutine（等它退出）→ 强制落一次。
func (b *dailyBudget) closeState() {
	if b == nil {
		return
	}
	b.mu.Lock()
	stop, done := b.stopFlush, b.flushDone
	b.mu.Unlock()
	if stop == nil {
		return
	}
	b.stopOnce.Do(func() { close(stop) })
	if done != nil {
		<-done
	}
	b.flushState(true)
}

// flushState 快照 → 清 dirty → 写盘。force=true 时即使不 dirty 也写（关停兜底）。
//
// flushMu 覆盖整段：没有它时后台 tick 可能先取快照、面板/关停的 flush 后取快照
// 但先写完，慢的那次把更新的数据从磁盘上覆盖掉（内存是对的、磁盘停在旧快照）。
func (b *dailyBudget) flushState(force bool) {
	if b == nil {
		return
	}
	b.flushMu.Lock()
	defer b.flushMu.Unlock()

	b.mu.Lock()
	if b.statePath == "" || (!b.dirtyState && !force) {
		b.mu.Unlock()
		return
	}
	snap := b.stateLocked(time.Now())
	path := b.statePath
	b.dirtyState = false
	b.mu.Unlock()

	raw, err := json.Marshal(snap)
	if err != nil {
		b.noteFlushFailure("序列化失败", err)
		return
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.noteFlushFailure("建目录失败", err)
			return
		}
	}
	if err := safefile.WriteKeep(path, raw, 0o600); err != nil {
		b.noteFlushFailure("原子替换失败", err)
	}
}

// noteFlushFailure 写盘失败时把 dirty 置回：否则这一轮改动在内存里等着，
// 下一轮 tick 直接跳过，直到关停才补写（崩在那个窗口就丢了）。
func (b *dailyBudget) noteFlushFailure(stage string, err error) {
	log.Printf("[budget] %s: %v（下轮重试）", stage, err)
	b.mu.Lock()
	b.dirtyState = true
	b.mu.Unlock()
}

// stateLocked 生成落盘快照。突发窗口先按当前时间裁一遍：文件里不留早已过窗的样本。
func (b *dailyBudget) stateLocked(now time.Time) budgetState {
	b.trimBurstLocked(now)
	st := budgetState{
		Day:         b.day,
		Used:        b.used,
		CacheStreak: b.cacheStreak,
		Rejected:    b.rejected,
		LastReject:  b.lastReject,
	}
	if !b.cacheCoolTill.IsZero() {
		st.CacheCoolTill = b.cacheCoolTill.UTC().Format(time.RFC3339Nano)
	}
	for _, s := range b.burst {
		st.Burst = append(st.Burst, budgetStateSample{
			At:     s.at.UTC().Format(time.RFC3339Nano),
			Credit: s.credit,
		})
	}
	return st
}

// loadState 恢复当日历史。三条例外路径都只记日志、按「无历史」继续：
// 文件不存在（首次启动）、读失败、解析失败。day 不是今天时整份丢弃——
// 跨日重启不该继承昨天的额度。
func (b *dailyBudget) loadState(path string) {
	raw, err := safefile.Read(path, nil)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("[budget] 读取 %s 失败，按无历史处理: %v", path, err)
		}
		return
	}
	var st budgetState
	if err := json.Unmarshal(raw, &st); err != nil {
		log.Printf("[budget] 解析 %s 失败，按无历史处理: %v", path, err)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked()
	// 变异判据：删掉这段 day 校验，重启就会把昨天的 used 当成今天的额度用掉。
	if st.Day != b.day {
		log.Printf("[budget] %s 记的是 %q，今天是 %q：不继承昨日额度", path, st.Day, b.day)
		return
	}
	b.used = st.Used
	if b.used < 0 {
		b.used = 0
	}
	b.burst = b.burst[:0]
	for _, s := range st.Burst {
		at, perr := time.Parse(time.RFC3339Nano, s.At)
		if perr != nil || s.Credit <= 0 {
			continue
		}
		b.burst = append(b.burst, budgetSample{at: at, credit: s.Credit})
	}
	b.trimBurstLocked(time.Now())
	b.cacheStreak = st.CacheStreak
	if st.CacheCoolTill != "" {
		if till, perr := time.Parse(time.RFC3339Nano, st.CacheCoolTill); perr == nil {
			b.cacheCoolTill = till
		}
	}
	b.rejected = st.Rejected
	b.lastReject = st.LastReject
	// 内存已经与文件一致，dirty 归零：否则启动第一秒就会白写一次。
	b.dirtyState = false
}
