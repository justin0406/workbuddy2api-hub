// hosts.go 主备入口与 DNS 兜底（借鉴 yreidev/workbuddy2api-panel 的主备切换，
// 与官方客户端自带的 NetworkFailover 语义对齐；niyouqianma 仓的同名能力是
// WB_CN_CHAT_UPSTREAM 单值覆盖，没有健康探测，本实现是它 + 健康标记的并集）。
//
// 两层各自独立、都不改变请求构造：
//
//  1. 入口级：主 base 拨号失败（TCP 连不上 / DNS 挂 / TLS 握手被复位）→ 按 host
//     标记 5 分钟，期间 chatBase/billingBase 返回第一个健康的备源 base。TTL 过期
//     自动回探主入口。头部由 hostOf(c.chatBase(a)) 派生——base 切了，X-Domain/
//     SNI/Host 全部跟着切，不存在「URL 在备域、头在主域」的撕裂。
//  2. 拨号级（可关）：本地 DNS 解析失败时查 HTTPDNS 拿 A 记录直拨 IP——
//     TLS 层零改动（DialContext 只换目标地址，SNI 仍由 url.Host 决定）。
//     只在 DNS 明确失败时触发，DNS 正常时零额外请求。
//
// 只记**连接层**错误：HTTP 4xx/5xx 是上游业务口径，与入口死活无关，不标记；
// SSE 流中断、header 超时同理（那是「上游慢」，不是「入口死」，标记会造成抖动）。
package upstream

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// hostFailTTL 主入口失败标记的有效期：过短会在上游刚恢复时抖回主域（再失败再切，
// 一次对话多次握手）；过长则主域恢复后白用 5 分钟备源。5 分钟是折中。
const hostFailTTL = 5 * time.Minute

// httpdnsTTL / httpdnsNegTTL HTTPDNS 结果缓存：正结果 5 分钟（IP 不常换），
// 负结果 2 分钟（避免每次拨号都打一遍 HTTPDNS）。
const (
	httpdnsTTL    = 5 * time.Minute
	httpdnsNegTTL = 2 * time.Minute
)

// FailoverRT RoundTripper 包装：连接层失败时标记 req.URL.Host。
// 挂在 c.HTTP / c.ChatHTTP 的 Transport 上，是唯一能把「哪台 host 连不上」
// 从传输层带回 base 选择层的通道（http.Transport 自身不暴露这类回调）。
type FailoverRT struct {
	next http.RoundTripper
	mark func(host string)
}

func (f *FailoverRT) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.Next().RoundTrip(req)
	if err != nil && req.Context().Err() == nil && connectLevelErr(err) {
		f.mark(req.URL.Host)
	}
	return resp, err
}

// connectLevelErr 判定错误是不是「入口连不上」级别的：
//   - DNS 解析失败（*net.DNSError）
//   - TCP 拨号失败（net.OpError Op=dial，含 ECONNREFUSED/超时/网络不可达）
//   - TLS 记录头异常（tls.RecordHeaderError：被中间设备 RST/拦成 HTTP 页的典型形态）
//
// 客户端主动取消（ctx.Err() != nil，上游已判）与业务 4xx/5xx（resp 正常返回）
// 都到不了这里，天然不误标。
func connectLevelErr(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var recErr tls.RecordHeaderError
	if errors.As(err, &recErr) {
		return true
	}
	return false
}

// markHostDown 标记 host 在 TTL 内不可用（FailoverRT 的回调）。
func (c *Client) markHostDown(host string) {
	if host == "" {
		return
	}
	// 与 hostMarkedDown 同口径小写：host 来自 URL.Host（大小写随配置），
	// 写入不归一会让同一条目永远查不中——主备切换就会在主源已经失败时
	// 反复回主源。
	c.hostMarks.Store(strings.ToLower(host), time.Now().Add(hostFailTTL))
}

// hostMarkedDown 报告 host 是否在失败标记的有效期内。
func (c *Client) hostMarkedDown(host string) bool {
	host = strings.ToLower(host)
	v, ok := c.hostMarks.Load(host)
	if !ok {
		return false
	}
	until, _ := v.(time.Time)
	if time.Now().After(until) {
		c.hostMarks.Delete(host)
		return false
	}
	return true
}

// pickBase 主备选择：主 base 健康 → 主 base；主 base 被标记 → 第一个健康的备源；
// 备源也全挂（或没配）→ 主 base（照旧打，反正没有更好的选择）。
// 判据是 URL 的 host 部分而不是整个 base 串——同域不同 scheme/端口的 base 共享
// 同一份健康状态，避免「同一台机器配了两个 base 就要挂两次」的怪账。
func pickBase(primary string, backups []string, markedDown func(string) bool) string {
	if markedDown == nil || !markedDown(hostOfURL(primary)) {
		return primary
	}
	for _, b := range backups {
		b = strings.TrimSpace(b)
		if b == "" || strings.EqualFold(b, primary) {
			continue
		}
		if !markedDown(hostOfURL(b)) {
			return b
		}
	}
	return primary
}

func hostOfURL(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	return u.Host
}

// ---------------------------------------------------------------- DNS 兜底

type httpdnsEntry struct {
	ip       string
	at       time.Time
	negative bool
}

// dnsFallbackDial 给拨号器包一层 DNS 失败回退：DNS 明确失败时查 HTTPDNS。
// 返回新的 DialContext（调用方把它装回 d.DialContext / tr.DialContext）。
// c.HTTPDNSURL 为空（默认）时原样返回 outer——零开销路径，连闭包都不进。
func (c *Client) dnsFallbackDial(outer func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := outer(ctx, network, addr)
		if err == nil || ctx.Err() != nil || c.HTTPDNSURL == "" {
			return conn, err
		}
		var dnsErr *net.DNSError
		if !errors.As(err, &dnsErr) {
			return conn, err
		}
		host, port, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			return conn, err
		}
		ip, ok := c.httpdnsLookup(host)
		if !ok {
			return conn, err // 查不到就如实报原 DNS 错误，不伪造第二段失败
		}
		return outer(ctx, network, net.JoinHostPort(ip, port))
	}
}

// httpdnsLookup 查 HTTPDNS 拿 A 记录（带缓存 + 同 host 单飞）。
// url 模板里的 {host} 是占位符。
//
// 为什么不持锁发查询：一次 HTTPDNS 查询最长 3s，全局锁会把这个延迟传染给
// 所有 host 的出站拨号（DNS 挂了时尤其致命：每个拨号都在等别人那 3s）。
// 这里只对「同 host」合并：一个 goroutine 查、其余等信号，不同 host 互不阻塞。
func (c *Client) httpdnsLookup(host string) (string, bool) {
	for {
		now := time.Now()
		c.httpdnsMu.Lock()
		if e, ok := c.httpdns[host]; ok {
			ttl := httpdnsTTL
			if e.negative {
				ttl = httpdnsNegTTL
			}
			if now.Sub(e.at) < ttl {
				c.httpdnsMu.Unlock()
				return e.ip, e.ip != ""
			}
		}
		if wait, ok := c.httpdnsWait[host]; ok {
			// 已有查询在飞：放锁等它，醒来后重查缓存。
			c.httpdnsMu.Unlock()
			<-wait
			continue
		}
		if c.httpdnsWait == nil {
			c.httpdnsWait = map[string]chan struct{}{}
		}
		wait := make(chan struct{})
		c.httpdnsWait[host] = wait
		c.httpdnsMu.Unlock()

		ip, ok := c.queryAndPublish(host, wait)
		return ip, ok
	}
}

// queryAndPublish 单飞查询并把结果（含负缓存）发布给等待者。无论查询结果如何
// 都必须 close(wait)，否则等待者永久阻塞。
func (c *Client) queryAndPublish(host string, wait chan struct{}) (ip string, ok bool) {
	defer func() {
		c.httpdnsMu.Lock()
		delete(c.httpdnsWait, host)
		if c.httpdns == nil {
			c.httpdns = map[string]httpdnsEntry{}
		}
		c.httpdns[host] = httpdnsEntry{ip: ip, at: time.Now(), negative: !ok}
		c.httpdnsMu.Unlock()
		close(wait)
	}()
	return c.httpdnsQuery(host)
}

// httpdnsQuery 真正发查询。请求走**IP 字面量**的 HTTPS（默认模板 223.5.5.5），
// 本身不依赖 DNS——否则兜底解析器自己就死循环了。
func (c *Client) httpdnsQuery(host string) (string, bool) {
	q := strings.ReplaceAll(c.HTTPDNSURL, "{host}", url.QueryEscape(host))
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, q, nil)
	if err != nil {
		return "", false
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var doc struct {
		Answer []struct {
			Data string `json:"data"`
			Type int    `json:"type"`
		} `json:"Answer"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", false
	}
	for _, a := range doc.Answer {
		if a.Type == 1 && net.ParseIP(a.Data) != nil {
			return a.Data, true
		}
	}
	return "", false
}

// Next 返回内层 RoundTripper（main 装配 proxypool / 测试解包用；
// 不要用它绕过失败标记发请求）。
func (f *FailoverRT) Next() http.RoundTripper { return f.next }
