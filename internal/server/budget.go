// budget.go 积分闸：当日累计上限 + 突发积分 + 连续低缓存率。
// 只加观测到的 usage.credit（缺失≠0）。按 CST 自然日惰性归零；当日累计落盘
// （见 budget_persist.go），重启后接着算，不让「重启一次」变成一份新额度。
package server

import (
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// cstDay 上游自然日（CST）日键，口径统一在 internal/cst。
func cstDay(t time.Time) string { return cst.Day(t) }

// 突发/缓存闸的固定口径。issue #229：hy4-preview 这类模型 140k 上下文一次对话 20+
// 积分、缓存率极低时，当日上限要烧到很晚才触发，来不及止血。
// shortcut: 窗口 5 分钟、连败 5 轮、触发后 60s 半开探测都写死；需要更细粒度再拆配置。
const (
	budgetBurstWindow = 5 * time.Minute
	budgetCacheStreak = 5
	budgetCacheCool   = 60 * time.Second

	// budgetReserveKeep 预留额 EWMA 的旧值权重。0.8 => 约 5 轮跟到新量级：
	// 够快，又不至于被单次异常扣费带飞。
	budgetReserveKeep = 0.8
	// budgetReserveDiv 冷启动预留额 = limit/budgetReserveDiv。上限 100 时按
	// 单请求 10 分预留，正好容纳 10 个并发大请求；有观测后交给 EWMA 逼近真实值。
	budgetReserveDiv = 10
)

// budgetSample 一次已观测扣费，供突发窗口求和。
type budgetSample struct {
	at     time.Time
	credit float64
}

// budgetTicket 一次 admit 的预留凭据。
//
// amount 是放行时按 reserve 预留的积分；day 是放行时的日键——跨日结算时这张票
// 属于昨天，而 rollLocked 已经把 pending 清零，settle 必须按 day 跳过退款，
// 否则 pending 会被扣成负数、把后面的预留额度凭空放大。
//
// once 保证同一张票只退一次：调用方用 defer settle(t,0,false) 兜底，正常路径
// 也可能结算一次，重复 settle 不能把 pending 扣两次。
type budgetTicket struct {
	amount float64
	day    string
	once   sync.Once
}

type dailyBudget struct {
	mu       sync.Mutex
	limit    float64
	day      string
	used     float64
	rejected int64

	// pending 已放行但未结算的预留额之和；reserve 单次请求的预留额（自学习 EWMA）。
	//
	// 为什么需要：used 只在请求结束时由 chatStat.done() 记账，N 个并发大上下文
	// 请求会同时看见 used<limit 而全部放行，结算时把当日上限打穿（单请求 20+
	// 积分、上限 100 时 10 个并发就到 200）。admit 在同一把锁内把「判 used+pending」
	// 与「pending += reserve」做成一步，放行额度从此是硬的；精度只影响「卡得准不准」，
	// 不再影响「会不会打穿」。
	pending float64
	reserve float64

	// 突发积分闸：budgetBurstWindow 内累计 credit 达到 burstLimit 即拒（0=关）。
	burstLimit float64
	burst      []budgetSample

	// 缓存率闸：连续 budgetCacheStreak 轮命中率低于 cacheLowRate（%，0=关）即拒。
	cacheLowRate  float64
	cacheStreak   int
	cacheCoolTill time.Time

	lastReject string // "burst" / "cache"，仅用于错误信息与面板诊断

	// shadow 试运行模式：闸门照常判定、照常记「本应拒绝」，但**不拦**。
	//
	// 为什么需要它：本仓三道闸（日累计 / 突发 / 缓存率）全是硬拦截，阈值又写死在配置里。
	// 调一个没验证过的阈值，唯一的反馈渠道是「用户被 429」——太贵。shadow 让运维先跑一段
	// 观察期：把会拦掉多少、拦的是哪道闸记进 /status 与日志，确认量级合理再转强制。
	//
	// rejected 与 shadowRejected 是两套计数，**不合并**：前者是「真被拒的请求数」（运维
	// 对账用），后者是「如果开强制本会被拒的数量」（调阈值用）。混在一起会让两边都失去意义。
	shadow         bool
	shadowRejected int64
	lastShadow     string
	lastShadowLog  time.Time

	// 落盘状态（budget_persist.go）：statePath 为空 = 纯内存（测试/裸用）。
	// dirty 只在真正改了持久化字段时置位；flush 走 1s 节流的后台 goroutine。
	flushMu    sync.Mutex // 串行化「快照+清 dirty+写盘」，避免慢写覆盖新快照
	statePath  string
	dirtyState bool
	stopFlush  chan struct{}
	flushDone  chan struct{}
	stopOnce   sync.Once
}

func newDailyBudget(limit float64) *dailyBudget {
	return &dailyBudget{limit: limit, day: cstDay(time.Now())}
}

func (b *dailyBudget) setLimit(limit float64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.limit = limit
	// 防呆：上限调小后旧 reserve 可能比 limit 还大，会让每个请求必然被拒；
	// 关闸（limit<=0）时 reserve 归零，重新开闸再从冷启动基线学起。
	if limit <= 0 {
		b.reserve = 0
	} else if b.reserve > limit {
		b.reserve = limit
	}
	b.mu.Unlock()
}

// setGuards 热改两道快速闸。<=0 关闭对应闸，已累计的窗与连败保留。
func (b *dailyBudget) setGuards(burstLimit, cacheLowRate float64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.burstLimit = burstLimit
	b.cacheLowRate = cacheLowRate
	b.mu.Unlock()
}

// withShadow 构造期设置试运行开关（启动走这条；运行中改走 SetBudgetShadow）。
func (b *dailyBudget) withShadow(on bool) *dailyBudget {
	if b != nil {
		b.shadow = on
	}
	return b
}

// setShadow 热切换试运行模式。切换不清任何计数。
func (b *dailyBudget) setShadow(on bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.shadow = on
	b.mu.Unlock()
}

// shouldRejectLocked 记录一次闸门命中，返回「调用方是否应当真的拒绝」。
//
// shadow 模式下返回 false（放行），但照样记 shadowRejected / lastShadow 并打日志——
// 试运行的价值全在这条记录上，不记录等于没开。
// 日志走 30s 节流：shadow 期间命中是常态，逐条打会把日志刷爆，反而看不见。
func (b *dailyBudget) shouldRejectLocked(reason, msg string) bool {
	b.dirtyState = true
	if !b.shadow {
		b.rejected++
		b.lastReject = reason
		return true
	}
	b.shadowRejected++
	b.lastShadow = reason
	if now := time.Now(); now.Sub(b.lastShadowLog) >= 30*time.Second {
		b.lastShadowLog = now
		log.Printf("budget shadow: 本应拒绝（%s）%s；累计 %d 次", reason, msg, b.shadowRejected)
	}
	return false
}

// shadowSnapshot 试运行观测：本应拒绝的累计次数 + 最近一次命中的闸门。
func (b *dailyBudget) shadowSnapshot() (on bool, hits int64, last string) {
	if b == nil {
		return false, 0, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.shadow, b.shadowRejected, b.lastShadow
}

// admit 过闸并预留额度：同一把锁内判 used+pending+reserve 是否超限，未超限才
// pending += reserve 并发出 ticket。返回 (ticket, 放行, 拒因)。
//
// 为什么判的是 used+pending+reserve 而不是 used+pending >= limit：只判「余量用满」
// 会放过「余量 5、预留 10」的请求，pending 一次性冲出 limit 一整个 reserve；
// 按「这次预留也得塞得下」判，任意时刻 used+pending <= limit 恒成立，
// 「放行数 × reserve」就有了硬上界。
//
// 代价是保守：used 只剩 5 而 reserve 学到 20 时，即便真实请求只要 1 分也会被拒。
// 这是有意的——积分闸宁可少放行，也不能让并发把上限打穿。
//
// 调用方**必须**无条件 settle(t,...)：ticket 不回退，pending 永不归零，
// 闸会在没有任何在途请求的情况下把自己锁死。
func (b *dailyBudget) admit() (*budgetTicket, bool, string) {
	if b == nil {
		return nil, true, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked()
	now := time.Now()
	if b.limit > 0 {
		r := b.reserveLocked()
		if b.used+b.pending+r > b.limit {
			if b.shouldRejectLocked("daily", fmt.Sprintf(
				"used %.2f + pending %.2f + reserve %.2f > limit %.2f", b.used, b.pending, r, b.limit)) {
				return nil, false, ""
			}
		}
	}
	if b.burstLimit > 0 {
		b.trimBurstLocked(now)
		sum := 0.0
		for _, s := range b.burst {
			sum += s.credit
		}
		if sum >= b.burstLimit {
			msg := fmt.Sprintf(
				"credit burst guard: %.2f credits within %s (limit %.2f); 该模型近期单位时间耗分过高，稍后再试",
				sum, budgetBurstWindow, b.burstLimit)
			if b.shouldRejectLocked("burst", msg) {
				return nil, false, msg
			}
		}
	}
	if b.cacheLowRate > 0 && b.cacheStreak >= budgetCacheStreak && now.Before(b.cacheCoolTill) {
		msg := fmt.Sprintf(
			"cache hit rate below %.1f%% for %d consecutive rounds; 前缀缓存未命中导致按全量计费，冷却 %s 后自动放行",
			b.cacheLowRate, b.cacheStreak, time.Until(b.cacheCoolTill).Truncate(time.Second))
		if b.shouldRejectLocked("cache", msg) {
			return nil, false, msg
		}
	}
	// 闸关（limit<=0）时不发 ticket、不累加 pending：关着就该零开销。
	if b.limit <= 0 {
		return nil, true, ""
	}
	t := &budgetTicket{amount: b.reserveLocked(), day: b.day}
	b.pending += t.amount
	return t, true, ""
}

// settle 结算一次请求：先退预留（按 ticket 幂等），再把观测到的 credit 记进 used，
// 并按 EWMA 更新 reserve。credit 只在 observed && credit > 0 时记账（缺失≠0）。
//
// t == nil 表示这次放行没有预留（add 兼容入口、闸关时放行、以及调用方兜底释放）：
// 只记账不退款。
//
// 同一 ticket 二次结算整次忽略：只跳过退款而照样记账的话，重复 settle(t,credit,true)
// 会把积分记两遍；兜底的 defer settle(t,0,false) 恰好是 0/false 看不出来，按票幂等最省心。
func (b *dailyBudget) settle(t *budgetTicket, credit float64, observed bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked()
	if t != nil {
		fresh := false
		t.once.Do(func() { fresh = true })
		if !fresh {
			return
		}
		b.releaseLocked(t)
	}
	b.recordLocked(credit, observed)
}

// releaseLocked 退回一张票的预留。票属于昨天时什么都不做：rollLocked 已经把
// pending 清零，再减一次会把它压成负数。
func (b *dailyBudget) releaseLocked(t *budgetTicket) {
	if t.day != b.day {
		return
	}
	b.pending -= t.amount
	if b.pending < 0 {
		b.pending = 0
	}
}

// recordLocked 记一次结算：used + 突发窗口 + reserve 自学习。三件事必须同锁内完成，
// 否则 reserve 会按「已经进过 used 的 credit」再学一遍，学得快慢取决于调度。
func (b *dailyBudget) recordLocked(credit float64, observed bool) {
	if !observed || credit <= 0 {
		return
	}
	b.used += credit
	b.learnReserveLocked(credit)
	if b.burstLimit > 0 {
		now := time.Now()
		b.trimBurstLocked(now)
		b.burst = append(b.burst, budgetSample{at: now, credit: credit})
	}
	b.dirtyState = true
}

// reserveLocked 当前生效的单次预留额。冷启动（还没观测到任何 credit）用
// limit/budgetReserveDiv 兜底；limit<=0（闸关）恒 0。
func (b *dailyBudget) reserveLocked() float64 {
	if b.limit <= 0 {
		return 0
	}
	if b.reserve <= 0 {
		return b.limit / budgetReserveDiv
	}
	if b.reserve > b.limit {
		return b.limit
	}
	return b.reserve
}

// learnReserveLocked reserve = 0.8*reserve + 0.2*credit。
// 防呆：上限钳到 limit——某次异常大的扣费若把 reserve 抬过 limit，
// 之后每个请求都必然被拒，闸就变成永久关闭了。
func (b *dailyBudget) learnReserveLocked(credit float64) {
	if b.limit <= 0 {
		b.reserve = 0
		return
	}
	cur := b.reserveLocked()
	next := budgetReserveKeep*cur + (1-budgetReserveKeep)*credit
	if next > b.limit {
		next = b.limit
	}
	b.reserve = next
}

// add 兼容入口：只记账、不退款。logging.go 的 chatStat.done() 仍在调它
// （真正的 credit 在请求结束时才知道，预留由调用方的 defer settle 释放）。
func (b *dailyBudget) add(credit float64, observed bool) {
	b.settle(nil, credit, observed)
}

// observeCache 记一轮缓存率。has=false（上游没给缓存字段）不参与判定，避免把
// 「模型不报缓存」误读成「零命中」。
func (b *dailyBudget) observeCache(hit, miss int64, has bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked()
	if !has || hit+miss <= 0 || b.cacheLowRate <= 0 {
		return
	}
	if float64(hit)/float64(hit+miss)*100 < b.cacheLowRate {
		b.cacheStreak++
		if b.cacheStreak >= budgetCacheStreak {
			b.cacheCoolTill = time.Now().Add(budgetCacheCool)
		}
		b.dirtyState = true
		return
	}
	if b.cacheStreak != 0 {
		b.cacheStreak = 0
		b.dirtyState = true
	}
}

func (b *dailyBudget) snapshot() (used, limit float64, rejected int64, lastReject string) {
	if b == nil {
		return 0, 0, 0, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked()
	return b.used, b.limit, b.rejected, b.lastReject
}

// budgetInflight 诊断读数：已放行未结算的预留额与当前单请求预留额。
// （只给测试与排查用：/status 与面板仍只看 used，见 handler.go 的 snapshot 调用。）
func (b *dailyBudget) budgetInflight() (pending, reserve float64) {
	if b == nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollLocked()
	return b.pending, b.reserveLocked()
}

// SetBudgetLimit 热改当日上限。<=0 关闭闸，已累计的 used 保留。
func (h *Handler) SetBudgetLimit(limit float64) {
	if h == nil || h.budget == nil {
		return
	}
	h.budget.setLimit(limit)
}

// SetBudgetShadow 热切换试运行模式：闸门照常判定并记「本应拒绝」，但不拦。
// 切换不清已累计的计数（观察期要能跨重启前的读数对比，切来切去也说得清）。
func (h *Handler) SetBudgetShadow(on bool) {
	if h == nil || h.budget == nil {
		return
	}
	h.budget.setShadow(on)
}

// SetBudgetGuards 热改突发/缓存闸。<=0 关闭对应闸。
func (h *Handler) SetBudgetGuards(burstLimit, cacheLowRate float64) {
	if h == nil || h.budget == nil {
		return
	}
	h.budget.setGuards(burstLimit, cacheLowRate)
}

func (b *dailyBudget) trimBurstLocked(now time.Time) {
	cut := now.Add(-budgetBurstWindow)
	i := 0
	for i < len(b.burst) && !b.burst[i].at.After(cut) {
		i++
	}
	if i > 0 {
		b.burst = b.burst[i:]
	}
}

func (b *dailyBudget) rollLocked() {
	if today := cstDay(time.Now()); today != b.day {
		b.day = today
		b.used = 0
		// 昨天的预留票在新的一天里不再有意义（票上的 day 会让 settle 跳过退款），
		// 这里直接清零，避免昨天的在途请求把今天的额度长期占住。
		b.pending = 0
		b.rejected = 0
		b.burst = nil
		b.cacheStreak = 0
		b.cacheCoolTill = time.Time{}
		b.lastReject = ""
		// 跨日必须重写文件：让盘上的 day 跟着走，下次重启才不会拿着昨天的 used 比对。
		b.dirtyState = true
	}
}
