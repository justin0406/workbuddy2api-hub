package upstream

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件验证 per-origin 出站连接上限（conncap.go）。四条硬契约：
//
//	① 上限生效：并发 N > limit 时，同时在拨/在用的连接数不超过 limit；
//	② 0 = 不限：既不排队，也不建包装（改动前的行为）；
//	③ Close 归还名额：最后一个名额必须能在前一个 conn 关闭后被建出来；
//	④ ctx 取消返回而不是死等，且撤走时不把名额带走。
//
// 变异判据（改坏实现时哪些用例会红）写在各用例注释里。

// countingDial 假拨号器：记「同时在用的连接数」峰值。不用真网络——要观测的是闸门
// 本身，掺进 TCP 只会让用例又慢又抖。gate 非 nil 时每次拨号停在 gate 上（模拟
// 「正在拨、还没返回」），用来观测「排队发生在拨号之前」。
type countingDial struct {
	mu     sync.Mutex
	active int
	peak   int
	dials  atomic.Int64 // 累计真正进入拨号的次数
	gate   chan struct{}
}

func (d *countingDial) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.active++
	if d.active > d.peak {
		d.peak = d.active
	}
	d.mu.Unlock()
	d.dials.Add(1)

	if d.gate != nil {
		select {
		case <-d.gate:
		case <-ctx.Done():
			d.dec()
			return nil, ctx.Err()
		}
	}
	// net.Pipe 的两端都能 Close；用 pipe 而不是 nil，让「调用方 Close → 名额归还」
	// 走完整真实路径。
	client, server := net.Pipe()
	_ = server.Close()
	return &trackedConn{Conn: client, onClose: d.dec}, nil
}

func (d *countingDial) dec() {
	d.mu.Lock()
	d.active--
	d.mu.Unlock()
}

func (d *countingDial) stats() (active, peak int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active, d.peak
}

// trackedConn 在 Close 时回调（模拟底层连接真正消失）。
type trackedConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.onClose)
	return err
}

// TestConnCapLimitEnforced ① 上限生效。
//
// 变异判据：把 acquire 挪到真正拨号之后（先拿 conn 再占名额），peak 会等于并发数
// （6）而不是 limit（2），本用例红。
func TestConnCapLimitEnforced(t *testing.T) {
	const limit, workers = 2, 6
	d := &countingDial{gate: make(chan struct{})}
	cap := newConnCap(limit)
	dial := cap.wrapDial(connCapDialSchemeHTTPS, d.dial)

	var wg sync.WaitGroup
	conns := make(chan net.Conn, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dial(context.Background(), "tcp", "up.example:443")
			if err != nil {
				t.Errorf("拨号失败: %v", err)
				return
			}
			conns <- c
		}()
	}

	// 等到至少有 limit 个拨号进了「拨号中」状态（用 >= 而不是 == ：闸门失效时
	// active 会直接冲到 workers，让下面的峰值断言给出「实际几」而不是一句笼统超时）。
	waitFor(t, 2*time.Second, func() bool {
		active, _ := d.stats()
		return active >= limit
	})
	// 再给排队者充分机会越界（闸门失效时这里会升到 workers）。
	time.Sleep(150 * time.Millisecond)
	if active, peak := d.stats(); active != limit || peak != limit {
		t.Fatalf("同时在拨的连接数应为 %d（上限），实际 active=%d peak=%d", limit, active, peak)
	}
	if n := d.dials.Load(); n != limit {
		t.Fatalf("真正进入拨号的次数应为 %d（其余必须堵在 acquire），实际 %d", limit, n)
	}

	// 放行前 limit 个；随后边收边关，名额逐个回流，排队者依次进场。
	close(d.gate)
	for i := 0; i < workers; i++ {
		select {
		case c := <-conns:
			_ = c.Close()
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 个连接未完成（名额回流断了？）", i+1)
		}
	}
	wg.Wait()
	waitFor(t, 2*time.Second, func() bool {
		active, _ := d.stats()
		return active == 0 && cap.active("https://up.example:443") == 0
	})
}

// TestConnCapZeroMeansUnlimited ② 0 = 不限（且不建包装）。
//
// 变异判据：删掉 acquire 的 `limit == 0` 短路（一律走信号量），信号量初始 limit=0
// 会把拨号全卡死，本用例在 waitFor 超时后红。
func TestConnCapZeroMeansUnlimited(t *testing.T) {
	d := &countingDial{gate: make(chan struct{})}
	cap := newConnCap(-1) // 负值必须归零
	if cap.Limit() != 0 {
		t.Fatalf("负上限应归零，得到 %d", cap.Limit())
	}
	dial := cap.wrapDial(connCapDialSchemeHTTPS, d.dial)

	const workers = 12
	var wg sync.WaitGroup
	conns := make(chan net.Conn, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dial(context.Background(), "tcp", "up.example:443")
			if err != nil {
				t.Errorf("不限档拨号失败: %v", err)
				return
			}
			conns <- c
		}()
	}
	// 不限 = 全部立刻进拨号，没有排队。
	waitFor(t, 2*time.Second, func() bool {
		active, _ := d.stats()
		return active == workers
	})
	close(d.gate)
	wg.Wait()
	close(conns)
	for c := range conns {
		// 不限档不建 cappedConn：原样透传（零开销），顺带守住这个契约。
		if _, ok := c.(*cappedConn); ok {
			t.Fatal("0 = 不限时不应包装 conn（零开销路径）")
		}
		_ = c.Close()
	}
	if n := len(cap.sems); n != 0 {
		t.Fatalf("不限档不该建信号量条目，实际 %d 条", n)
	}
}

// TestConnCapReleaseOnClose ③ Close 归还名额（用「最后能建出第 limit+1 个连接」证明）。
//
// 变异判据：删掉 cappedConn.Close 里的 release（或整个 once.Do 块），第二个拨号
// 永远拿不到名额，本用例在 2s 超时后红。
func TestConnCapReleaseOnClose(t *testing.T) {
	const limit = 1
	key := "https://up.example:443"
	d := &countingDial{}
	cap := newConnCap(limit)
	dial := cap.wrapDial(connCapDialSchemeHTTPS, d.dial)
	ctx := context.Background()

	c1, err := dial(ctx, "tcp", "up.example:443")
	if err != nil {
		t.Fatalf("第 1 个连接应成功: %v", err)
	}
	if n := cap.active(key); n != 1 {
		t.Fatalf("第 1 个连接应占满唯一名额，实际 %d", n)
	}

	// 第 2 个必须排队（limit=1 且第 1 个还活着）。
	type res struct {
		c   net.Conn
		err error
	}
	done := make(chan res, 1)
	go func() {
		c, err := dial(ctx, "tcp", "up.example:443")
		done <- res{c, err}
	}()
	select {
	case r := <-done:
		if r.err == nil {
			_ = r.c.Close()
		}
		t.Fatal("上限 1 时第 2 个拨号不该在建出连接前成功")
	case <-time.After(200 * time.Millisecond):
	}

	// 关掉第 1 个 → 名额归还 → 第 2 个（即第 limit+1 个）立刻能建出来。
	if err := c1.Close(); err != nil {
		t.Fatalf("close c1: %v", err)
	}
	var c2 net.Conn
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("Close 后名额应归还，第 2 个拨号却失败: %v", r.err)
		}
		c2 = r.c
	case <-time.After(2 * time.Second):
		t.Fatal("Close 未归还名额：第 2 个拨号一直在等（检查 cappedConn.Close 的 release）")
	}

	// 再关第 2 个 → 下一个仍能建出来（证明不是「只放过一次」的假归还）。
	if err := c2.Close(); err != nil {
		t.Fatalf("close c2: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return cap.active(key) == 0 })
	c3, err := dial(ctx, "tcp", "up.example:443")
	if err != nil {
		t.Fatalf("名额全部归还后应能继续建连: %v", err)
	}
	_ = c3.Close()

	// 重复 Close 不能把名额还两次（否则上限会被悄悄放大）。
	_ = c1.Close()
	_ = c2.Close()
	if n := cap.active(key); n != 0 {
		t.Fatalf("重复 Close 不应改变计数，实际 %d", n)
	}
}

// TestConnCapCancelWhileWaiting ④ ctx 取消时返回而不是死等（且撤走不带走名额）。
//
// 变异判据：删掉 acquire 的 `case <-ctx.Done()`，第二次拨号挂死到用例超时；只删
// 「撤销时归还名额」那段，末尾「名额仍可用」的红。
func TestConnCapCancelWhileWaiting(t *testing.T) {
	key := "https://up.example:443"
	d := &countingDial{}
	cap := newConnCap(1)
	dial := cap.wrapDial(connCapDialSchemeHTTPS, d.dial)

	holder, err := dial(context.Background(), "tcp", "up.example:443")
	if err != nil {
		t.Fatalf("占位连接应成功: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := dial(ctx, "tcp", "up.example:443")
		errc <- err
	}()
	time.Sleep(100 * time.Millisecond) // 让它在闸门上排好队
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ctx 取消应返回 context.Canceled，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 acquire 仍在死等（检查 ctx.Done 分支）")
	}

	// 撤销的等待者不能把名额带走：关掉占位连接后必须还能建连。
	_ = holder.Close()
	waitFor(t, 2*time.Second, func() bool { return cap.active(key) == 0 })
	c, err := dial(context.Background(), "tcp", "up.example:443")
	if err != nil {
		t.Fatalf("撤销等待者后名额应完好: %v", err)
	}
	_ = c.Close()
}

// TestConnCapReleaseOnDialError 拨号失败必须当场归还名额（否则每次失败吃一个位）。
func TestConnCapReleaseOnDialError(t *testing.T) {
	key := "https://up.example:443"
	cap := newConnCap(1)
	dial := cap.wrapDial(connCapDialSchemeHTTPS, func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("boom")
	})
	for i := 0; i < 3; i++ {
		if _, err := dial(context.Background(), "tcp", "up.example:443"); err == nil {
			t.Fatal("假拨号器应返回错误")
		}
	}
	if n := cap.active(key); n != 0 {
		t.Fatalf("失败的拨号不应占用名额，剩余 %d", n)
	}
}

// TestConnCapHotLimitChange 热改上限：调大立刻唤醒排队者；改成 0 后新拨号不再计数。
//
// 变异判据：删掉 setLimit 里的 handoff 循环，调大后排队者要等下一个 Close 才动，
// 本用例红。
func TestConnCapHotLimitChange(t *testing.T) {
	key := "https://up.example:443"
	d := &countingDial{} // 不设 gate：谁拿到名额谁立刻返回 conn
	cap := newConnCap(1)
	dial := cap.wrapDial(connCapDialSchemeHTTPS, d.dial)
	ctx := context.Background()

	first, err := dial(ctx, "tcp", "up.example:443")
	if err != nil {
		t.Fatalf("第 1 个连接应成功: %v", err)
	}
	if n := cap.active(key); n != 1 {
		t.Fatalf("上限 1 时应只剩 1 个名额，实际 %d", n)
	}

	// 两个排队者（limit=1 已满 → 堵在 acquire，连拨号都进不去）。
	got := make(chan net.Conn, 2)
	for i := 0; i < 2; i++ {
		go func() {
			c, err := dial(ctx, "tcp", "up.example:443")
			if err != nil {
				got <- nil
				return
			}
			got <- c
		}()
	}
	time.Sleep(150 * time.Millisecond)
	if n := d.dials.Load(); n != 1 {
		t.Fatalf("上限 1 时不该有第 2 个拨号进场，实际 %d 次", n)
	}

	cap.SetLimit(3) // 调大 → 两个排队者立刻被唤醒
	var conns []net.Conn
	conns = append(conns, first)
	for i := 0; i < 2; i++ {
		select {
		case c := <-got:
			if c == nil {
				t.Fatal("调大上限后排队者应拿到连接")
			}
			conns = append(conns, c)
		case <-time.After(2 * time.Second):
			t.Fatal("调大上限后排队者未被唤醒（检查 setLimit 的 handoff）")
		}
	}
	if n := cap.active(key); n != 3 {
		t.Fatalf("调大后应占用 3 个名额，实际 %d", n)
	}

	// 改成 0 = 不限：新拨号直通，且不再计数（这 3 个旧名额继续算到它们关闭为止）。
	cap.SetLimit(0)
	extra, err := dial(ctx, "tcp", "up.example:443")
	if err != nil {
		t.Fatalf("不限档拨号应成功: %v", err)
	}
	if n := cap.active(key); n != 3 {
		t.Fatalf("不限档不应新增计数（旧名额仍在），实际 %d", n)
	}
	for _, c := range conns {
		_ = c.Close()
	}
	_ = extra.Close()
	waitFor(t, 2*time.Second, func() bool { return cap.active(key) == 0 })
}

// TestConnCapWrapsOutsideHeadOrderConn 包装必须落在**最外层**（调用方拿到的
// 就是 *cappedConn，里面才是 headOrderConn）。
//
// 为什么专门守这一条：newTLSDialer 返回的连接已经被 headOrderConn 包过（请求头
// 重排）。若限额包装包在它里面，上层 Transport 关的是 headOrderConn，release 永远
// 等不到 —— 表现为「跑一会儿就再也拨不出去」，且日志上毫无线索。
//
// 变异判据：把 wrapDial 改成「先 next() 再包」且把 cappedConn 塞到 next 内部
// （或直接返回 headOrderConn），本用例红。
func TestConnCapWrapsOutsideHeadOrderConn(t *testing.T) {
	const addr = "up.example:443"
	key := connCapDialSchemeHTTPS + "://" + addr
	d := &countingDial{}
	cap := newConnCap(1)
	// 复刻 newTLSDialer 的形状：内部拨号 → 握手 → 用 headOrderConn 包一层再返回。
	tlsLike := func(ctx context.Context, network, a string) (net.Conn, error) {
		raw, err := d.dial(ctx, network, a)
		if err != nil {
			return nil, err
		}
		return newHeadOrderConn(raw), nil
	}
	conn, err := cap.wrapDial(connCapDialSchemeHTTPS, tlsLike)(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	cc, ok := conn.(*cappedConn)
	if !ok {
		t.Fatalf("最外层必须是 *cappedConn，实际 %T", conn)
	}
	if _, ok := cc.Conn.(*headOrderConn); !ok {
		t.Fatalf("内层应是 *headOrderConn，实际 %T", cc.Conn)
	}
	if n := cap.active(key); n != 1 {
		t.Fatalf("应占 1 个名额，实际 %d", n)
	}
	// 只关最外层就必须归还：证明 release 挂在我们这一层，而不是被内层吞掉。
	if err := conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if n := cap.active(key); n != 0 {
		t.Fatalf("Close 最外层未归还名额，剩余 %d", n)
	}
	if n, _ := d.stats(); n != 0 {
		t.Fatalf("底层连接应一并关闭，仍有 %d 条活着", n)
	}
}

// TestConnCapCoversBothDialPaths 证明基座 Transport 的两条拨号路都被包上了。
//
// 为什么必须两路都包：DialTLSContext 里的 newTLSDialer 自己拨 TCP，不经过
// DialContext；生产 https 全走它。只包 DialContext 等于对生产流量没设限。
//
// 手法：目标选「一定 refused」的本地端口，拨号必然失败；失败后该 origin 必须留下
// 一个已归零的计数条目 —— 有条目 = 走过闸门（acquire + 失败归还）。
func TestConnCapCoversBothDialPaths(t *testing.T) {
	c := New()
	tr := c.connPools.baseTransport()
	if tr.DialContext == nil || tr.DialTLSContext == nil {
		t.Fatalf("基座两条拨号路都应存在: dc=%v dtls=%v", tr.DialContext != nil, tr.DialTLSContext != nil)
	}
	c.ConfigureConnCap(1)

	addr := refusedAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	if _, err := tr.DialContext(ctx, "tcp", addr); err == nil {
		t.Fatalf("连 %s 应失败（用例前提）", addr)
	}
	if n := c.connPools.cap.active(connCapDialSchemeTCP + "://" + addr); n != 0 {
		t.Fatalf("DialContext 路未被闸门覆盖（无条目或余额不为 0）: active=%d", n)
	}
	if _, err := tr.DialTLSContext(ctx, "tcp", addr); err == nil {
		t.Fatalf("TLS 连 %s 应失败（用例前提）", addr)
	}
	if n := c.connPools.cap.active(connCapDialSchemeHTTPS + "://" + addr); n != 0 {
		t.Fatalf("DialTLSContext 路未被闸门覆盖（无条目或余额不为 0）: active=%d", n)
	}
}

// TestConnCapCoversDerivedPools 派生池（每凭据 Clone）必须共用同一份额度。
//
// 变异判据：把 connCap 挂到每个派生池（每池一个实例）而不是 credPools 唯一实例，
// 两个池各建 1 条时合计 2 > limit(1)，第二个会成功，本用例红。
func TestConnCapCoversDerivedPools(t *testing.T) {
	c := New()
	c.ConfigureConnPool(true, 0, 0)
	c.ConfigureConnCap(1)
	d := &countingDial{}
	p := c.connPools
	base := p.baseTransport()
	// 用假拨号器替换两条路：派生池 Clone 后仍指向同一个 cap，与生产同源。
	base.DialContext = p.cap.wrapDial(connCapDialSchemeTCP, d.dial)
	base.DialTLSContext = nil // 派生池只走 DialContext，避免用例里跑真 TLS

	const addr = "up.example:443"
	key := connCapDialSchemeTCP + "://" + addr
	tr1 := p.transport("cred-a")
	tr2 := p.transport("cred-b")
	if tr1 == tr2 {
		t.Fatal("前提：两个凭据应有各自的 Transport")
	}
	conn1, err := tr1.DialContext(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("池 1 拨号失败: %v", err)
	}
	// 池 2 打同一 origin：额度已被池 1 占满 → 必须排队。
	done := make(chan net.Conn, 1)
	go func() {
		cn, err := tr2.DialContext(context.Background(), "tcp", addr)
		if err != nil {
			done <- nil
			return
		}
		done <- cn
	}()
	select {
	case cn := <-done:
		if cn != nil {
			_ = cn.Close()
		}
		t.Fatal("两个凭据池必须共用同一份 per-origin 额度，池 2 不该在建出连接前成功")
	case <-time.After(200 * time.Millisecond):
	}
	_ = conn1.Close()
	select {
	case cn := <-done:
		if cn == nil {
			t.Fatal("名额归还后池 2 应能建连")
		}
		_ = cn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("名额归还后池 2 仍在等")
	}
	if n := p.cap.active(key); n != 0 {
		t.Fatalf("两个池的额度应归零，实际 %d", n)
	}
}

// refusedAddr 返回一个「一定连不上」的本地地址（先占端口再关掉）。
func refusedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// waitFor 轮询等待条件成立（不靠固定 sleep 猜速度）。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%s）", timeout)
}
