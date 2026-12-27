// bodylimit.go 入站请求体的安全上限（吸收 workbuddy2api-hub 的 WB_MAX_PAYLOAD_BYTES）。
//
// 为什么不是「预拦截」：`server.max_body_mb` 那条紧上限（8MB）已经因为多图/长会话被
// 移除过（73fe1f895：大请求交上游自然响应，上游的错误信息更具体）。这里只挡一类情况
// ——大到足以把进程读死的上传：io.ReadAll 无界，带 key 的客户端（或跑飞的脚本）一次
// 几百 MB 的 body 就能在 2GB 机器上把网关连同伴生面板一起 OOM。上限因此刻意远高于
// 真实会话（长会话多图 base64 实测在几 MB 量级），只当护栏，不当内容策略。
//
// 内存放大的另一半在读体本身：整包读入后 handler 会多次 parse/marshal（改 model、
// hasImagePart、出站 payload），峰值 ≈ 5×body。2C/407MB 的小机器上 64MiB 的默认上限
// 意味着 2 个并发就 OOM，所以默认收紧到 8MiB（可配范围仍是 8–512MiB），并加两道闸：
//   - 单请求：声明了 Content-Length 且已超限 → 不读直接 413（头会撒谎，LimitReader 仍兜底）；
//   - 全局：所有在途请求体字节数走一个原子预算，超预算回 503（不静默排队到 OOM）。
//
// 超限时的两个动作缺一不可：先排空有限字节、再回 413。直接 return 会让 net/http 关掉
// 连接，客户端往往只看到 connection reset，看不到那份 413（hub #799 的同款坑）。
package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// defaultMaxPayloadBytes 缺省上限（8 MiB）。允许范围由配置层校验
// （server.max_payload_bytes 8–512 MiB），这里只兜「没配」。
const defaultMaxPayloadBytes = 8 << 20

// bodyBudgetFactor / bodyBudgetCap 全局在途 body 字节预算 = 4×单请求上限，封顶 64MiB。
// 4 倍够正常并发（同时 4 个满上限请求），又给 handler 的 parse/marshal 留出余量；
// 想要更严可配 server.max_inflight_body_bytes。
const (
	bodyBudgetFactor = 4
	bodyBudgetCap    = 64 << 20
)

// readBodyDeadline 单次请求读体的独立截止时间（WB-24）：全局 server.read_timeout
// 缺省 300s，慢上传可在 5 分钟内占住 256 在途槽位与 body 预算；读体阶段单独限 60s，
// 读完立刻清零，不影响后续 keep-alive 请求（net/http 下一请求会按 ReadTimeout 重设）。
const readBodyDeadline = 60 * time.Second

// slowBodyWarn 读体超过该时长就打一条 WARN（吸收 hub #818：慢上传在日志里没有痕迹）。
//
// 为什么记这个：正常 body 是瞬间到的，读体慢只有一种成因——卡在客户端或中间层的
// 上传/缓冲（CDN 前置时 body 会被整个缓冲，网关侧的慢与客户端的慢甚至不在同一段）。
// 这段时间此前完全不可见，于是「上传慢」和「请求根本没到本进程」在日志上无法区分。
// 阈值取 3s：环回/LAN 上正常请求是毫秒级，到秒级已经是异常。
const slowBodyWarn = 3 * time.Second

// errBodyOverloaded 在途 body 字节预算耗尽（全局闸门）。
var errBodyOverloaded = errors.New("in-flight request body budget exhausted")

// bodyReadError 读体失败。TooLarge 时调用方按各自协议的形状回 413，Overloaded 回 503，
// 其余按既有的 400 invalid_request 处理（与改动前的 "read body: …" 文案一致）。
type bodyReadError struct {
	TooLarge   bool
	Overloaded bool
	Limit      int64
	Err        error
}

func (e *bodyReadError) Error() string {
	if e.TooLarge {
		return "request body exceeds " + strconv.FormatInt(e.Limit, 10) + " bytes (server.max_payload_bytes)"
	}
	if e.Overloaded {
		return "server is overloaded: in-flight request body budget exhausted"
	}
	if e.Err == nil {
		return "read body"
	}
	return "read body: " + e.Err.Error()
}

// bodyTrackerKey 请求级在途 body 记账（ServeHTTP 装进 ctx，请求结束统一归还）。
type bodyTrackerKey struct{}

// bodyTracker 本请求当前占用的全局预算字节数。
type bodyTracker struct{ n atomic.Int64 }

// bodyBudgetLimit 全局在途 body 字节预算（>0）。
func (h *Handler) bodyBudgetLimit() int64 {
	if h.cfg.MaxInflightBodyBytes > 0 {
		return h.cfg.MaxInflightBodyBytes
	}
	limit := h.maxPayload() * bodyBudgetFactor
	if limit > bodyBudgetCap {
		limit = bodyBudgetCap
	}
	return limit
}

// reserveBody 从全局预算里占 n 字节；预算不够返回 false（调用方据此回 503）。
func (h *Handler) reserveBody(n int64, tr *bodyTracker) bool {
	if n <= 0 {
		return true
	}
	limit := h.bodyBudgetLimit()
	for {
		cur := h.inflightBody.Load()
		if cur+n > limit {
			return false
		}
		if h.inflightBody.CompareAndSwap(cur, cur+n) {
			if tr != nil {
				tr.n.Add(n)
			}
			return true
		}
	}
}

// releaseBody 归还 n 字节（请求结束或读体失败时）。
func (h *Handler) releaseBody(n int64, tr *bodyTracker) {
	if n <= 0 {
		return
	}
	h.inflightBody.Add(-n)
	if tr != nil {
		tr.n.Add(-n)
	}
}

// releaseTrackedBytes 立即归还本请求当前占用的部分 body 预算（WB-05）：协议转换入口
// （/v1/responses、/v1/messages）读完原始 body 并转成 chat body 后，原始 body 不再
// 被引用，先归还它的额度，避免原始 body + 转换后 chat body 双计在途预算。只扣减
// tracker 里尚存的额度（不会减成负数/多还）；无 tracker（测试直调 readBody）直接返回。
func (h *Handler) releaseTrackedBytes(ctx context.Context, n int64) {
	if n <= 0 {
		return
	}
	tr, _ := ctx.Value(bodyTrackerKey{}).(*bodyTracker)
	if tr == nil {
		return
	}
	for {
		cur := tr.n.Load()
		if cur <= 0 {
			return
		}
		d := n
		if d > cur {
			d = cur
		}
		if tr.n.CompareAndSwap(cur, cur-d) {
			h.inflightBody.Add(-d)
			return
		}
	}
}

// releaseTrackedBody 请求结束时归还本请求占用的全部预算（ServeHTTP 的 defer）。
func (h *Handler) releaseTrackedBody(tr *bodyTracker) {
	if tr == nil {
		return
	}
	if n := tr.n.Swap(0); n > 0 {
		h.inflightBody.Add(-n)
	}
}

// budgetReader 边读边从全局预算占字节；占不到立刻停（errBodyOverloaded）。
type budgetReader struct {
	r        io.Reader
	h        *Handler
	tr       *bodyTracker
	reserved *int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		if !b.h.reserveBody(int64(n), b.tr) {
			return n, errBodyOverloaded
		}
		*b.reserved += int64(n)
	}
	return n, err
}

// readBody 读入请求体并施加安全上限：最多读 limit+1 字节，多出来的那一个字节就是
// 「超限」的证据。声明了 Content-Length 的超大上传与块上传在这里是同一条路径——
// 不去看头，因为头可以撒谎，读进去的字节不会。
//
// 三道闸：
//  1. Content-Length 已声明超限 → 不读，直接 413（省掉那次大分配）；
//  2. 读体走全局在途字节预算，超预算 503；
//  3. LimitReader(limit+1) 兜底（头撒谎 / 块上传）。
//
// 读到的字节在**整个请求期间**都占着预算（handler 之后还要多次 parse/marshal），
// 由 ServeHTTP 在请求结束时统一归还；没有 tracker（测试直调 readBody）时退化为
// 「读完即还」。
func (h *Handler) readBody(w http.ResponseWriter, r *http.Request) ([]byte, *bodyReadError) {
	limit := h.maxPayload()
	if r.ContentLength > limit {
		// 声明就超限：不读。仍排空有限字节，客户端才能读到那份 413。
		drainBody(w, r, limit)
		return nil, &bodyReadError{TooLarge: true, Limit: limit}
	}
	tr, _ := r.Context().Value(bodyTrackerKey{}).(*bodyTracker)
	var reserved int64
	releaseAll := func() {
		if reserved > 0 {
			h.releaseBody(reserved, tr)
			reserved = 0
		}
	}
	if tr == nil {
		defer releaseAll()
	}
	// WB-24：读体独立 60s 截止时间（不依赖全局 ReadTimeout 的 300s）。ResponseController
	// 会经 Unwrap 穿透 responseObserver/sseCommitWriter/responsesWriter/messagesWriter
	// 到达底层连接；测试/不支持 SetReadDeadline 的 ResponseWriter 返回 ErrNotSupported，
	// 忽略并保持既有行为。读完（含错误/超限路径）立即清零期限。
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(readBodyDeadline)); err == nil {
		defer func() { _ = http.NewResponseController(w).SetReadDeadline(time.Time{}) }()
	}
	start := time.Now()
	buf := &bytes.Buffer{}
	if r.ContentLength > 0 {
		// 一次按声明长度（封顶 limit+1）预留容量：bytes.Buffer 不会边读边翻倍。
		grow := r.ContentLength
		if grow > limit+1 {
			grow = limit + 1
		}
		buf.Grow(int(grow))
	}
	_, err := buf.ReadFrom(&budgetReader{r: io.LimitReader(r.Body, limit+1), h: h, tr: tr, reserved: &reserved})
	body := buf.Bytes()
	if wait := time.Since(start); wait > slowBodyWarn {
		// 只记元信息：路径、读了多长、多慢、声明了多少。不含 body 内容。
		log.Printf("WARN: [server] slow request body: %s %s read %d bytes in %s (Content-Length=%d)",
			r.Method, r.URL.Path, len(body), wait.Round(time.Millisecond), r.ContentLength)
	}
	if errors.Is(err, errBodyOverloaded) {
		releaseAll()
		return nil, &bodyReadError{Overloaded: true, Limit: h.bodyBudgetLimit()}
	}
	if int64(len(body)) > limit {
		releaseAll()
		drainBody(w, r, limit)
		return nil, &bodyReadError{TooLarge: true, Limit: limit}
	}
	if err != nil {
		releaseAll()
		return nil, &bodyReadError{Err: err}
	}
	// Windows PowerShell 的 Out-File/Set-Content -Encoding UTF8 默认写 UTF-8 BOM。不剥掉
	// 的话它只在外层 json.Valid（特判过 BOM）里通过，下游所有 json.Unmarshal/jsonscan
	// 都解析失败 → 别名/前缀剥离/prepareBody 全静默跳过，带 BOM 的原文照转上游吃 11101。
	// 预算仍按读入字节计（多出的 3B 随请求结束归还），这里只切消费视图。
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	return body, nil
}

// drainBody 排空剩余上传（读满 limit 字节或 2s 到点即停）。限时是为了不让一个慢速
// 客户端把连接和 goroutine 拖住。
func drainBody(w http.ResponseWriter, r *http.Request, limit int64) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.CopyN(io.Discard, r.Body, limit)
}

// writeBodyError 按协议的两种错误形状回包（OpenAI / Anthropic）。
func (h *Handler) writeBodyError(w http.ResponseWriter, berr *bodyReadError, anthropic bool) {
	status := http.StatusBadRequest
	code, typ := "invalid_request", "invalid_request_error"
	switch {
	case berr.TooLarge:
		status = http.StatusRequestEntityTooLarge
		code = "payload_too_large"
	case berr.Overloaded:
		status = http.StatusServiceUnavailable
		code, typ = "server_overloaded", "server_error"
		w.Header().Set("Retry-After", "1")
	}
	if anthropic {
		writeAnthropicError(w, status, typ, berr.Error())
		return
	}
	writeOpenAIError(w, status, code, berr.Error())
}

func (h *Handler) maxPayload() int64 {
	if h.cfg.MaxPayloadBytes > 0 {
		return h.cfg.MaxPayloadBytes
	}
	return defaultMaxPayloadBytes
}
