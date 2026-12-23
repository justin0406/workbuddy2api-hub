// tpm.go 单账号每分钟 Token 数上限（pool.max_tpm 管国内版、pool.max_tpm_global 管国际版，
// 0 = 不限）。
//
// 机制：按**最近 60 秒滑动窗口**事后记账——只在 RecordTokenUsage 里用上游返回的真实
// token 数写入样本（不用本地分词估算，失败请求没有 usage 观测、也就不会虚扣）。窗口内
// 累计达到上限时，该号与「在途占满」同等判为「号忙」：三条选号路径（正常 pick /
// 全冷却兜底 fallback_earliest_expiry / 粘性 PickByUIDForModel）一律跳过它；能接的号都
// 忙时由既有 slotwait 排队（SlotWaitForRealm → waitForSlot 轮询）等窗口自然滑出后唤醒。
//
// 为什么必须三条路径一致：本仓反复踩过「healthz/可用集合报不可用、真请求却还选得到」
// 的口径裂缝（见 pick.go 兜底路径与 state.go ServableForRealm 的注释）。TPM 判据挂同一
// 位置（selectable + 兜底 continue + SlotWaitForRealm/ServableForRealm），不新造一套闸门。
//
// 运行态、不持久化：重启后从零记起（上游限流窗口本身也是易失的，跨重启续账只会误伤）。
// 只在开着上限时记录——不限时零分配（连样本切片都不建）。
package pool

import (
	"sync"
	"time"
)

// tpmWindow 滑动窗口的长度：最近 60 秒。
const tpmWindow = time.Minute

// tpmSample 单次成功返回记入滑动窗口的 token 样本。
type tpmSample struct {
	at     time.Time
	tokens int64
}

// tpmCounter 一个号最近 60 秒内的 token 消耗样本（按时间先后排）及窗口累加和。
// 自身带锁：记账与判满可能来自不同 goroutine（RecordTokenUsage 持 p.mu 写锁，
// 但单测与未来调用点未必同锁），样本读写必须自洽。
type tpmCounter struct {
	mu      sync.Mutex
	samples []tpmSample
	sum     int64
	// reserved 在途请求的**预扣**（按预估 prompt token 数），按时间先后排。
	// 纯事后记账挡不住突发并发：N 个请求同时进来时窗口还是空的，全部先通过 selectable，
	// token 回来才把窗口顶满 —— 上限形同虚设。预扣让「已经发出去、还没回来」的请求
	// 也占额度；响应后由 reconcile 用真实值校正（多退少补），失败请求的预扣随窗口滑出。
	reserved []tpmSample
	rsum     int64
}

// pruneLocked 淘汰窗口外样本并同步扣减 sum（清空时 sum 归零防漂移）。调用方持 c.mu。
//
// 为什么「清空时归零」：逐条扣减在样本被并发/异常改动时会漂出真实值，而窗口全空时
// 真实值必然是 0——用归零把漂移的误差上限钳在「窗口内还有样本」的那一段。
// 变异判据：删掉 `c.sum = 0` 归零分支（或把 cut 算成 now）→ TestTPMCounterWindow 的
// 「全部滑出后应归零」与「滑出后应剩 1 条 400」断言必红。
func (c *tpmCounter) pruneLocked(now time.Time) {
	cut := now.Add(-tpmWindow)
	i := 0
	for i < len(c.samples) && !c.samples[i].at.After(cut) {
		c.sum -= c.samples[i].tokens
		i++
	}
	if i > 0 {
		c.samples = append(c.samples[:0], c.samples[i:]...)
	}
	if len(c.samples) == 0 {
		c.sum = 0
		if cap(c.samples) > 128 {
			c.samples = nil // 长跑后的大数组还给 GC，避免单号常驻内存
		}
	} else if c.sum < 0 {
		c.sum = 0
	}
	// 预扣同样按窗口滑出：请求失败/进程卡住时不会永久占着额度。
	j := 0
	for j < len(c.reserved) && !c.reserved[j].at.After(cut) {
		c.rsum -= c.reserved[j].tokens
		j++
	}
	if j > 0 {
		c.reserved = append(c.reserved[:0], c.reserved[j:]...)
	}
	if len(c.reserved) == 0 {
		c.rsum = 0
		if cap(c.reserved) > 128 {
			c.reserved = nil
		}
	} else if c.rsum < 0 {
		c.rsum = 0
	}
}

// full 窗口内累计 token 已达到 limit；limit <= 0 不限（恒 false，且不碰样本）。
func (c *tpmCounter) full(limit int64, now time.Time) bool {
	if limit <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	// 预扣也算：已经发出去、还没回来的请求同样占额度。
	return c.sum+c.rsum >= limit
}

// add 在开着上限且 tokens > 0 时写入一条样本；limit <= 0 不限、也不记（零分配）。
func (c *tpmCounter) add(limit, tokens int64, now time.Time) {
	if limit <= 0 || tokens <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	c.samples = append(c.samples, tpmSample{at: now, tokens: tokens})
	c.sum += tokens
}

// reserve 在途请求的预估 token 预扣（limit<=0 或 tokens<=0 时什么都不做）。
func (c *tpmCounter) reserve(limit, tokens int64, now time.Time) {
	if limit <= 0 || tokens <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	c.reserved = append(c.reserved, tpmSample{at: now, tokens: tokens})
	c.rsum += tokens
}

// reconcile 响应回来：结清最早一条预扣，并按真实 token 数记账（多退少补）。
// 没有预扣可结（预扣未启用/已滑出）时退化为 add。
func (c *tpmCounter) reconcile(limit, tokens int64, now time.Time) {
	if limit <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	if len(c.reserved) > 0 {
		c.rsum -= c.reserved[0].tokens
		c.reserved = c.reserved[1:]
		if c.rsum < 0 {
			c.rsum = 0
		}
	}
	if tokens > 0 {
		c.samples = append(c.samples, tpmSample{at: now, tokens: tokens})
		c.sum += tokens
	}
}

// deltaTokens 提取本次尝试计入 TPM 滑动窗的真实 token 数：优先 TotalTokens，
// 缺失或非正时回落 PromptTokens + CompletionTokens；无有效观测（如失败请求）返回 0。
//
// 为什么优先 TotalTokens：上游 total 是权威口径，本地相加在缓存命中等场景会与它不一致；
// 为什么非正也要回落：上游偶尔只给 prompt/completion，此时 total 缺失/为 0 并不是
// 「这次没花 token」，按 0 记会让上限形同虚设。
func deltaTokens(delta TokenUsageDelta) int64 {
	if delta.HasTotalTokens && delta.TotalTokens > 0 {
		return delta.TotalTokens
	}
	var sum int64
	if delta.HasPromptTokens && delta.PromptTokens > 0 {
		sum += delta.PromptTokens
	}
	if delta.HasCompletionTokens && delta.CompletionTokens > 0 {
		sum += delta.CompletionTokens
	}
	return sum
}

// tpmLimit 账号所在域的每分钟 Token 上限；0 = 不限。调用方需已持 p.mu（读锁或写锁）。
//
// 与 inFlightLimit 的分档口径**不同**：在途上限的 global 档未设置时回落国内档（并发
// 压低是安全方向），而 TPM 两档各管各的域、**不互相回落**——「国际版不限」是运维显式
// 写下的 0，回落成国内档会把「没设限」悄悄变成「按国内档限」，是更难发现的口径事故。
func (p *Pool) tpmLimit(e *entry) int64 {
	if e.a.Realm() == "global" {
		return p.maxTPMGlobal
	}
	return p.maxTPM
}

// tpmFull 报告账号最近 60 秒的 token 累计是否已达上限（等同「在途占满」的号忙判据）。
// 调用方需已持 p.mu；上限关闭（0 = 不限）时恒 false 且零分配。
func (p *Pool) tpmFull(e *entry, now time.Time) bool {
	limit := p.tpmLimit(e)
	if limit <= 0 {
		return false
	}
	c := p.tpm[e.a.UID]
	if c == nil {
		return false // 没有样本 = 本窗口没烧过 token
	}
	return c.full(limit, now)
}

// noteTPM 把一次尝试的上游真实 token 数记进该号的滑动窗口。调用方需已持 p.mu 写锁
// （RecordTokenUsage 满足）。上限关闭或本次无有效 token 观测时什么都不做。
//
// 变异判据：把本函数从 RecordTokenUsage 里删掉 → TestTPMSelectionPaths 的「TPM 到上限
// 的号必须被三条路径跳过」全部红（记不上账就永远判不满）。
func (p *Pool) noteTPM(e *entry, delta TokenUsageDelta) {
	limit := p.tpmLimit(e)
	tokens := deltaTokens(delta)
	if limit <= 0 || tokens <= 0 {
		return
	}
	uid := e.a.UID
	c := p.tpm[uid]
	if c == nil {
		if p.tpm == nil {
			p.tpm = map[string]*tpmCounter{}
		}
		c = &tpmCounter{}
		p.tpm[uid] = c
	}
	c.reconcile(limit, tokens, time.Now()) // 结清一条预扣 + 按真实值记账
	// 惰性清扫：账号被移出池（SyncToDir/Remove 等）后计数器不该常驻。
	// 只在表比池大时扫一遍——正常情况下两者等长，O(1) 判定即跳过。
	if len(p.tpm) > len(p.byUID) {
		for u := range p.tpm {
			if _, ok := p.byUID[u]; !ok {
				delete(p.tpm, u)
			}
		}
	}
}

// TPMWindowTokens 透出该号最近 60 秒窗口内已记账的 token 累计（上限关闭时恒 0）。
//
// 当前**没有生产调用方**：面板账号行与 /status 都没有透出 TPM 用量，运维要看「这个号
// 为什么一直选不到」只能靠 NoPick 的 in_flight_full 计数反推。本方法目前只被 tpm_test.go
// 用来断言窗口语义（剪枝、漂移守卫、跨窗口累计）。要接观测面时注意：statusOf 已持
// p.mu，**不能**在它里面调本方法（RWMutex 不可重入），需要先拆一个不带锁的内部版本。
func (p *Pool) TPMWindowTokens(uid string) int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return 0
	}
	limit := p.tpmLimit(e)
	if limit <= 0 {
		return 0
	}
	c := p.tpm[uid]
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(time.Now())
	return c.sum
}
