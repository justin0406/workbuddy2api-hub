// embedcache.go /v1/embeddings 的确定性响应缓存（features.embeddings_cache，默认关闭）。
//
// 为什么可以缓存：embeddings 是纯函数——同一 (域, 模型, 输入序列) 只对应一组向量。
// RAG 客户端在会话开始/重连时经常把**同一条** embedding 请求原样重发，本仓此前每次
// 都换号打上游：既烧积分，又在号池里制造无谓的在途量。查一次哈希就能省掉整条上游链路。
//
// 缓存的是 normalizeEmbeddingsResponse 的**最终响应字节**，不是上游原文：上游原文的
// 形状随账号/网关版本变（缺 object/index、字段顺序不同），缓存归一化后的字节才能保证
// 「命中」与「未命中」两条路径下发给客户端的内容逐字节相同。
//
// 淘汰是 LRU（最久未用）而不是 FIFO：热门向量（同一段文档每次会话都要嵌入一次）必须
// 留下。按插入顺序淘汰会让它们和一次性请求一起被冲掉——而热点正是缓存存在的理由。
//
// 只缓存 200 且归一化成功的响应：上游报错/形状异常一次都不能进缓存，否则一条坏的
// 502 会被钉住整个 TTL（而且开关默认关闭时不能有任何开销，见 embeddings.go 的接线）。
package server

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// 容量与寿命写死在这里：先按「够用且不失控」取值，需要按模型/租户细分再拆成配置项
// （拆成三个配置项意味着三处校验、面板三个输入框，而收益目前看不出来）。
const (
	// embedCacheMaxEntries 条目上限。一条条目 = 一次 embedding 请求的完整响应。
	embedCacheMaxEntries = 512
	// embedCacheMaxBytes 总字节上限，按 len(value) 估算（键是定长 sha256 十六进制，
	// 512 条合计约 34 KiB，忽略不计）。32 MiB ≈ 每条约 64 KiB，够放几十条长文档批量。
	embedCacheMaxBytes = 32 << 20
	// embedCacheTTL 条目寿命。10 分钟：足够覆盖「会话开始 / 重连 / 客户端重试」这一
	// 时间尺度的重复，又短到上游换模型/换向量维度时不需要手工清缓存。
	embedCacheTTL = 10 * time.Minute
)

// embedCacheEntry 一条缓存条目。key 回存在条目里，淘汰队尾时才知道要从 map 删谁。
type embedCacheEntry struct {
	key     string
	value   []byte
	expires time.Time
}

// embedCacheStats 命中统计快照（日志用）。
type embedCacheStats struct {
	Entries   int
	Bytes     int
	Hits      uint64
	Misses    uint64
	Evictions uint64
	Expiries  uint64
}

// embedCache 固定容量 + TTL 的 LRU 响应缓存。
//
// 并发：一把 sync.Mutex 足够。命中率不值 RWMutex + 双检那点复杂度——临界区只有
// 「查 map + 挪链表节点」，微秒级；而读多写少的收益在 512 条规模上量不出来。
type embedCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element // key -> 链表节点（Value 是 *embedCacheEntry）
	lru     *list.List               // 队首 = 最近使用，队尾 = 最久未用（淘汰端）
	bytes   int

	maxEntries int           // <=0 = 不限条目数
	maxBytes   int           // <=0 = 不限字节数
	ttl        time.Duration // <=0 = 不过期（仅测试/裸用；配置路径永远 >0）
	now        func() time.Time

	hits, misses, evictions, expiries uint64
}

// newEmbedCache 建一个缓存。now 可注入：TTL 用例不许 sleep。
func newEmbedCache(maxEntries, maxBytes int, ttl time.Duration) *embedCache {
	return &embedCache{
		entries:    map[string]*list.Element{},
		lru:        list.New(),
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		ttl:        ttl,
		now:        time.Now,
	}
}

// embedCacheKey 缓存键：sha256(realm \x00 bare \x00 <inputs 的 JSON 序列化>)。
//
// 为什么这样能保证等价性：
//   - realm 与 bare 都是 resolveModel 归一化后的产物（bge-m3 与 cn:bge-m3 得到同一对
//     realm/bare，上游收到的请求体也逐字节相同），所以二者共用一条缓存是对的；反过来
//     不同模型（bge-m3 / bge-large）必然落在不同的 bare 上，不会串。
//   - 两个字段之间用 \x00 分隔：realm/bare 里不可能出现 NUL（模型名经 TrimSpace 与
//     域前缀解析），因此边界不可能被「把分隔符吃进字段」的方式伪造。
//   - inputs 用 json.Marshal 而不是 strings.Join(",")：Join 会把 ["a,b"] 与 ["a","b"]
//     编码成同一个 "a,b"——那是两个不同请求、两组不同向量，撞键就是喂错向量（比报错更
//     难查）。JSON 的引号与转义自带定界，["a","b"] 与 ["a", "b"] 编码后逐字节相同
//     （与「解析后就是同一个 []string、上游收到同一个数组」的等价性一致），而
//     ["a,b"] 一定编码成 ["a,b"]，永远撞不上两条的那一版。数组长度也显式在括号与逗号里，
//     单条与批量不会被混为一谈。
func embedCacheKey(realm, bare string, inputs []string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(realm))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(bare))
	_, _ = h.Write([]byte{0})
	// []string 的 Marshal 不会失败（元素只有字符串），错误分支无从触发。
	enc, _ := json.Marshal(inputs)
	_, _ = h.Write(enc)
	return hex.EncodeToString(h.Sum(nil))
}

// get 查键。命中返回缓存字节（**调用方只读**，不得就地改写）并刷新 LRU 位置；
// 过期条目就地删除并记一次 miss——过期条目不返回，也不占着队首。
func (c *embedCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		c.misses++
		return nil, false
	}
	e := el.Value.(*embedCacheEntry)
	if c.ttl > 0 && !c.now().Before(e.expires) {
		c.removeLocked(el)
		c.expiries++
		c.misses++
		return nil, false
	}
	c.lru.MoveToFront(el)
	c.hits++
	return e.value, true
}

// put 写键。value 是归一化后的最终响应字节，写入后由缓存持有；调用方不得再改写它。
func (c *embedCache) put(key string, value []byte) {
	if len(value) == 0 {
		return
	}
	// 单条就超过总预算的条目干脆不缓存：否则它刚插进去就要把自己挤掉，
	// 白付一次分配+拷贝，还把别的条目连锁冲走。
	if c.maxBytes > 0 && len(value) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		e := el.Value.(*embedCacheEntry)
		c.bytes += len(value) - len(e.value)
		e.value = value
		if c.ttl > 0 {
			e.expires = c.now().Add(c.ttl)
		}
		c.lru.MoveToFront(el)
	} else {
		e := &embedCacheEntry{key: key, value: value}
		if c.ttl > 0 {
			e.expires = c.now().Add(c.ttl)
		}
		c.entries[key] = c.lru.PushFront(e)
		c.bytes += len(value)
	}
	// 先到先淘汰：超限就从**最久未用**那一端开始挤，直到回到预算内。
	for (c.maxEntries > 0 && len(c.entries) > c.maxEntries) ||
		(c.maxBytes > 0 && c.bytes > c.maxBytes) {
		back := c.lru.Back()
		if back == nil {
			return
		}
		c.removeLocked(back)
		c.evictions++
	}
}

// removeLocked 摘掉一个节点并同步 map/字节计数；调用方必须持锁。
func (c *embedCache) removeLocked(el *list.Element) {
	e := el.Value.(*embedCacheEntry)
	c.lru.Remove(el)
	delete(c.entries, e.key)
	c.bytes -= len(e.value)
}

// stat 返回统计快照（日志 / 用例断言用）。
func (c *embedCache) stat() embedCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return embedCacheStats{
		Entries:   len(c.entries),
		Bytes:     c.bytes,
		Hits:      c.hits,
		Misses:    c.misses,
		Evictions: c.evictions,
		Expiries:  c.expiries,
	}
}

// setClock 替换时钟（只给用例注入用；生产永远走 time.Now）。
func (c *embedCache) setClock(now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// reset 清空条目与统计，并把时钟复位成 time.Now。用例之间互不污染靠它。
func (c *embedCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]*list.Element{}
	c.lru = list.New()
	c.bytes = 0
	c.hits, c.misses, c.evictions, c.expiries = 0, 0, 0, 0
	c.now = time.Now
}

// embeddingsCache 进程级单例。
//
// 放包级而不是 Handler 字段：main 只 NewHandler 一次（一个进程一个 handler），
// 缓存不需要按 handler 分片；而 Handler/Config 的结构体在本次改动的写入范围之外
// （handler.go 不动）。开关仍由 livecfg 快照逐请求判定，关着时本结构体不被触碰。
var embeddingsCache = newEmbedCache(embedCacheMaxEntries, embedCacheMaxBytes, embedCacheTTL)
