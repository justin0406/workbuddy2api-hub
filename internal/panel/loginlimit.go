package panel

// 登录失败限速（本仓新增）：面板口令是**人脑记的凭据**，爆破面远大于高熵 API key。
// 基座原来只有「密钥不对 → 401」，没有失败计数——公网部署下 401 可以无限刷。
//
// 作用域：只在口令（password_hash）模式下计数。api_key 模式维持基座行为
// （不限速）：那是一台机器随机生成的凭据，逐条尝试在算力上不可行；而既有
// 面板/客户端会在 401 后原样重试，限速反而把正常用户挡在门外。
//
// 语义：按远端 IP 滑动窗口计数。窗口内失败满 maxFails 次 → 封禁 block；
// 连续进入封禁时长翻倍（封顶 maxBlock），升级态跨窗口保留（安静一会儿不会
// 把封禁时长「练回」基础值），只有登录成功或长期不活动（gcAfter）才清零。
// 状态在进程内、重启清零——封禁的意思是「现在先别试」，与 restrict.go 的
// 11140 连坐保护同一哲学：不需要跨重启的持久化。
//
// 为什么不做全局计数：家宽/NAT 出口下多个真实用户共享一个 IP，全局计数会让
// 一个人忘口令把全家锁在门外；按 IP + 封禁时长翻倍已经足够拦住自动化爆破。

import (
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	loginMaxFails  = 5                // 窗口内第 5 次失败触发封禁
	loginWindow    = 10 * time.Minute // 失败计数的滑动窗口
	loginBaseBlock = 15 * time.Minute // 首次封禁时长
	loginMaxBlock  = time.Hour        // 连续封禁的时长上限
	loginGCAfter   = 24 * time.Hour   // 多久没有任何交互就整条丢弃

	// loginGlobalMaxFailsDefault 全局（不区分 IP）窗口内失败上限的缺省值。
	// 按 IP 分桶挡不住「每请求换一个假 XFF / 扫段换 IP」的分布式爆破：每个桶都凑不满
	// 5 次。超过这个总数就整体封禁（时长同样翻倍、封顶 loginMaxBlock）。
	// 可用 WB2A_PANEL_LOGIN_GLOBAL_MAX_FAILS 覆盖（0 = 关闭全局闸）。
	loginGlobalMaxFailsDefault = 100

	// loginMaxEntries 分桶表硬上限：超过就按最久未交互淘汰（先淘汰未封禁的）。
	// 旧实现只有「>4096 才清扫且只删 24h 无交互条目」——百万级伪造 IP 会把表撑到
	// 100MB 常驻，且每次请求都 O(n) 扫全表。
	loginMaxEntries = 8192
	// loginSweepInterval 全表清扫的最小间隔：超阈值后最多每分钟扫一次，不是每请求都扫。
	loginSweepInterval = time.Minute
)

type loginLimiter struct {
	mu      sync.Mutex
	entries map[string]*loginFail
	now     func() time.Time // 测试注入

	lastSweep time.Time // 上次全表清扫时刻（节流用）

	// 全局失败闸（不区分 IP）。
	globalMaxFails     int
	globalFails        int
	globalWindowStart  time.Time
	globalBlockedUntil time.Time
	globalBlockDur     time.Duration
}

const loginSweepThreshold = 4096

// loginSweepThreshold 超过这么多条就做一次全表清扫。表是按远端 IP 分桶的：
// 公网部署下扫段/换 IP 的爆破会不断写入新 key，而单条记录只在「同一 IP 再次
// 出现」时才被顺手 GC —— 没有全表清扫时表只增不减。阈值取 4096：正常部署
// 远达不到，攻击批量刷也不会让内存无界增长。

type loginFail struct {
	lastSeen     time.Time     // 最近一次交互（allow / 失败），GC 依据
	windowStart  time.Time     // 当前失败窗口起点
	fails        int           // 窗口内失败次数
	blockedUntil time.Time     // 封禁截止（零值 = 未封禁）
	blockDur     time.Duration // 下次封禁的时长（连续封禁翻倍，封顶 maxBlock）
}

func newLoginLimiter() *loginLimiter {
	max := loginGlobalMaxFailsDefault
	if v := os.Getenv("WB2A_PANEL_LOGIN_GLOBAL_MAX_FAILS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			max = n
		}
	}
	return &loginLimiter{
		entries:        map[string]*loginFail{},
		now:            time.Now,
		globalMaxFails: max,
		globalBlockDur: loginBaseBlock,
	}
}

// maybeSweepLocked 在条目数超过阈值时清掉长期无交互的桶（封禁中的保留）。
// 调用方须持有 l.mu。
//
// 两条限制避免旧实现的「每请求 O(n) 扫全表」：
//   - 最多每 loginSweepInterval 扫一次；
//   - 表本身有硬上限（trimLocked），清扫只是回收内存的常规手段。
func (l *loginLimiter) maybeSweepLocked(now time.Time) {
	if len(l.entries) <= loginSweepThreshold {
		return
	}
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < loginSweepInterval {
		return
	}
	l.lastSweep = now
	for ip, e := range l.entries {
		if now.Before(e.blockedUntil) {
			continue
		}
		if now.Sub(e.lastSeen) > loginGCAfter {
			delete(l.entries, ip)
		}
	}
}

// trimLocked 分桶表硬上限：超限时按最久未交互淘汰到 7/8 水位（留滞回区间，避免
// 每次请求都触发 O(n) 淘汰）。未封禁的先淘汰，全在封禁中才动封禁中的。调用方须持有 l.mu。
//
// 一次性收集+排序（O(n log n)）而不是「每删一条扫一遍全表」（旧实现 8192→7168
// 约 7.8M 次 map 迭代，持锁 20–100ms，可被周期性触发）。
func (l *loginLimiter) trimLocked(now time.Time) {
	if len(l.entries) <= loginMaxEntries {
		return
	}
	target := loginMaxEntries * 7 / 8
	type victim struct {
		ip       string
		lastSeen time.Time
		blocked  bool
	}
	all := make([]victim, 0, len(l.entries))
	for ip, e := range l.entries {
		all = append(all, victim{ip: ip, lastSeen: e.lastSeen, blocked: now.Before(e.blockedUntil)})
	}
	// 未封禁的排在前面优先淘汰；同类按 lastSeen 升序（更久未交互先走），
	// lastSeen 相同按 ip 定序保证结果可复现。
	sort.Slice(all, func(i, j int) bool {
		if all[i].blocked != all[j].blocked {
			return !all[i].blocked
		}
		if !all[i].lastSeen.Equal(all[j].lastSeen) {
			return all[i].lastSeen.Before(all[j].lastSeen)
		}
		return all[i].ip < all[j].ip
	})
	n := len(all) - target
	if n > len(all) {
		n = len(all)
	}
	for i := 0; i < n; i++ {
		delete(l.entries, all[i].ip)
	}
}

// allow 返回是否放行；被拦时返回还剩多久解封（调用方据此写 Retry-After）。
func (l *loginLimiter) allow(ip string) (bool, time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.maybeSweepLocked(now)
	l.trimLocked(now)
	// 全局闸：不区分 IP。分布式爆破（每请求换假 XFF / 扫段换 IP）凑不满单桶 5 次，
	// 但总数到点就整体封禁。
	if l.globalMaxFails > 0 && now.Before(l.globalBlockedUntil) {
		return false, l.globalBlockedUntil.Sub(now)
	}
	e, ok := l.entries[ip]
	if !ok {
		return true, 0
	}
	// 封禁中的请求直接拒绝，其余状态一律不动（不给爆破方任何推进机会）。
	if now.Before(e.blockedUntil) {
		return false, e.blockedUntil.Sub(now)
	}
	// 长期没动静：整条丢弃（升级态一并清零——攻击者收手一天，防御也回位）。
	if now.Sub(e.lastSeen) > loginGCAfter {
		delete(l.entries, ip)
		return true, 0
	}
	// 失败窗口过期：清零计数，但保留 blockDur 升级态。
	if now.Sub(e.windowStart) > loginWindow {
		e.fails = 0
		e.windowStart = now
	}
	return true, 0
}

func (l *loginLimiter) recordFailure(ip string) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.maybeSweepLocked(now)
	l.trimLocked(now)
	// 全局失败计数（不区分 IP）。
	if l.globalMaxFails > 0 {
		if l.globalFails == 0 || now.Sub(l.globalWindowStart) > loginWindow {
			l.globalWindowStart = now
			l.globalFails = 0
		}
		l.globalFails++
		if l.globalFails >= l.globalMaxFails {
			l.globalBlockedUntil = now.Add(l.globalBlockDur)
			if l.globalBlockDur < loginMaxBlock {
				l.globalBlockDur *= 2
			}
			l.globalFails = 0
		}
	}
	e := l.entries[ip]
	if e == nil {
		e = &loginFail{windowStart: now, blockDur: loginBaseBlock}
		l.entries[ip] = e
	}
	e.lastSeen = now
	if e.fails == 0 || now.Sub(e.windowStart) > loginWindow {
		e.windowStart = now
		e.fails = 0
	}
	e.fails++
	if e.fails >= loginMaxFails {
		e.blockedUntil = now.Add(e.blockDur)
		if e.blockDur < loginMaxBlock {
			e.blockDur *= 2 // 连续封禁翻倍；已在封顶时不再翻
		}
		e.fails = 0
	}
}

// recordSuccess 清掉该 IP 的全部失败状态。已干净时是 no-op（轮询路径常态）。
func (l *loginLimiter) recordSuccess(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.entries[ip]; ok {
		delete(l.entries, ip)
	}
	// 一次真实成功说明不是爆破：全局失败计数归零（已生效的全局封禁不解除）。
	l.globalFails = 0
}

func (l *loginLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}
