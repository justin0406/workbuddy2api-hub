// conncap.go 跨 Transport 的 per-origin（scheme+host+port）出站连接并发上限。
//
// 为什么需要它（connpool.go 的下半场）：connpool.go 按账号凭据分出 N 个
// *http.Transport（身份隔离），每个派生池都是 base.Clone()。http.Transport 的
// MaxConnsPerHost **只约束单个实例**，N 个池打到同一 origin 时总连接数 = N ×
// MaxConnsPerHost，结构上无界。签到 / 余额 / 保活 / 模型目录 / chat 流式全轮询
// 同一批上游域，一次连接泄漏或一场重试风暴就能把同一 origin 的连接拉到数百
// （fd、上游 WAF 计数、NAT 表三处一起爆）。
//
// 所以闸门只能挂在**拨号层**，且实例**唯一**（credPools 持有，基座与全部派生池
// 共用同一个 connCap）。派生池 Clone 出来的拨号闭包是同一个函数值，天然共享。
//
// 语义：limit = 0 表示不限 —— 拨号路径只做一次 atomic 读就直通，连 conn 包装都
// 不建（零开销）；负值按 0 处理（负上限没有意义，别让它变成看不懂的状态）。
//
// **风险提示（上线前必读）**：ResponseHeaderTimeout 从「请求开始 dispatch」计时，
// **包含**在本闸门排队的时间。上限设太小 → 排队等待会被记成首字节超时，随后换号、
// 罚号、进冷却，日志上表现为「账号故障 / 上游超时」，而真实原因是本地并发自我拥堵。
// 默认 512 就是为避开这一点取的宽容值：正常流量是「每号在途 3 条 × 号数」，几十号
// 也就 ~100 条，512 留了 5 倍以上余量；真撞到 512 说明连接泄漏或风暴，那是该报警
// 的信号，不是该把闸门调大的信号。
//
// 还有一条容易忽略的口径：名额的单位是「一条活着的连接」，**空闲待复用的连接同样
// 占名额**（与 http.Transport.MaxConnsPerHost 同口径 —— 它数的也是 dialing/active/
// idle 三态之和）。空闲连接要等 IdleConnTimeout（本站 30s）过期或某处
// CloseIdleConnections 才归还，所以上限调小不只是「拨号排队」，而是「排在 30s 级的
// 到期回收后面」。这是默认取 512 的第二个理由：它必须远高于「正常并发 + 正常空闲池
// 规模」，否则一次突发之后，后面几十秒的拨号都在等过期。
package upstream

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
)

// connCapDefault 每 origin 同时最多多少条出站连接（默认值，Config 缺省同值）。
//
// 取 512 而不是「贴近真实并发」的理由见文件头：这个闸门高于正常流量才有意义，
// 越低越容易把「排队」伪装成「上游慢/账号坏」。
const connCapDefault = 512

// 拨号路 → origin 键前缀。
//
//   - connCapDialSchemeHTTPS：DialTLSContext 只有 https 一种语义 —— Transport 设了
//     它以后 https 请求只走这条路，所以键就是真实的 "https://host:port"。
//   - connCapDialSchemeTCP：DialContext 拿不到 scheme（明文 http 目标、代理 CONNECT
//     目标、以及 DialTLSContext 被置空/被代理池改写时由 Transport 自己握手的 https
//     目标，都从它走）。与其按 443 端口猜一个 scheme 撒谎，不如单开一档 "tcp://"：
//     后果只是「同一 host:port 在极端混用下各有一份额度」（方向更松，不会把无关
//     流量互相堵死），而猜错的后果是两条不同语义的流量共用一个名额（方向更紧，
//     会互相误伤）。生产环境 DialTLSContext 恒非空，https 流量全部落在 https 档。
const (
	connCapDialSchemeTCP   = "tcp"
	connCapDialSchemeHTTPS = "https"
)

// dialFunc 原始拨号闭包的形状（*http.Transport 两个拨号字段的同款签名）。
type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// connCap 跨全部 per-credential Transport 共享的 per-origin 并发上限。
//
// 只做两件事：拨号前 acquire、连接关闭时 release。它不关心「谁」在拨号，所以
// 基座 Transport 与派生池天然共享同一份额度 —— 这正是 MaxConnsPerHost 做不到的。
type connCap struct {
	// limit 0 = 不限。用 atomic 而非锁：面板热改上限与每个拨号并发，值语义最省。
	limit atomic.Int64

	mu sync.Mutex
	// sems 每个 origin 一把信号量。条目数由「上游域个数」决定（本仓个位数到几十），
	// 不随请求量增长，故不做淘汰：淘汰一把还在排队的信号量会制造孤儿等待者。
	sems map[string]*connSem
}

// newConnCap 造一个上限为 limit 的闸门（负值按 0 = 不限）。
func newConnCap(limit int) *connCap {
	c := &connCap{sems: map[string]*connSem{}}
	c.SetLimit(limit)
	return c
}

// SetLimit 热改上限（面板保存即调用）。
//
// 同时把已有 origin 的信号量按新上限重新推一遍：调大就立刻放行排队的拨号者
// （否则它们要等下一个连接关闭才知道「名额多了」——面板上改了但看不出效果）；
// 调到 0 就放行全部等待者并把它标记为不限。
//
// 一个刻意的取舍：0（不限）→ 有限值 时，不限期间建出来的连接**不计入**名额（它们
// 根本没在信号量上记账），要等它们关闭才收敛。方向是「先松后紧」，最坏多出「切换
// 瞬间的在途连接数」这一批；反方向（有限 → 0 → 有限）不能靠记账补齐，除非让不限档
// 也走信号量 —— 那每次拨号都要加锁，与「0 = 零开销」的约定冲突。真需要立刻收紧，
// 改完上限补一次 CloseIdleConnections 即可（空闲连接立刻消失）。
func (c *connCap) SetLimit(limit int) {
	if limit < 0 {
		limit = 0
	}
	c.limit.Store(int64(limit))
	c.mu.Lock()
	sems := make([]*connSem, 0, len(c.sems))
	for _, s := range c.sems {
		sems = append(sems, s)
	}
	c.mu.Unlock()
	for _, s := range sems {
		s.setLimit(limit)
	}
}

// Limit 读当前上限（0 = 不限；供 /status 与测试断言）。
func (c *connCap) Limit() int { return int(c.limit.Load()) }

// originKey 拼 origin 键（scheme://host:port）。scheme 由「哪条拨号路」给出，
// 不来自请求 URL —— 拨号层看不到 URL，见上方两个常量注释里的取舍。
func (c *connCap) originKey(scheme, addr string) string {
	return scheme + "://" + addr
}

// acquire 为该 origin 占一个名额，返回归还函数（nil = 没占用，调用方不要 release；
// 这只会发生在「上限恰好被改成 0」的瞬间，见 connSem.acquire）。
//
// ctx 取消时返回 ctx.Err() 而不是继续等：拨号方（Transport）把它当成一次普通的
// 建连失败处理，请求照常走错误路径，不会把 goroutine 永久钉在闸门上。
func (c *connCap) acquire(ctx context.Context, key string) (func(), error) {
	if c.limit.Load() == 0 {
		return nil, nil // 不限：零开销直通
	}
	s := c.semFor(key)
	held, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, nil
	}
	return s.release, nil
}

// semFor 取（必要时创建）origin 的信号量。
func (c *connCap) semFor(key string) *connSem {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sems[key]
	if s == nil {
		s = &connSem{limit: &c.limit}
		c.sems[key] = s
	}
	return s
}

// active 返回该 origin 当前占用的名额（供测试与排障；-1 = 该 origin 还没建信号量）。
func (c *connCap) active(key string) int {
	c.mu.Lock()
	s := c.sems[key]
	c.mu.Unlock()
	if s == nil {
		return -1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// wrapDial 把拨号闭包包上限额：先 acquire，再真正拨号，返回的 conn 在最外层包一层
// cappedConn 负责 Close 时归还。
//
// 包在**最外层**是硬要求：newTLSDialer 返回的连接已经被 headOrderConn 包过一层
// （请求头重排）；限额包装必须在它外面，即调用方 finally 拿到的那一层 —— 否则
// 上层 Close 到的是 headOrderConn，我们的 release 永远等不到。
//
// 拨号失败时立刻归还名额（不留到 Close：根本没有 conn 可关，名额会永久泄漏）。
func (c *connCap) wrapDial(scheme string, next dialFunc) dialFunc {
	if next == nil {
		return nil
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		release, err := c.acquire(ctx, c.originKey(scheme, addr))
		if err != nil {
			return nil, err
		}
		conn, err := next(ctx, network, addr)
		if err != nil {
			if release != nil {
				release()
			}
			return nil, err
		}
		if release == nil {
			return conn, nil // 不限：不建包装，行为与改动前逐字节一致
		}
		return &cappedConn{Conn: conn, release: release}, nil
	}
}

// cappedConn 一个占着名额的连接：Close 时归还（sync.Once 挡住重复 Close ——
// Transport 与调用方都可能关它）。
//
// 接收者刻意叫 cc 不叫 c：proxy_test.go 的 AST 守卫把所有 `c.X.Do()` 判成
// 「绕过账号路由的出口」，而这里 c 是连接包装器、不是 Client，用 c 会撞上一个
// 纯误报（逻辑与那条守卫的意图无关，改名不改语义）。
type cappedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

// Close 先关底层再归还名额：名额代表「这条连接还活着」，先归还再关会让新拨号
// 与旧连接的关闭窗口重叠，名义上限就失真了。
func (cc *cappedConn) Close() error {
	err := cc.Conn.Close()
	cc.once.Do(func() {
		if cc.release != nil {
			cc.release()
		}
	})
	return err
}

// connWaiter 一个排队中的拨号者。
type connWaiter struct {
	ready chan struct{}
	// slot 唤醒方在 close(ready) 之前写好：true = 名额已交接给它（used 已为它加过，
	// 它之后要 release），false = 名额本身被取消（上限改成 0，直接放行、不占名额）。
	// close 建立的 happens-before 让读方无需加锁。
	slot bool
}

// connSem 单个 origin 的计数信号量（自研，不引第三方依赖）。
//
// 为什么不用 chan struct{}：上限要能热改（512 → 64 → 0）。定长 channel 改容量只能
// 换一个新 channel，旧 channel 上的在途名额就与新上限脱钩（改小后立刻还能再进
// limit 个，改大后旧名额占着却不计数）。计数 + 等待者队列能原地改上限。
type connSem struct {
	// limit 指向 connCap.limit（唯一事实来源）。刻意不在每个信号量里存一份副本：
	// 「新建信号量」与「面板热改上限」会并发，副本一旦拿到旧值就永久陈旧
	// （本 origin 之后一直按旧上限放行，直到下次改配置才更正）。
	limit   *atomic.Int64
	mu      sync.Mutex
	used    int // 当前占用者个数（在拨 + 在用）；0 = 名额全空
	waiters []*connWaiter
}

// lim 读当前上限（0 = 不限）。
func (s *connSem) lim() int { return int(s.limit.Load()) }

// acquire 占一个名额。返回 held=false 表示「被直接放行（上限已改为不限），没有占名额」。
func (s *connSem) acquire(ctx context.Context) (held bool, err error) {
	s.mu.Lock()
	if limit := s.lim(); limit <= 0 || s.used < limit {
		s.used++
		s.mu.Unlock()
		return true, nil
	}
	w := &connWaiter{ready: make(chan struct{})}
	s.waiters = append(s.waiters, w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		// 被唤醒：slot=true 时名额已经记在我们头上（交接，见 handoffLocked）；
		// slot=false 时上限已改成不限，白放行（不占名额，之后不用 release）。
		return w.slot, nil
	case <-ctx.Done():
		s.mu.Lock()
		removed := s.removeLocked(w)
		if !removed {
			// 撤销与唤醒撞车：名额已经交到我们手上，ctx 却先取消了 —— 必须还回去，
			// 否则这个名额永久丢失（上限 1 时后续拨号全部卡死）。
			if w.slot {
				s.used--
				s.handoffLocked()
			}
		}
		s.mu.Unlock()
		return false, ctx.Err()
	}
}

// release 归还名额并唤醒下一个等待者。
func (s *connSem) release() {
	s.mu.Lock()
	if s.used > 0 {
		s.used--
	}
	// 只有「仍是有限上限」才交接：不限档已经把所有等待者放行过了，这里再交一次
	// 会凭空造出一个没人计数、也没人归还的名额。
	for limit := s.lim(); limit > 0 && s.used < limit; limit = s.lim() {
		if !s.handoffLocked() {
			break
		}
	}
	s.mu.Unlock()
}

// setLimit 热改上限：调大 / 改成不限就立刻放行等待者。
func (s *connSem) setLimit(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		// 不限 = 全部放行，且不再计数（used 保持原值只为归还时不至于变成负数）。
		for _, w := range s.waiters {
			w.slot = false
			close(w.ready)
		}
		s.waiters = nil
		return
	}
	for s.used < limit {
		if !s.handoffLocked() {
			return
		}
	}
}

// handoffLocked 把一个名额交给队首等待者（used 已为它加上：交接后它也是一条活连接，
// 归还时同样 release），返回是否交出去了。
//
// used 的口径是「当前占用者个数（在拨 + 在用）」，不是「剩余额度」：交接不能让 used
// 凭空减少，否则交出去的连接不会计数，上限会被悄悄放大（实测症状：调到 3 之后
// active 仍是 1）。
func (s *connSem) handoffLocked() bool {
	if len(s.waiters) == 0 {
		return false
	}
	w := s.waiters[0]
	s.waiters = s.waiters[1:]
	w.slot = true
	s.used++
	close(w.ready)
	return true
}

// removeLocked 把 w 从等待队列摘掉（已不在队列里返回 false，表示已被唤醒）。
func (s *connSem) removeLocked(w *connWaiter) bool {
	for i, cur := range s.waiters {
		if cur == w {
			s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
			return true
		}
	}
	return false
}

// capDial 给拨号闭包包上限额（Client 侧的统一入口）。
//
// 两条拨号路都必须包：
//   - DialContext：明文 / 代理 / 回退路径；
//   - DialTLSContext：newTLSDialer **自己**完成 TCP 拨号，完全不经过 DialContext
//     （见 transport.go 的 newTLSDialer），不包这条等于对生产流量（全 https）没设限。
//
// connPools 为 nil（测试裸构造的 Client）时原样返回，行为与改动前一致。
func (c *Client) capDial(scheme string, next dialFunc) dialFunc {
	if c == nil || c.connPools == nil || c.connPools.cap == nil {
		return next
	}
	return c.connPools.cap.wrapDial(scheme, next)
}
