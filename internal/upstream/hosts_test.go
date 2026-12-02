package upstream

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// TestPickBase 主备选择：主健康走主；主被标记走第一个健康备；备也挂回落主。
func TestPickBase(t *testing.T) {
	marked := map[string]bool{}
	md := func(host string) bool { return marked[host] }
	backups := []string{"https://backup-a.example.com", "https://backup-b.example.com"}

	if got := pickBase("https://primary.example.com", backups, md); got != "https://primary.example.com" {
		t.Fatalf("healthy primary: %s", got)
	}
	marked["primary.example.com"] = true
	if got := pickBase("https://primary.example.com", backups, md); got != "https://backup-a.example.com" {
		t.Fatalf("primary down: %s, want backup-a", got)
	}
	marked["backup-a.example.com"] = true
	if got := pickBase("https://primary.example.com", backups, md); got != "https://backup-b.example.com" {
		t.Fatalf("backup-a down: %s, want backup-b", got)
	}
	marked["backup-b.example.com"] = true
	if got := pickBase("https://primary.example.com", backups, md); got != "https://primary.example.com" {
		t.Fatalf("all down: %s, want primary (no better option)", got)
	}
	// 无备源：主挂了也走主。
	if got := pickBase("https://primary.example.com", nil, md); got != "https://primary.example.com" {
		t.Fatalf("no backups: %s", got)
	}
}

// TestHostMarkTTL 标记到期自动回探主入口。
func TestHostMarkTTL(t *testing.T) {
	c := New()
	c.markHostDown("down.example.com")
	if !c.hostMarkedDown("down.example.com") {
		t.Fatal("fresh mark should be down")
	}
	// 过期：把标记时刻拨回 TTL 之前。
	c.hostMarks.Store("down.example.com", time.Now().Add(-time.Second))
	if c.hostMarkedDown("down.example.com") {
		t.Fatal("expired mark should be healthy")
	}
}

// TestFailoverRTMarksConnectErrors 连接层错误标记 host；业务 4xx 不标记。
func TestFailoverRTMarksConnectErrors(t *testing.T) {
	// 拨向一个必然拒绝的地址 → net.OpError(Op=dial)。
	c := New()
	tr := &http.Transport{}
	rt := &FailoverRT{next: tr, mark: c.markHostDown}
	client := &http.Client{Transport: rt}
	_, _ = client.Get("http://127.0.0.1:1/") // 端口 1 几乎必然拒绝
	if !c.hostMarkedDown("127.0.0.1:1") {
		t.Fatal("dial error should mark host")
	}
	// 业务 4xx：正常返回响应，不标记。
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer ok.Close()
	host := strings.TrimPrefix(ok.URL, "http://")
	_, _ = client.Get(ok.URL)
	if c.hostMarkedDown(host) {
		t.Fatal("HTTP 4xx must not mark host")
	}
	// ctx 已取消：不标记（客户端主动放弃不是入口死亡）。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/", nil)
	_, _ = rt.RoundTrip(req)
	// 该 host 此前已标记；这里只验证 cancel 路径没有二次异常（重复标记无副作用）。
}

// TestDNSFallbackDial DNS 失败 → HTTPDNS 兜底直拨 IP（SNI 语义由上层 URL 决定，
// 拨号层只换目标地址）。
func TestDNSFallbackDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	// 假 HTTPDNS：返回 A 记录指向 127.0.0.1。
	dns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.RawQuery, "name=fail-dns.invalid") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Answer": []map[string]any{{"data": "127.0.0.1", "type": 1}},
		})
	}))
	defer dns.Close()

	c := New()
	c.HTTPDNSURL = dns.URL + "/resolve?name={host}&type=A"
	c.httpdns = map[string]httpdnsEntry{}
	// 原始拨号器：fail-dns.* 前缀合成确定性 DNS 失败（.invalid TLD 在 macOS 的
	// 解析行为不可靠——search-domain 后缀/缓存都可能让它"意外成功"）。
	dial := c.dnsFallbackDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		if strings.HasPrefix(host, "fail-dns.") {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		var dd net.Dialer
		return dd.DialContext(ctx, network, addr)
	})
	conn, err := dial(context.Background(), "tcp", "fail-dns.invalid:"+port)
	if err != nil {
		t.Fatalf("dns fallback should dial via httpdns IP: %v", err)
	}
	conn.Close()

	// 关闭开关（HTTPDNSURL 空）→ DNS 失败原样返回。
	c.HTTPDNSURL = ""
	_, err = dial(context.Background(), "tcp", "fail-dns.invalid:"+port)
	if err == nil {
		t.Fatal("disabled fallback should surface the DNS error")
	}
}

// TestHTTPDNSCacheAndNegCache 查询缓存：命中期间不打 HTTPDNS；查不到也缓存（负缓存）。
func TestHTTPDNSCacheAndNegCache(t *testing.T) {
	c := New()
	queries := 0
	dns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries++
		if strings.Contains(r.URL.RawQuery, "name=good.invalid") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Answer": []map[string]any{{"data": "127.0.0.1", "type": 1}},
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Answer":[]}`)) // 无 A 记录 = 负结果
	}))
	defer dns.Close()
	c.HTTPDNSURL = dns.URL + "/resolve?name={host}&type=A"
	c.httpdns = map[string]httpdnsEntry{}

	for i := 0; i < 3; i++ {
		if ip, ok := c.httpdnsLookup("good.invalid"); !ok || ip != "127.0.0.1" {
			t.Fatalf("lookup %d: %v %v", i, ip, ok)
		}
	}
	if queries != 1 {
		t.Fatalf("cached host should query once, got %d", queries)
	}
	for i := 0; i < 3; i++ {
		if _, ok := c.httpdnsLookup("empty.invalid"); ok {
			t.Fatal("empty answer should be negative")
		}
	}
	if queries != 2 {
		t.Fatalf("negative result should be cached too, queries=%d", queries)
	}
}

// TestChatBaseFailoverWire chatBase 在主域被标记后返回备源 base；
// 头部派生（hostOf(c.chatBase(a))）跟着切——这条是端到端语义的关键。
func TestChatBaseFailoverWire(t *testing.T) {
	c := New()
	a := authForBaseTest()
	if got := c.chatBase(a); got != "https://www.workbuddy.cn" {
		t.Fatalf("default CN base: %s", got)
	}
	c.markHostDown("www.workbuddy.cn")
	if got := c.chatBase(a); got != "https://copilot.tencent.com" {
		t.Fatalf("marked primary should fall back to official backup: %s", got)
	}
	// 显式备源覆盖缺省。
	c.ChatBaseCNBackups = []string{"https://custom.example.com"}
	if got := c.chatBase(a); got != "https://custom.example.com" {
		t.Fatalf("explicit backup: %s", got)
	}
	// 关掉备源（空表）→ 回主域。
	c.ChatBaseCNBackups = []string{}
	if got := c.chatBase(a); got != "https://www.workbuddy.cn" {
		t.Fatalf("empty backups: %s", got)
	}
}

func authForBaseTest() *auth.Auth { return &auth.Auth{AccessToken: "at", UID: "u1"} }

// TestHTTPDNSSingleFlight 并发查同一个 host 只打一次 HTTPDNS（同 host 单飞），
// 别的 host 不被它阻塞（此前全局锁把一次 3s 查询的延迟传染给所有出站拨号）。
func TestHTTPDNSSingleFlight(t *testing.T) {
	c := New()
	var mu sync.Mutex
	queries := map[string]int{}
	release := make(chan struct{})
	dns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := "unknown"
		if i := strings.Index(r.URL.RawQuery, "name="); i >= 0 {
			host = r.URL.RawQuery[i+len("name="):]
			if j := strings.Index(host, "&"); j >= 0 {
				host = host[:j]
			}
		}
		mu.Lock()
		queries[host]++
		first := queries[host] == 1
		mu.Unlock()
		if first && host == "same.invalid" {
			<-release // 让 same.invalid 的首笔查询挂在「在飞」状态
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Answer": []map[string]any{{"data": "127.0.0.1", "type": 1}},
		})
	}))
	defer dns.Close()
	c.HTTPDNSURL = dns.URL + "/resolve?name={host}&type=A"
	c.httpdns = map[string]httpdnsEntry{}
	c.httpdnsWait = map[string]chan struct{}{}

	const n = 8
	var wg sync.WaitGroup
	ips := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if ip, ok := c.httpdnsLookup("same.invalid"); ok {
				ips[i] = ip
			}
		}(i)
	}

	// 等首个查询真的起飞，再确认只有一笔在飞。
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		inflight := queries["same.invalid"]
		mu.Unlock()
		if inflight > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	if got := queries["same.invalid"]; got != 1 {
		mu.Unlock()
		t.Fatalf("同 host 并发时应只有 1 笔查询在飞，实际 %d 笔", got)
	}
	mu.Unlock()

	// 别的 host 必须能独立完成（不被 same.invalid 的 3s 窗口串行化）。
	otherDone := make(chan struct{})
	go func() {
		defer close(otherDone)
		c.httpdnsLookup("other.invalid")
	}()
	select {
	case <-otherDone:
	case <-time.After(time.Second):
		t.Fatal("不同 host 的查询被串行化了（全局锁未拆）")
	}

	close(release)
	wg.Wait()
	for i, ip := range ips {
		if ip != "127.0.0.1" {
			t.Fatalf("第 %d 个等待者没拿到结果: %q", i, ip)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if got := queries["same.invalid"]; got != 1 {
		t.Fatalf("同 host 并发应只查一次，实际 %d 次", got)
	}
}

// TestHostMarkDownCaseInsensitive 失败标记的读写必须同口径：写入带大小写、
// 查询转小写时，同一条目永远查不中，主源已挂也会被反复选中。
func TestHostMarkDownCaseInsensitive(t *testing.T) {
	c := New()
	c.markHostDown("API.Example.COM")
	if !c.hostMarkedDown("api.example.com") {
		t.Fatal("大写写入的标记必须能被小写查询命中")
	}
	if !c.hostMarkedDown("API.Example.COM") {
		t.Fatal("原样大小写查询也应命中")
	}
}
