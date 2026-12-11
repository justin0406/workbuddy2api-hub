// embedcache_test.go /v1/embeddings 确定性响应缓存的用例。
//
// 覆盖三件事：命中真的省掉上游调用、不同 (域, 模型, 输入) 不串、开关关掉时
// 行为与没加缓存前一致（每次照打上游）。淘汰与 TTL 用注入时钟断言，不 sleep。
package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// embedCacheFake 计数型假上游：按请求里的 input 条数生成同样条数的向量，
// 这样单条/批量两种请求都能归一化成功，用例不必为每种条数维护一份固定 body。
type embedCacheFake struct {
	mu     sync.Mutex
	calls  int
	paths  []string
	bodies []string
	// status / body 非零值时覆盖默认行为（造 502、造形状异常用）。
	status int
	body   func(inputs []string) string
}

func (f *embedCacheFake) client() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			_ = json.Unmarshal(raw, &req)
			f.mu.Lock()
			f.calls++
			f.paths = append(f.paths, r.URL.Path)
			f.bodies = append(f.bodies, string(raw))
			status, body := f.status, f.body
			f.mu.Unlock()
			if status == 0 {
				status = http.StatusOK
			}
			text := ""
			if body != nil {
				text = body(req.Input)
			} else {
				text = fakeEmbedBody(req.Input)
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(text)),
			}, nil
		})},
		ChatBaseCN:    "https://cn.example",
		BillingBaseCN: "https://cn.example",
	}
}

func (f *embedCacheFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeEmbedBody 上游成功形态：data[] 里**没有** object/index（由网关补齐），
// 向量值带下标，错位能看出来。
func fakeEmbedBody(inputs []string) string {
	var b strings.Builder
	b.WriteString(`{"code":0,"msg":"OK","model":"bge-m3","data":[`)
	for i := range inputs {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"embedding":[%d.5,%d.25]}`, i, i)
	}
	b.WriteString(`],"usage":{"prompt_tokens":6,"total_tokens":6}}`)
	return b.String()
}

// resetEmbedCache 每个用例开头清一次进程级缓存，用例之间互不污染。
func resetEmbedCache(t *testing.T) {
	t.Helper()
	embeddingsCache.reset()
	t.Cleanup(func() { embeddingsCache.reset() })
}

// embedCacheHandler 端点开着、缓存按 cacheOn 配置（走 livecfg 快照，与生产同一读法）。
func embedCacheHandler(t *testing.T, f *embedCacheFake, cacheOn bool) *Handler {
	t.Helper()
	p := testPoolWith(
		&auth.Auth{UID: "e1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
		&auth.Auth{UID: "e2", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
		&auth.Auth{UID: "e3", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
	)
	return NewHandler(Config{
		Pool:     p,
		Upstream: f.client(),
		Live:     livecfg.New(livecfg.Snapshot{EmbeddingsEnabled: true, EmbeddingsCache: cacheOn}),
	})
}

// TestEmbedCacheHitSkipsUpstream 命中：第二次不打上游，且响应字节与首次一致。
// 两次请求的 JSON 空白不同（`["a","b"]` vs `["a", "b"]`）——解析后是同一个切片，
// 必须命中（等价性由 normalizeEmbeddingInput + JSON 序列化保证）。
func TestEmbedCacheHitSkipsUpstream(t *testing.T) {
	resetEmbedCache(t)
	f := &embedCacheFake{}
	h := embedCacheHandler(t, f, true)

	first := postEmbeddings(h, `{"model":"bge-m3","input":["a","b"]}`)
	second := postEmbeddings(h, `{"model":"bge-m3","input":["a", "b"]}`)

	if f.count() != 1 {
		t.Fatalf("命中时不该再打上游：调用 %d 次", f.count())
	}
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("status first=%d second=%d body=%s", first.Code, second.Code, second.Body.String())
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("缓存命中返回的字节必须与首次逐字节相同：\nfirst=%s\nsecond=%s", first.Body.String(), second.Body.String())
	}
	if st := embeddingsCache.stat(); st.Hits != 1 || st.Entries != 1 {
		t.Fatalf("cache stats=%+v want hits=1 entries=1", st)
	}
}

// TestEmbedCacheSingleStringInputIsItsOwnKey "a" 与 ["a"] 解析后是同一个 []string，
// 上游收到的请求体也完全相同，所以共用一条缓存是正确的；但如果键构造把「单条 vs
// 批量」抹平（例如丢掉长度/引号），["a,b"] 与 ["a","b"] 会串——那是另一条用例。
func TestEmbedCacheSingleStringInputIsItsOwnKey(t *testing.T) {
	resetEmbedCache(t)
	f := &embedCacheFake{}
	h := embedCacheHandler(t, f, true)

	postEmbeddings(h, `{"model":"bge-m3","input":"a"}`)
	postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	if f.count() != 1 {
		t.Fatalf(`"a" 与 ["a"] 是等价请求，应命中：调用 %d 次`, f.count())
	}
}

// TestEmbedCacheSeparatesInputs 不同 inputs 不串：["a"] 与 ["b"] 各打一次上游。
func TestEmbedCacheSeparatesInputs(t *testing.T) {
	resetEmbedCache(t)
	f := &embedCacheFake{}
	h := embedCacheHandler(t, f, true)

	postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	postEmbeddings(h, `{"model":"bge-m3","input":["b"]}`)
	if f.count() != 2 {
		t.Fatalf("不同输入必须各打一次上游：调用 %d 次", f.count())
	}
}

// TestEmbedCacheDoesNotConflateCommaInInput 键用 JSON 而不是 strings.Join(",")：
// ["a,b"] 与 ["a","b"] 是两个不同请求，绝不能撞键（撞键 = 喂错向量，比报错更难查）。
func TestEmbedCacheDoesNotConflateCommaInInput(t *testing.T) {
	resetEmbedCache(t)
	f := &embedCacheFake{}
	h := embedCacheHandler(t, f, true)

	postEmbeddings(h, `{"model":"bge-m3","input":["a,b"]}`)
	postEmbeddings(h, `{"model":"bge-m3","input":["a","b"]}`)
	if f.count() != 2 {
		t.Fatalf(`["a,b"] 与 ["a","b"] 撞键了：调用 %d 次`, f.count())
	}
}

// TestEmbedCacheSeparatesModels 不同 model 不串：bge-m3 与 bge-large 各打一次。
// 同时验证 cn:bge-m3 与 bge-m3（归一化后同一 realm+bare）共用一条缓存。
func TestEmbedCacheSeparatesModels(t *testing.T) {
	resetEmbedCache(t)
	f := &embedCacheFake{}
	h := embedCacheHandler(t, f, true)

	postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	postEmbeddings(h, `{"model":"bge-large","input":["a"]}`)
	if f.count() != 2 {
		t.Fatalf("不同模型必须各打一次上游：调用 %d 次", f.count())
	}
	// 域前缀只是写法：bge-m3 与 cn:bge-m3 出站请求体相同 → 命中。
	postEmbeddings(h, `{"model":"cn:bge-m3","input":["a"]}`)
	if f.count() != 2 {
		t.Fatalf("cn:bge-m3 与 bge-m3 应命中同一条缓存：调用 %d 次", f.count())
	}
}

// TestEmbedCacheSkipsUpstreamErrors 上游 5xx 不缓存：两次请求都真的打上游，
// 缓存里不留任何条目（否则一条坏的 502 会被钉住整个 TTL）。
func TestEmbedCacheSkipsUpstreamErrors(t *testing.T) {
	resetEmbedCache(t)
	f := &embedCacheFake{status: http.StatusBadGateway, body: func([]string) string {
		return `{"code":500,"msg":"upstream exploded"}`
	}}
	h := embedCacheHandler(t, f, true)

	first := postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	afterFirst := f.count()
	second := postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)

	if afterFirst == 0 || f.count() <= afterFirst {
		t.Fatalf("失败响应被缓存了：首次 %d 次调用、两次合计 %d 次", afterFirst, f.count())
	}
	if first.Code == http.StatusOK || second.Code == http.StatusOK {
		t.Fatalf("上游 502 不该变成 200：first=%d second=%d", first.Code, second.Code)
	}
	if st := embeddingsCache.stat(); st.Entries != 0 {
		t.Fatalf("失败响应进了缓存：%+v", st)
	}
}

// TestEmbedCacheSkipsShapeErrors 200 但形状异常（条数与输入不符）同样不缓存：
// 归一化失败的响应在写缓存之前就 502 返回了。
func TestEmbedCacheSkipsShapeErrors(t *testing.T) {
	resetEmbedCache(t)
	f := &embedCacheFake{body: func([]string) string { return `{"code":0,"data":[]}` }}
	h := embedCacheHandler(t, f, true)

	if rec := postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("形状异常应 502，实得 %d: %s", rec.Code, rec.Body.String())
	}
	postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	if f.count() != 2 {
		t.Fatalf("形状异常响应被缓存了：调用 %d 次", f.count())
	}
	if st := embeddingsCache.stat(); st.Entries != 0 {
		t.Fatalf("形状异常响应进了缓存：%+v", st)
	}
}

// TestEmbedCacheOffByDefault 开关关闭（含裸 Config 不接 livecfg 的路径）：第二次仍打上游，
// 缓存里一条都没有——关闭时请求路径与加缓存前逐字相同。
func TestEmbedCacheOffByDefault(t *testing.T) {
	resetEmbedCache(t)
	for _, tc := range []struct {
		name string
		bare bool // true = 裸 Config（不接 livecfg），走 handler.go 的静态回退
	}{
		{"live 快照里关闭", false},
		{"裸 Config（不接 livecfg）", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &embedCacheFake{}
			var h *Handler
			if tc.bare {
				p := testPoolWith(
					&auth.Auth{UID: "d1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
					&auth.Auth{UID: "d2", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.codebuddy.cn"},
				)
				h = NewHandler(Config{Pool: p, Upstream: g.client(), EmbeddingsEnabled: true})
			} else {
				h = embedCacheHandler(t, g, false)
			}
			first := postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
			second := postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
			if g.count() != 2 {
				t.Fatalf("关闭时第二次仍须打上游：调用 %d 次", g.count())
			}
			if first.Code != http.StatusOK || second.Code != http.StatusOK {
				t.Fatalf("status first=%d second=%d", first.Code, second.Code)
			}
			if st := embeddingsCache.stat(); st.Entries != 0 || st.Hits != 0 {
				t.Fatalf("关闭时不应碰缓存：%+v", st)
			}
		})
	}
}

// TestEmbedCacheEvictsLeastRecentlyUsed 淘汰按「最久未用」而不是插入顺序：
// 容量 2，写入 a,b → 读一次 a（刷新）→ 写入 c → 出局的必须是 b。
// 改成 FIFO 会让 a 出局，这条用例立刻红。
func TestEmbedCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := newEmbedCache(2, 0, time.Minute)
	c.put("a", []byte("A"))
	c.put("b", []byte("B"))
	if v, ok := c.get("a"); !ok || string(v) != "A" {
		t.Fatalf("a 应命中：ok=%v v=%q", ok, v)
	}
	c.put("c", []byte("C"))
	if _, ok := c.get("b"); ok {
		t.Fatal("最久未用的 b 应被挤掉")
	}
	if _, ok := c.get("a"); !ok {
		t.Fatal("刚被读过的热点 a 被误淘汰（淘汰变成插入顺序了？）")
	}
	if _, ok := c.get("c"); !ok {
		t.Fatal("新写入的 c 应命中")
	}
	if st := c.stat(); st.Evictions != 1 || st.Entries != 2 {
		t.Fatalf("stats=%+v want evictions=1 entries=2", st)
	}
}

// TestEmbedCacheEvictsOnByteBudget 字节预算同样按 LRU 淘汰；单条超过整个预算的
// 响应干脆不缓存（否则它刚插进去就要把自己挤掉）。
func TestEmbedCacheEvictsOnByteBudget(t *testing.T) {
	c := newEmbedCache(0, 8, time.Minute)
	c.put("a", []byte("1234"))
	c.put("b", []byte("5678"))
	if _, ok := c.get("a"); !ok {
		t.Fatal("a 应命中")
	}
	c.put("c", []byte("9")) // 4+4+1 > 8 → 挤掉最久未用的 b
	if _, ok := c.get("b"); ok {
		t.Fatal("超出字节预算时最久未用的 b 应被挤掉")
	}
	if _, ok := c.get("a"); !ok {
		t.Fatal("热点 a 不应被挤掉")
	}
	c.put("huge", []byte(strings.Repeat("x", 9)))
	if _, ok := c.get("huge"); ok {
		t.Fatal("单条超过字节预算的响应不该进缓存")
	}
	if st := c.stat(); st.Bytes > 8 {
		t.Fatalf("字节计数超预算：%+v", st)
	}
}

// TestEmbedCacheTTLExpires TTL 用注入时钟：到期前命中，到期后视为未命中并重新打上游。
func TestEmbedCacheTTLExpires(t *testing.T) {
	resetEmbedCache(t)
	now := time.Unix(1700000000, 0)
	embeddingsCache.setClock(func() time.Time { return now })

	f := &embedCacheFake{}
	h := embedCacheHandler(t, f, true)

	postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	now = now.Add(embedCacheTTL - time.Second)
	postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	if f.count() != 1 {
		t.Fatalf("TTL 内应命中：调用 %d 次", f.count())
	}
	now = now.Add(2 * time.Second) // 越过 TTL
	postEmbeddings(h, `{"model":"bge-m3","input":["a"]}`)
	if f.count() != 2 {
		t.Fatalf("TTL 过期后应重新打上游：调用 %d 次", f.count())
	}
	if st := embeddingsCache.stat(); st.Expiries != 1 {
		t.Fatalf("过期计数=%d want 1（stats=%+v）", st.Expiries, st)
	}
}

// TestEmbedCacheKeyDistinguishesRealmAndModel 键的三段都参与哈希：任何一段不同都不能撞。
func TestEmbedCacheKeyDistinguishesRealmAndModel(t *testing.T) {
	inputs := []string{"a", "b"}
	base := embedCacheKey("cn", "bge-m3", inputs)
	for _, other := range []string{
		embedCacheKey("global", "bge-m3", inputs),
		embedCacheKey("cn", "bge-large", inputs),
		embedCacheKey("cn", "bge-m3", []string{"a"}),
		embedCacheKey("cn", "bge-m3", []string{"a", "c"}),
		embedCacheKey("cn", "bge-m3", []string{"a,b"}),
	} {
		if other == base {
			t.Fatalf("不同请求算了同一个键：%s", base)
		}
	}
	if embedCacheKey("cn", "bge-m3", inputs) != base {
		t.Fatal("同一请求两次算键结果不一致")
	}
	// 三段分解必须唯一：域只有 cn/global 两种取值，inputs 的 JSON 编码里不可能出现
	// 裸 NUL（json.Marshal 把控制字符转义成 \u0000），所以「域 + 第一个 NUL」定域、
	// 「最后一个 NUL 之后」定输入段，模型名里塞 NUL 也挤不掉边界。
	seen := map[string]string{}
	for _, realm := range []string{"cn", "global"} {
		for _, bare := range []string{"bge-m3", "bge-m3\x00", "bge-m3\x00x", "bge-m3\x00bge-m3"} {
			for _, in := range [][]string{{"a"}, {"a\x00b"}, {"a", "b"}, {"a,b"}} {
				key := embedCacheKey(realm, bare, in)
				desc := fmt.Sprintf("%q/%q/%q", realm, bare, in)
				if prev, dup := seen[key]; dup {
					t.Fatalf("键碰撞：%s 与 %s", prev, desc)
				}
				seen[key] = desc
			}
		}
	}
}
