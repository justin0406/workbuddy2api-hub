// sse.go 处理上游 SSE 流：聚合成单个 OpenAI 响应，或透传给客户端。
package upstream

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/session"
)

// errEmptyStream 上游返回 200 但没有有效 SSE 数据帧（空流/只有注释/[DONE]）。
// 用哨兵错误替代裸 fmt.Errorf：StreamHint 的调用方（handler 流式路径）需要区分
// 「上游空流」与「客户端断连写失败」——空流是上游缺陷，应记 502 观测；写失败是
// 客户端已走，日志口径不同。Aggregate 与 StreamHint 共用同一哨兵（errors.Is 判定）。
var errEmptyStream = errors.New("upstream stream contained no valid data events")

// IsEmptyStreamError 报告错误是否为「上游空流」（无有效 SSE 帧）——供 handler
// 在流式路径把空流记为失败观测。**首选是 HeadVetoError**（零字节否决，见下）；
// 本哨兵只剩「注释/心跳行已写出、响应头已提交之后才是空流」这一种形态可达。
func IsEmptyStreamError(err error) bool { return errors.Is(err, errEmptyStream) }

// errOrphanMarkupStream 上游只吐出无配对开始标签的孤立 DSML 闭合标记，剥离后整条流
// 既无可见正文也无任何 tool_calls：流尾改发 error 帧并返回本哨兵，供 handler 记为
// stream_error 观测，避免客户端以空回复静默完成回合。
var errOrphanMarkupStream = errors.New("upstream stream contained only orphan native tool call closing tags")

// IsOrphanMarkupError 报告错误是否为「仅含孤立 DSML 闭合标记的残缺流」。
func IsOrphanMarkupError(err error) bool { return errors.Is(err, errOrphanMarkupStream) }

// ErrStreamCut 上游在没有任何终态（无 finish_reason、无 data: [DONE]）时断流，
// 且调用方要求把「断流」交给上层换号（伪流式路径）。普通透传路径不会看到它：
// continueReader 会把断流收尾成 error 帧（StreamInterruptedPayload）。
var ErrStreamCut = errors.New("upstream stream cut without terminal")

// sseWriteTimeout 单帧写客户端的超时（每帧写之前重置，不设全局 WriteTimeout）。
//
// 为什么需要：SSE 写此前没有任何期限——慢客户端（读完就不再读）会让 io.WriteString
// 永久阻塞在 socket 上，占住 handler goroutine、上游连接与账号在途名额，直到 TCP 层
// 超时（可能几十分钟）。逐帧设写截止时间既不会误杀合法的长流式生成（每帧都重新
// 给足 30s），又能让卡死的写按「客户端断开」处理。0 = 关闭（与不设一致）。
var sseWriteTimeout = 30 * time.Second

// sseReadBufSize SSE 读缓冲：帧通常 100–500B，64KB 对三层 reader（continue/stats/
// StreamHint）是 16–64 倍浪费；ReadString 对超长行会自动聚合分片，不设上限语义不变。
const sseReadBufSize = 16 << 10

// TouchWriteDeadline 把连接的写截止时间推到 now+sseWriteTimeout（写客户端之前调用）。
// HTTP/1.1 有效；不支持（HTTP/2 / httptest.Recorder 等）时静默忽略。
func TouchWriteDeadline(w http.ResponseWriter) {
	if sseWriteTimeout <= 0 || w == nil {
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(sseWriteTimeout))
}

// writeSSEFrame 分段写出一帧 `data: ` + payload + "\n\n"：原先整帧拼接每次都要再
// 复制一份 payload；net/http 自身有响应缓冲，三段写仍是内存拷贝、不增加系统调用。
func writeSSEFrame(w io.Writer, payload string) error {
	if _, err := io.WriteString(w, "data: "); err != nil {
		return err
	}
	if _, err := io.WriteString(w, payload); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n\n")
	return err
}

// setSSEHeaders 设置三种出口（StreamHint / SynthesizeStream / PseudoKeepalive）共用的 SSE 头。
func setSSEHeaders(h http.Header) {
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
}

// emptyStreamErrorFrame 空流兜底 error 帧（与 StreamHint 内部的收尾逐字节一致）。
const emptyStreamErrorFrame = `{"error":{"message":"empty upstream stream","type":"upstream_error","code":"upstream_parse"}}`

// orphanMarkupErrorFrame 残缺孤立闭标签流兜底 error 帧（剥离后既无可见正文也无工具调用）。
const orphanMarkupErrorFrame = `{"error":{"message":"upstream returned orphan native tool call closing tag(s) without call body","type":"upstream_error","code":"upstream_parse"}}`

// WriteEmptyStreamFallback 写「空流」兜底收尾：一帧 error + [DONE]。
//
// 给拿了 HeadStallError 却决定不再重开的调用方用：只返回错误、不写任何字节，
// 客户端会拿着 200 干等到自己的超时——空流在协议上必须有终态。
func WriteEmptyStreamFallback(w io.Writer) {
	_, _ = io.WriteString(w, "data: "+emptyStreamErrorFrame+"\n\n")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

// HeadStallError 首包后卡死：上游在写出任何**正文**之前就断了或空闲超时。
//
// 与 HeadVetoError 的分工：veto 是「一个字节都没写」，调用方换号重来对客户端
// 完全无痕；stall 是「只写过注释/role/usage 帧」，响应头已提交但正文还没开始——
// 调用方可以重开一次上游、往同一条响应里继续写，客户端看到的是「多等了一会儿」
// 而不是「流断了」。判据只看正文：role/usage/finish 都不算，tool_calls 与
// 非空 content 才算（工具调用本身就是客户端可见的产出）。
type HeadStallError struct{ Err error }

func (e *HeadStallError) Error() string {
	if e == nil || e.Err == nil {
		return "upstream stalled before content"
	}
	return "upstream stalled before content: " + e.Err.Error()
}

func (e *HeadStallError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// frameHasContent 报告一帧是否携带**客户端可见的正文**。
//
// 用字符串判而不是解 JSON：这帧的规范化结果就在手边，而这里每次写帧都要过一遍，
// 多一次 Unmarshal 是纯浪费。误判方向是安全的——判成「有正文」只会让调用方放弃
// 重试（保守），不会让它在正文之后重开、产出重复内容。
func frameHasContent(raw string) bool {
	if strings.Contains(raw, `"tool_calls"`) {
		return true
	}
	const key = `"content":"`
	for i := 0; ; {
		j := strings.Index(raw[i:], key)
		if j < 0 {
			return false
		}
		k := i + j + len(key)
		if k < len(raw) && raw[k] != '"' {
			return true
		}
		i = k
	}
}

// HeadVetoError 首帧否决：网关向客户端写出第一个字节**之前**，上游第一帧就是
// error 帧（6004 限流 / 审核 / 会话失效），或干脆一个有效帧都没有。
//
// 为什么单独成一类：这一帧不是「已开流的失败」，整次尝试对客户端无痕——调用方
// 可以照常换号重试，客户端最终拿到别的号的成功响应，而不是「HTTP 200 + error
// 帧」（SSE 一旦发过字节就无法改状态码，此前只能这么兜底）。
//
// Payload 是 error 帧原文（空串 = 零有效帧），供调用方按分类处置账号，并在轮转
// 全败时把原文透传给客户端。
type HeadVetoError struct{ Payload string }

func (e *HeadVetoError) Error() string {
	if e.Payload == "" {
		return "upstream produced no frame before head commit"
	}
	return "upstream error frame before head commit: " + e.Payload
}

// StreamFrameError 上游在 HTTP 200 的 SSE 流内投递的业务失败帧。
//
// 与 HeadVetoError 的分工：HeadVetoError 只覆盖流式路径「首个字节写出前」的否决；
// 非流式路径要等 Aggregate 读完才知道结果，但此时响应头同样一个字节都没写，
// 换号对客户端完全无痕。此类型就是非流式侧的「可换号失败」信号。
//
// Payload 统一是标准 error 帧原文：标准 {"error":{...}} 形态原样保留，顶层
// {code,msg,displayMsg} 形态经 streamErrorPayload 改写（与 writeFrame 的透出
// 形态一致），handler 可直接用 Kind 分类、把原文透传给客户端。
type StreamFrameError struct {
	Code    int
	Message string
	Payload string
}

func (e *StreamFrameError) Error() string {
	return fmt.Sprintf("upstream error frame in 200 stream: code=%d message=%s", e.Code, e.Message)
}

// Kind 给出与 HTTP 错误路径同一套分类，handler 不需要再解析 payload。
func (e *StreamFrameError) Kind() ErrKind { return FrameKind(e.Payload) }

// TruncationFinishReason 上游没有给出正常收尾时（既无 finish_reason 也无
// data: [DONE] 就 EOF = 断流）在非流式聚合（Aggregate）里如实上报的截断终态取值。
//
// 为什么是 "length"：OpenAI 协议的 finish_reason 词表里没有「上游断流」这一项，
// 而客户端真正需要知道的事实是「这条输出是残缺的，别当完整结果用」——"length"
// 是唯一既合法又让三条适配器如实标截断的取值：
//   - chat：finish_reason="length"（客户端据此提示被截断）；
//   - responses：response.incomplete + incomplete_details.reason=max_output_tokens；
//   - messages：stop_reason="max_tokens"。
//
// 流式路径不再用它（issue #418）：流式下补 length 会让客户端把网络断流读成
// 「输出 token 耗尽」而放弃重试，断流改补 StreamInterruptedPayload。非流式是
// 整条响应落盘后才回，改报错等于丢掉已生成的内容，故仍用 length 标截断。
const TruncationFinishReason = "length"

// StreamInterruptedPayload 流式路径补的 error 帧：上游流在正常收尾前断开，且网关
// 内部续写/重试没能接上。用 error 帧而不是 finish_reason=length —— 后者在 OpenAI
// 协议里是「模型撞了输出上限」的语义，Agent 客户端收到就当这一轮正常结束、不再
// 重试；断流是网络故障，得让客户端的重试/退避介入（issue #418）。responses 适配器
// 把它折成 response.failed，messages 适配器折成 event: error。
const StreamInterruptedPayload = `{"error":{"message":"Upstream SSE stream failed: connection closed before completion","type":"upstream_error","code":"upstream_stream_interrupted"}}`

// Aggregate 读取完整 SSE 流，聚合 delta.content 为单个 OpenAI chat.completion 响应。
// 分片/半行由 bufio.Reader.ReadString 处理；遇到 "data: [DONE]" 结束。
// tool_calls 以流式 delta 到达（按 index 合并：首片带 id/type/name，后续只带 arguments 片段）。
// sseBufPool 复用流式读取用的 16KB bufio.Reader（WB-04 第 4 步缓冲池化：只池化
// bufio/字节，不池化任何帧对象）。归还前 Reset 成空 reader，不保留对上游 body 的引用。
var sseBufPool = sync.Pool{New: func() any {
	return bufio.NewReaderSize(strings.NewReader(""), sseReadBufSize)
}}

func newSSEBufReader(r io.Reader) *bufio.Reader {
	br := sseBufPool.Get().(*bufio.Reader)
	br.Reset(r)
	return br
}

func putSSEBufReader(br *bufio.Reader) {
	if br == nil {
		return
	}
	br.Reset(strings.NewReader(""))
	sseBufPool.Put(br)
}

func Aggregate(r io.Reader) (map[string]any, error) {
	br := newSSEBufReader(r)
	defer putSSEBufReader(br)
	var (
		id, model     string
		created       float64
		content       strings.Builder
		reasoning     strings.Builder
		role          = "assistant"
		finishReason  = "stop"
		usage         map[string]any
		gotAnyContent bool
		validEvents   int
		sawDone       bool // 上游显式发过 data: [DONE]（正常收尾）
		sawFinish     bool // 上游显式给过非空 finish_reason（与默认值 "stop" 区分开）
		toolCalls     = map[int]map[string]any{}
		toolOrder     []int
		// toolSeq 缺 index 的 tool_call 的分配序号源：跨帧延续「最近分配」槽位，
		// 同帧内递增（见 mergeToolCallsChunk 注释）。
		toolSeq int
		// idIndex id → 已分配的 index：跨帧持续（延续碎片的 id 常出现在后续帧），
		// 供缺 index 时按 id 归位既有调用（见 mergeToolCallsChunk 注释）。
		idIndex = map[string]int{}
		// frameErr 本流第一个业务错误帧（标准 error 帧或顶层 code/msg 帧）。
		// 只在聚合体没有任何可交付产出时生效：有正文/推理/工具调用的流里，
		// 迟到错误帧不能把已经生成的内容判死。
		frameErr *StreamFrameError
	)
	// appendContent 是「已取到正文」（gotAnyContent latch）的唯一写入点：delta 与
	// message 两路 content 都必须经此并入，规约只有一份（issue #142）——
	//   S1 空串不算「已取到正文」、不占 latch 名额：OpenAI 风格 role-only 首帧
	//      （delta.content=""）和整条空 message 帧是常态帧，若空串置位 latch，
	//      后续真正文会被 message 回退分支的 !gotAnyContent 守卫静默拒绝；
	//   S2 空串本身也无可追加字节，跳过 WriteString 与追加语义自洽。
	appendContent := func(txt string) {
		if txt == "" {
			return
		}
		content.WriteString(txt)
		gotAnyContent = true
	}
	// mergeToolCallsChunk 把一段 tool_calls 数组按 index 合并进累计表。
	// delta（流式分片，按 index 累积）与 message（非 delta 整条）共用同一合并逻辑，
	// 保证「上游给的身份/函数名不丢、arguments 拼接语义一致」。
	//
	// index 缺失兼容：OpenAI 规范要求 delta 帧的 tool_call 带 index（标记分片归属），
	// 但部分上游省略它。此前缺 index 一律归 0——多调用场景下不同 call 被合并进同一
	// index 槽，arguments 串联、name 互相覆盖（数据污染）。修法按「id 优先、lastIdx 兜底」：
	//   - 带 index → 按 index 累积（合规形态，零改动）；
	//   - 缺 index 带 id 且 id 已见过 → 延续该 id 所在 index；
	//   - 缺 index 带 id 且 id 是新的 → 开新序号（多调用不合并）；
	//   - 缺 index 无 id → 追加到最近收到碎片的 index（单个调用的延续分片无 id
	//     是标准形态），无既往则开新号。
	// 带 index 的碎片照常按 index 累积，不受影响。
	// nextToolIndex 分配下一个不冲突的缺 index 序号：从 toolSeq 起递增跳过既有
	// index（合规流的 index 是 0..N-1，缺 index 的补位不能覆盖它们）。
	nextToolIndex := func() int {
		for {
			idx := toolSeq
			toolSeq++
			if _, used := toolCalls[idx]; !used {
				return idx
			}
		}
	}
	mergeToolCallsChunk := func(tcs []any) {
		for _, tc := range tcs {
			call, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			cid := ""
			if v, ok := call["id"].(string); ok {
				cid = strings.TrimSpace(v)
			}
			idx := -1
			if v, ok := call["index"].(float64); ok {
				idx = int(v)
			} else if cid != "" {
				if mid, seen := idIndex[cid]; seen {
					idx = mid // 该 id 已归位过：延续既有调用（跨帧有效）
				} else {
					idx = nextToolIndex()
				}
			} else if len(toolOrder) > 0 {
				idx = toolOrder[len(toolOrder)-1] // 无 id 碎片：延续最近调用
			} else {
				idx = nextToolIndex()
			}
			merged, seen := toolCalls[idx]
			if !seen {
				merged = map[string]any{"index": idx}
				toolCalls[idx] = merged
				toolOrder = append(toolOrder, idx)
			}
			if cid != "" {
				idIndex[cid] = idx
			}
			if mid, _ := merged["id"].(string); strings.TrimSpace(mid) != "" {
				idIndex[strings.TrimSpace(mid)] = idx
			}
			mergeToolCallDelta(merged, call)
		}
	}
	// mergeMessageFields 把非 delta 的完整 message 内容并入聚合（message 是整条下发，
	// 非流式拼接，content 只取一次）。role/reasoning_content/tool_calls 与 delta 分支
	// 同构透出；content 同样置 gotAnyContent，与 delta 路径的 latch 语义一致
	// （一帧整条 message 之后，后续 delta 帧不重复追加）。
	mergeMessageFields := func(msg map[string]any) {
		if r2, ok := msg["role"].(string); ok && r2 != "" {
			role = r2
		}
		if txt, ok := msg["content"].(string); ok {
			appendContent(txt)
		}
		if rc, ok := msg["reasoning_content"].(string); ok {
			reasoning.WriteString(rc)
		}
		if tcs, ok := msg["tool_calls"].([]any); ok {
			mergeToolCallsChunk(tcs)
		}
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if payload, isData := ParseSSELine(line); isData {
			if payload == "[DONE]" {
				// 上游显式结束：停止读取，DONE 之后的任何数据一律忽略。
				sawDone = true
				break
			} else {
				// 粘帧（issue #197）：一个 data 行里首尾相接两个以上 JSON 对象时整行解析失败，
				// 原先两份内容都被静默丢掉；拆开后逐份并入聚合。
				var chunks []map[string]any
				var whole map[string]any
				if json.Unmarshal([]byte(payload), &whole) == nil {
					chunks = []map[string]any{whole}
				} else {
					for _, part := range SplitConcatenatedJSON(payload) {
						var c map[string]any
						if json.Unmarshal([]byte(part), &c) == nil {
							chunks = append(chunks, c)
						}
					}
				}
				for _, chunk := range chunks {
					// 有效事件计数：仅 JSON 解析成功的数据帧计入（解析失败沿用静默 continue）。
					validEvents++
					// 业务错误帧只登记、不污染聚合：是否有产出在循环结束后统一判
					// （有正文/推理/工具调用的流照常交付，迟到错误帧只留痕）。
					if frameErr == nil {
						frameErr = streamFrameError(chunk)
					}
					if v, ok := chunk["id"].(string); ok && id == "" {
						id = v
					}
					if v, ok := chunk["model"].(string); ok && model == "" {
						model = v
					}
					if v, ok := chunk["created"].(float64); ok && created == 0 {
						created = v
					}
					if u, ok := chunk["usage"].(map[string]any); ok {
						usage = u
					}
					if ch, ok := chunk["choices"].([]any); ok {
						for _, ci := range ch {
							c, _ := ci.(map[string]any)
							if c == nil {
								continue
							}
							if fr, ok := c["finish_reason"].(string); ok && fr != "" {
								finishReason = fr
								sawFinish = true
							}
							if delta, ok := c["delta"].(map[string]any); ok {
								if r2, ok := delta["role"].(string); ok && r2 != "" {
									role = r2
								}
								if txt, ok := delta["content"].(string); ok {
									appendContent(txt)
								}
								if rc, ok := delta["reasoning_content"].(string); ok {
									reasoning.WriteString(rc)
								}
								if tcs, ok := delta["tool_calls"].([]any); ok {
									mergeToolCallsChunk(tcs)
								}
							}
							// 有的上游把完整消息放在 message 里（非 delta）：
							// 整条并入（role/content/reasoning_content/tool_calls），
							// 与 delta 分支同构。delta 已取过正文（gotAnyContent）则跳过
							// （避免与 delta 路径重复拼接——PR #134 的 latch 语义）。
							if msg, ok := c["message"].(map[string]any); ok && !gotAnyContent {
								mergeMessageFields(msg)
							}
						}
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
	}
	if validEvents == 0 {
		// 上游返回 200 但没有任何有效数据事件（空流/只有 [DONE]/只有注释行）：
		// 不再合成空 content 的假成功响应，直接报错，由 handler 映射为 502 upstream_parse。
		return nil, errEmptyStream
	}
	// 流内业务错误帧 + 本次聚合零产出：这不是「成功但内容为空」，而是上游用
	// HTTP 200 投递的失败（额度耗尽/限流/审核/队列满等）。返回带原文的类型错误，
	// 由 handler 按首帧否决同口径处置账号并换号——客户端还没收到任何字节。
	//
	// 判据只认「正文/推理/工具调用全空」：只要上游真的产出过任何一项，就把内容
	// 交给客户端（迟到错误帧最多记日志），绝不因为一个错误帧丢掉已生成的内容。
	if frameErr != nil && !gotAnyContent && reasoning.Len() == 0 && len(toolOrder) == 0 {
		return nil, frameErr
	}
	// 断流如实上报：既没给 finish_reason 也没给 data: [DONE] 就 EOF（上游连接中断），
	// 此时 finishReason 还是初始默认值 "stop"——直接下发等于告诉客户端「模型正常
	// 说完了」，而半截正文/残缺 tool_calls 会被当完整结果。同一判据（!sawDone）下方
	// 处理 tool_calls 时早已在用，这里只是让它同时出现在客户端可见的 finish_reason 上。
	// 已收到任一正常收尾信号（sawFinish 或 sawDone）则一律不动。
	if !sawDone && !sawFinish {
		finishReason = TruncationFinishReason
	}
	if id == "" {
		id = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	if created == 0 {
		created = float64(time.Now().Unix())
	}
	message := map[string]any{
		"role":    role,
		"content": content.String(),
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolOrder) > 0 {
		sort.Ints(toolOrder)
		calls := make([]map[string]any, 0, len(toolOrder))
		for _, idx := range toolOrder {
			calls = append(calls, toolCalls[idx])
		}
		// P1b：流被截断时 tool_call 的 arguments 是残缺 JSON（解析失败），不把脏参数
		// 交给客户端——残留分片会被客户端解析成非法 JSON 卡死会话。截断的两个来源：
		//   - finish_reason=="length"（模型因 max_tokens 提前中止）；
		//   - 上游连接中断（EOF 收尾但未发 data: [DONE]，sawDone=false）。
		// 完整参数原样保留（正例零改动）；空参数（无参工具）不是截断，同样保留。
		// 此前只认 finish_reason=="length"，EOF 截断的 tool_calls 残缺参数被原样下发。
		if finishReason == "length" || !sawDone {
			calls = dropTruncatedToolCalls(calls)
		}
		// 收尾补齐仍为空的 id/type（上游整条流都没给 ID 的形态，issue #547）。
		for _, call := range calls {
			if v, _ := call["id"].(string); strings.TrimSpace(v) == "" {
				call["id"] = newToolCallID()
			}
			if v, _ := call["type"].(string); strings.TrimSpace(v) == "" {
				call["type"] = "function"
			}
		}
		if len(calls) > 0 {
			message["tool_calls"] = calls
		}
	}
	resp := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": int64(created),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finishReason,
			},
		},
	}
	if usage != nil {
		// OpenAI 非流式 usage 必含 total_tokens。上游若只发 prompt_tokens +
		// completion_tokens（部分上游末帧缺 total），网关合成补齐——否则严格按
		// schema 校验的客户端收不到 total_tokens。已有 total 或二者缺一不补
		// （不臆造：单边有值无法合成可信的 total）。
		resp["usage"] = normalizeUsageCacheAliases(ensureUsageTotal(usage))
	}
	return resp, nil
}

// ensureUsageTotal 在 usage 缺 total_tokens 但 prompt_tokens/completion_tokens 都在时
// 补齐 total = prompt + completion（通过新 map 合并，不修改原上游 map）。
// 任一缺失或已有 total 时原样返回。
func ensureUsageTotal(u map[string]any) map[string]any {
	if _, ok := u["total_tokens"]; ok {
		return u
	}
	pt, pok := num64(u["prompt_tokens"])
	ct, cok := num64(u["completion_tokens"])
	if !pok || !cok {
		return u
	}
	out := make(map[string]any, len(u)+1)
	for k, v := range u {
		out[k] = v
	}
	out["total_tokens"] = pt + ct
	return out
}

// num64 把 JSON number（float64/int64 均可）归一为 float64；非数字返回 ok=false。
//
// 注意与 payload.go 的类型 switch 语义不同：那边是翻译请求别名字段（非数字拒绝
// 整个请求），这边是聚合响应求和（非数字只跳过合成）。防后人合并两处。
func num64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	default:
		return 0, false
	}
}

// mergeToolCallDelta 把流式 tool_call 片段合并到累计对象：
// id/type/function.name 只认首个非空值（后续空串/不同值不覆盖，issue #547），
// function.arguments 拼接。
func mergeToolCallDelta(merged, delta map[string]any) {
	if v, ok := delta["id"].(string); ok && strings.TrimSpace(v) != "" {
		if cur, _ := merged["id"].(string); strings.TrimSpace(cur) == "" {
			merged["id"] = strings.TrimSpace(v)
		}
	}
	if v, ok := delta["type"].(string); ok && strings.TrimSpace(v) != "" {
		if cur, _ := merged["type"].(string); strings.TrimSpace(cur) == "" {
			merged["type"] = strings.TrimSpace(v)
		}
	}
	df, _ := delta["function"].(map[string]any)
	if df == nil {
		return
	}
	mf, _ := merged["function"].(map[string]any)
	if mf == nil {
		mf = map[string]any{}
		merged["function"] = mf
	}
	if v, ok := df["name"].(string); ok && strings.TrimSpace(v) != "" {
		if cur, _ := mf["name"].(string); strings.TrimSpace(cur) == "" {
			mf["name"] = v
		}
	}
	if v, ok := df["arguments"].(string); ok && v != "" {
		if prev, _ := mf["arguments"].(string); prev != "" {
			mf["arguments"] = prev + v
		} else {
			mf["arguments"] = v
		}
	}
}

// stripToolCallNames 收敛流式 tool_calls 的 name 语义为「每个 index 只出现一次」：
// 首片保留 function.name，同一 index 后续分片里的 name 键一律删除（无论上游是
// 空串还是重复非空串）。这是 OpenAI 官方流的真实形态——首帧带 name，后续帧只带
// arguments 片段、不再出现 name 键——因此是累加型与覆盖型客户端的共同祖先行为。
//
// 两类消费模型在该形态下同时正确：
//   - 累加型（官方 WorkBuddy/CodeBuddy `name += tc_function?.name || ""`）：
//     后续分片 name 键缺失 → 追加空串，累积 name 保持唯一，不再拼成 Bash×帧数（issue #82）。
//   - 覆盖型（hawklithm#2 / Grok Build `name ?? state.name` 或 `if (name) state.name = name`）：
//     后续分片 name 键缺失 → 保留已建好的首帧 name，不被空串意外清空。
//     键缺失是比空串更安全的形态：`??` 与 truthy 守卫对缺失键必然保留旧值，
//     而对空串，`??` 会误判为重设并清空工具名。
//
// seen 记录每个 index 是否已发过首片（与 name 是否非空无关）；删除是幂等的。
// 键为 index 的文本形式；无 index 字段的上游改用调用 id（见下），无 id 则作为
// 单一匿名调用处理。
// 只动 function.name 键，id/type/arguments 原样透传。
func stripToolCallNames(obj map[string]any, seen map[string]bool) {
	choices, _ := obj["choices"].([]any)
	for _, ci := range choices {
		c, _ := ci.(map[string]any)
		if c == nil {
			continue
		}
		delta, _ := c["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		tcs, _ := delta["tool_calls"].([]any)
		for _, tci := range tcs {
			tc, _ := tci.(map[string]any)
			if tc == nil {
				continue
			}
			// 键：上游给了 index 就用它；没给 index 的中转（与 mergeToolCallsChunk 同族）
			// 改用调用 id——否则同帧里多个无 index 的调用会全挤进同一个键，第二个调用的
			// name 被当"重复分片"删掉，客户端拿到没名字的调用、派发不了。
			key := "i:0"
			if v, ok := tc["index"].(float64); ok {
				key = fmt.Sprintf("i:%d", int(v))
			} else if id, ok := tc["id"].(string); ok && id != "" {
				key = "id:" + id
			}
			if seen[key] {
				// 已发过首片：删除本分片的 name 键（存在即删，幂等）。
				if fn, _ := tc["function"].(map[string]any); fn != nil {
					delete(fn, "name")
				}
				continue
			}
			// 首现：保留 name 键原样（上游首片通常带非空 name；空 name 也照发，
			// 与 OpenAI 对「首帧无 name」的容忍一致），随后分片统一删除。
			seen[key] = true
		}
	}
}

// newToolCallID 为缺失/空白工具调用 ID 生成稳定的非空 ID（issue #547）。
// 严格客户端（Codex app-server / T3 Code）要求 call_id 非空，否则中断 turn。
func newToolCallID() string {
	return "call_wb_" + session.NewMessageID()[:16]
}

type streamToolKey struct {
	choice int
	key    string
}

type streamToolState struct {
	nameSent bool
}

// streamToolKeyOf 取一条 tool_call 分片的去重键：优先 index；上游省略 index
// 时用调用 id（本仓既有口径，同帧多个无 index 调用不会互相删 name）；都没有
// 时归到匿名槽位。choice 也入键，多 choice 流互不串扰。
func streamToolKeyOf(choiceIdx int, tc map[string]any) streamToolKey {
	key := "i:0"
	if v, ok := tc["index"].(float64); ok {
		key = fmt.Sprintf("i:%d", int(v))
	} else if id, ok := tc["id"].(string); ok && strings.TrimSpace(id) != "" {
		key = "id:" + strings.TrimSpace(id)
	}
	return streamToolKey{choice: choiceIdx, key: key}
}

// normalizeStreamToolCalls 在流式透传前统一 tool_calls 的身份字段（issue #547）：
//   - 首片 id 缺失/空白 → 生成 call_wb_xxx；type 缺失/空白 → function；
//   - 后续分片一律删除 id（上游偶尔带空串，覆盖会抹掉客户端已存的有效 call_id）；
//   - function.name 只在首次出现非空值时保留；首片只有 id 没有 name 时，允许后续
//     分片补上 name（旧实现按「首片即 seen」直接删掉后续 name，会丢工具名）。
func normalizeStreamToolCalls(obj map[string]any, state map[streamToolKey]*streamToolState) {
	choices, _ := obj["choices"].([]any)
	for _, ci := range choices {
		c, _ := ci.(map[string]any)
		if c == nil {
			continue
		}
		choiceIdx := 0
		if v, ok := c["index"].(float64); ok {
			choiceIdx = int(v)
		}
		delta, _ := c["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		tcs, _ := delta["tool_calls"].([]any)
		for _, tci := range tcs {
			tc, _ := tci.(map[string]any)
			if tc == nil {
				continue
			}
			key := streamToolKeyOf(choiceIdx, tc)
			st := state[key]
			fn, _ := tc["function"].(map[string]any)
			if st == nil {
				id, _ := tc["id"].(string)
				if strings.TrimSpace(id) == "" {
					id = newToolCallID()
				}
				tc["id"] = id
				typ, _ := tc["type"].(string)
				if strings.TrimSpace(typ) == "" {
					tc["type"] = "function"
				}
				st = &streamToolState{}
				state[key] = st
				if fn != nil {
					if name, _ := fn["name"].(string); strings.TrimSpace(name) != "" {
						st.nameSent = true
					}
				}
				continue
			}
			delete(tc, "id")
			if fn != nil {
				name, _ := fn["name"].(string)
				if st.nameSent || strings.TrimSpace(name) == "" {
					delete(fn, "name")
				} else {
					st.nameSent = true
				}
			}
		}
	}
}

// StreamErrorFrame 识别「HTTP 200 流里内嵌的失败帧」，返回 (code, message, ok)。
//
// 上游把安全策略拦截（11140 request illegal）这类失败塞在 SSE 里，报文是**顶层**
// {code,msg,displayMsg}——既没有 choices 也没有 error。normalizeFrame 的白名单会把
// code/msg 一并剥掉，客户端于是只看到「干净地停止、无任何失败」，我们自己的日志也只
// 剩一条「段无 finish 结束」，把策略拦截误记成上游断流。
//
// 判据必须**窄**：只认「没有 choices 的帧」——正文里出现「安全审核」「request illegal」
// 甚至字面 11140 都是常态（模型讨论这类话题时就会说这几个词），按文本判必误伤。
func StreamErrorFrame(obj map[string]any) (int, string, bool) {
	if _, has := obj["choices"]; has {
		return 0, "", false
	}
	if _, has := obj["error"]; has { // 已是标准 error 帧：走既有 error-passthrough
		return 0, "", false
	}
	code, _ := obj["code"].(float64)
	if code <= 0 {
		return 0, "", false
	}
	msg, _ := obj["msg"].(string)
	if msg == "" {
		msg, _ = obj["displayMsg"].(string)
	}
	return int(code), msg, true
}

// streamFrameError 把一帧错误载荷归一成 *StreamFrameError：
//   - 标准 {"error":{...}}：原文保留（error 对象里的 code 可能是数字或字符串，
//     字符串码只用于日志，分类仍以 Payload 为准）；
//   - 顶层 {code,msg,displayMsg}（StreamErrorFrame 判据）：改写成标准 error 帧，
//     与流式 writeFrame 的透出形态一致，requestId 不丢；
//   - 带 choices 的帧不是纯错误帧（上游可能在正文帧里夹 error 字段），返回 nil。
func streamFrameError(chunk map[string]any) *StreamFrameError {
	if _, hasChoices := chunk["choices"]; hasChoices {
		return nil
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return nil
	}
	if e, ok := chunk["error"].(map[string]any); ok {
		msg, _ := e["message"].(string)
		code := 0
		switch v := e["code"].(type) {
		case float64:
			code = int(v)
		case string:
			if n, err := strconv.Atoi(v); err == nil {
				code = n
			}
		}
		return &StreamFrameError{Code: code, Message: msg, Payload: string(raw)}
	}
	if code, msg, ok := StreamErrorFrame(chunk); ok {
		return &StreamFrameError{Code: code, Message: msg,
			Payload: streamErrorPayload(code, msg, string(raw))}
	}
	return nil
}

// frameHasClientOutput 报告一帧是否给客户端交付了可见产出（正文/推理/工具调用）。
// role-only、usage-only、finish-only 帧不算：它们本身没有内容，先写出去只会
// 让紧随其后的额度错误帧失去换号窗口（SSE 一旦发过字节就改不了状态码）。
func frameHasClientOutput(obj map[string]any) bool {
	chs, _ := obj["choices"].([]any)
	for _, ci := range chs {
		c, _ := ci.(map[string]any)
		if c == nil {
			continue
		}
		for _, key := range []string{"delta", "message"} {
			m, _ := c[key].(map[string]any)
			if m == nil {
				continue
			}
			if v, _ := m["content"].(string); v != "" {
				return true
			}
			if v, _ := m["reasoning_content"].(string); v != "" {
				return true
			}
			if tcs, _ := m["tool_calls"].([]any); len(tcs) > 0 {
				return true
			}
		}
	}
	return false
}

// streamErrorPayload 把内嵌失败帧改写成标准 error 帧：客户端据此看到真实失败，
// 而不是一个空 chunk。code/message 原样带上，requestId 有则带上（排障靠它对上游工单），
// 其余字段不编造。
func streamErrorPayload(code int, msg, payload string) string {
	e := map[string]any{"message": msg, "code": code}
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) == nil {
		if rid, ok := obj["requestId"].(string); ok && rid != "" {
			e["requestId"] = rid
		}
	}
	raw, err := json.Marshal(map[string]any{"error": e})
	if err != nil {
		return payload
	}
	return string(raw)
}

// ParseSSELine 统一 SSE 数据行解析（WB-14）：StreamHint / Aggregate / chatStatsReader /
// continueReader / responses / messages 共用同一口径——识别 "data:" 前缀（SSE 规范允许
// 冒号后省略空格），剥掉**至多一个**可选前导空格（再多的空格属于 payload 本身）。
// 非 data 行返回 ok=false。
func ParseSSELine(line string) (payload string, ok bool) {
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	payload = line[len("data:"):]
	if strings.HasPrefix(payload, " ") {
		payload = payload[1:]
	}
	return payload, true
}

// normalizeFrame 以 OpenAI 流式规范白名单重建帧：仅保留标准字段，
// 剔除上游噪声（finish_reason:"" → null、空 content/refusal、空 tool_calls 列表、
// 空占位 function_call、顶层未知字段），空 delta 键一律省略，
// usage 缺失 → null，保证任意标准客户端按规范解析。
func normalizeFrame(obj map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"id", "object", "created", "model", "system_fingerprint", "service_tier"} {
		if v, ok := obj[k]; ok && v != nil {
			out[k] = v
		}
	}
	if _, ok := out["object"]; !ok {
		out["object"] = "chat.completion.chunk"
	}
	if _, ok := out["id"]; !ok {
		out["id"] = "chatcmpl-wb2api"
	}
	if chs, ok := obj["choices"].([]any); ok {
		nchs := make([]any, 0, len(chs))
		for _, ci := range chs {
			c, ok := ci.(map[string]any)
			if !ok {
				continue
			}
			nc := map[string]any{}
			if idx, ok := c["index"]; ok {
				nc["index"] = idx
			}
			delta := map[string]any{}
			if d, ok := c["delta"].(map[string]any); ok {
				if v, ok := d["role"].(string); ok && v != "" {
					delta["role"] = v
				}
				if v, ok := d["content"].(string); ok && v != "" {
					delta["content"] = v
				}
				if v, ok := d["reasoning_content"].(string); ok && v != "" {
					delta["reasoning_content"] = v
				}
				if v, ok := d["refusal"].(string); ok && v != "" {
					delta["refusal"] = v
				}
				if tcs, ok := d["tool_calls"].([]any); ok && len(tcs) > 0 {
					delta["tool_calls"] = tcs
				}
				if fc, ok := d["function_call"]; ok && fc != nil {
					// 空占位 function_call（name/arguments 全空）视为噪声剔除
					keep := false
					if fcm, ok2 := fc.(map[string]any); ok2 {
						n, _ := fcm["name"].(string)
						a, _ := fcm["arguments"].(string)
						keep = n != "" || a != ""
					} else {
						keep = true
					}
					if keep {
						delta["function_call"] = fc
					}
				}
			}
			nc["delta"] = delta
			if fr, ok := c["finish_reason"].(string); ok && fr != "" {
				nc["finish_reason"] = fr
			} else {
				nc["finish_reason"] = nil
			}
			nchs = append(nchs, nc)
		}
		if len(nchs) == 0 {
			// 空 choices 帧（上游的纯 usage 帧 / 解析不出 choice 的空壳）按规范合法，
			// 但严格客户端（Google Antigravity 等）见到 `"choices":[]` 就整轮报
			// "no choices in chunk" 判失败。补一个空 delta 的 choice：信息量等价，
			// 宽松与严格两种解析器都收（hub 8cb604d 的实测形态）。
			// 不带 finish_reason 键——空值也像个终态，按 "finish_reason" 计终态的
			// 客户端/日志会把它当第二个收尾。
			nchs = append(nchs, map[string]any{"index": 0, "delta": map[string]any{}})
		}
		out["choices"] = nchs
	}
	if rawUsage, ok := obj["usage"]; ok {
		if u, ok := rawUsage.(map[string]any); ok {
			out["usage"] = normalizeUsageCacheAliases(u)
		} else {
			out["usage"] = rawUsage
		}
	} else {
		out["usage"] = nil
	}
	return out
}

// Stream 透传上游 SSE 到 w（逐帧规范化后 flush），保证至少写一个 [DONE]。
// 调用方必须先设置过 status 200；本函数自设 SSE headers。
// 流式策略：逐帧透传（规范化已剥空 content 噪声），恢复与上游一致的平滑流式。
//
// StreamHint 变体（gateway_hint 任务）：上游 error 帧透传时附加
// error.gateway_hint 字段——message 原文不动，hint 并列补充；hintFn 返回空串
// 或 nil 时与 Stream 行为逐字节一致。
func Stream(w http.ResponseWriter, r io.Reader) error {
	return StreamHint(w, r, nil)
}

// StreamOption StreamHint 的可选行为开关。
type StreamOption func(*streamOptions)

type streamOptions struct {
	markup    *MarkupRepair
	echoModel string
	// clientGone 客户端是否已经断开（handler 传 r.Context().Err()!=nil）。
	// 只用于「日志归因」：客户端自己走了，上游只是被动跟随，那条「上游未给终态」
	// 的 WARN 就不该记（线上实测过一次 pkill 客户端就刷出一条 WARN，进「错误汇总」
	// 的未归类桶，把真正的上游断流盖掉）。
	clientGone func() bool
	// stallRetry 见 WithStallRetry。
	stallRetry bool
	// headKeepalive 首帧心跳间隔（见 headkeepalive.go）；0 = 关闭。
	headKeepalive time.Duration
	// firstFrameOK 首帧否决窗口关闭（第一帧确认不是上游错误）时回调一次。
	// 调用方用它把「成功记账」推迟到真的拿到可用帧之后：此前 NoteSuccess 在
	// 只拿到 200 响应头时就算成功，首帧否决换号会先把失败计数清零再记错，
	// 于是 401 计数（离禁用差几次）被反复抹掉。
	firstFrameOK func()
}

// WithClientGoneFn 注入「客户端是否已断开」的判定（可为 nil）。
// WithStallRetry 让「空流 / 正文前断流」返回 HeadStallError 而不是就地写兜底
// error 帧，由调用方决定要不要重开一次上游（handler 用它做「首包后卡死同号重开」）。
//
// 默认关闭：不重开的调用方（以及既有的空流用例）仍然拿到「error 帧 + [DONE]」的
// 旧收尾——返回错误却不写任何字节会让客户端拿到 200 之后干等。
func WithStallRetry() StreamOption {
	return func(o *streamOptions) { o.stallRetry = true }
}

func WithClientGoneFn(fn func() bool) StreamOption {
	return func(o *streamOptions) { o.clientGone = fn }
}

// WithFirstFrameOK 注入「首帧确认可用」回调（恰调用一次；空流/首帧否决不调用）。
func WithFirstFrameOK(fn func()) StreamOption {
	return func(o *streamOptions) { o.firstFrameOK = fn }
}

// WithModelEcho 强制所有出站帧的顶层 model 字段为 name（issue #30：模型映射）。
//
// 客户端经别名（models.aliases）点名时，上游帧里回显的是真实模型名；严格校验
// 「响应 model == 请求 model」的客户端会当场报错。挂上后逐帧覆写，客户端看到的
// 永远是它自己发出去的名字。name 为空 = 不挂（零改动）。
func WithModelEcho(name string) StreamOption {
	return func(o *streamOptions) { o.echoModel = name }
}

// WithMarkupRepair 注册「模型原生工具调用标记」修复器（见 dsml.go）。
//
// 上游在没有声明 tools 的请求里会把工具调用吐成标记文本，Codex 这类只执行结构化
// function_call 的客户端于是把它当普通正文写进会话历史，回合直接结束、工具一次都没跑。
// 挂上修复器后，这类标记在透传前被还原成 delta.tool_calls。
//
// 传 nil、或传入未启用的修复器 → 与不挂时逐字节一致。
func WithMarkupRepair(r *MarkupRepair) StreamOption {
	return func(o *streamOptions) { o.markup = r }
}

// StreamHint 同 Stream，但上游 error 帧透出前把 hintFn(payload) 的返回值写入
// error.gateway_hint。hintFn 为 nil 或返回空串 → 原样透传（零改写）。
// 空流兜底 error 帧（"empty upstream stream"）不带 hint（网关本地故障形态
// 未覆盖，不编造）。
//
// 首帧否决：**首个字节写出前**，若上游第一帧就是 error 帧或整个流零有效帧，
// 不写任何字节直接返回 HeadVetoError —— 调用方换号重试即可，客户端无痕。
func StreamHint(w http.ResponseWriter, r io.Reader, hintFn func(string) string, opts ...StreamOption) error {
	o := streamOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	// br 在下面才初始化，但写帧闭包要用它判断「上游缓冲是否已读空」→ 先声明。
	var br *bufio.Reader
	// flushIfDrained 只在**下一帧不在本地缓冲里**时才 flush。
	//
	// 上游把一条长回答按 token 切成上万帧、成批到达：每帧都 flush 就是每帧一次
	// write 系统调用，线上 profile 里 Flush+syscall 占流式 CPU 的近一半（14470 帧/
	// 请求的实测形态）。本地缓冲里还有完整帧时立刻就会继续写，这次 flush 纯属浪费；
	// 只有缓冲读空（下一次读会阻塞在 socket 上）才必须把已写内容推给客户端。
	// 缓冲里只剩半行（没有换行符）也一样会阻塞，同样要 flush——否则上游若在此停顿，
	// 客户端会一直等一个已经生成好的帧。
	// 帧后的分隔空行不算「下一帧」：每帧写出时缓冲里通常正好剩它（"\n"），下一轮只是吞掉
	// 这个空行，接着就阻塞在 socket 上。把它当成完整一行而跳过 flush，每一帧都要等到下一帧
	// 到达才推给客户端（整条流慢一拍）。所以先跳过开头的空行字节，再看剩下的有没有完整一行。
	// touchDL 节流设置写截止时间：每帧写前重置 30s 期限，但 5s 内连续帧不必每帧
	// 都去改 net/http 的定时器（剩余期限仍 ≥ 5/6 timeout，慢客户端照旧会被掐）。
	// 窗口取 timeout/4 且封顶 5s，测试把 sseWriteTimeout 调小时节奏跟着缩短。
	touchGap := sseWriteTimeout / 4
	if touchGap > 5*time.Second {
		touchGap = 5 * time.Second
	}
	var lastTouch time.Time
	touchDL := func() {
		if sseWriteTimeout <= 0 {
			return
		}
		now := time.Now()
		if !lastTouch.IsZero() && now.Sub(lastTouch) < touchGap {
			return
		}
		lastTouch = now
		TouchWriteDeadline(w)
	}
	flushIfDrained := func() {
		if fl == nil || br == nil {
			return
		}
		if n := br.Buffered(); n > 0 {
			// 统一 Peek + 找换行，不再按「缓冲 ≥8KB 必含完整行」估算：上游把一条长行
			// 分多次写（>8KB 的大 tool_call 参数增量帧）时缓冲里可能只有半行、没有
			// 换行，此时不 flush 会让已写出的上一帧停在本进程/内核缓冲里等上游停顿。
			p, _ := br.Peek(n)
			if bytes.IndexByte(bytes.TrimLeft(p, "\r\n"), '\n') >= 0 {
				return // 本地缓冲里已有完整下一帧，紧接着就会继续写
			}
		}
		// 调用方在写本帧前刚调用过 touchDL，写截止时间仍有效，这里不重复设置。
		fl.Flush()
	}

	// toolCallState 跨帧记录 delta.tool_calls 的身份字段（按 choice + tool index），
	// 供逐 chunk 透传时生成/收敛 id、type 与 name（issue #547）。
	toolCallState := map[streamToolKey]*streamToolState{}

	// contentStarted 是否已向客户端写出过**正文**（content 非空 / tool_calls）。
	// 只给 HeadStallError 用：正文没开始之前重开是安全的，开始之后重开会重复输出。
	contentStarted := false

	// firstID 透传流的消息级 id 基准：缓存首个非空上游 id，后续帧缺失/空串时复用
	// （issue #35：同一条 SSE 消息所有帧共用一个真实 id，后台按 id 归并；此前中间帧
	// 一律补 chatcmpl-wb2api 哨兵，造成同流 id 分裂）。全流无真实 id → 才出现哨兵。
	firstID := ""

	// 标记修复（见 dsml.go）：把上游正文里的原生工具调用标记还原成 delta.tool_calls。
	// 未挂修复器 / 修复器未启用（客户端没声明过 tools）时整条流零改写零分配。
	//   - repair：修复器本身；
	//   - synthIdx：本流已还原的调用数（合成 index 接在上游最大 index 之后）；
	//   - maxToolIdx：上游已用过的最大 tool_call index，避免合成 index 撞车；
	//   - toolFinishSent：是否已发出过 finish_reason: tool_calls（供流尾兜底）；
	//   - finishSeen：本流是否已向客户端写出过任一终态帧（finish_reason 非空）。
	repair := o.markup
	synthIdx := 0
	maxToolIdx := -1
	toolFinishSent := false
	finishSeen := false
	// sawToolCall 本流是否出现过结构化工具调用（上游 delta.tool_calls / function_call
	// 或修复层还原的调用）；与 repair.ResidueOnly() 一起识别残缺孤立闭标签流。
	sawToolCall := false
	// deferredTail 已剥离残片且尚无可见正文/工具调用时暂扣的 stop 收尾帧与纯 usage
	// 尾帧：流尾若仍是残缺流就丢弃并改发 error 帧，否则按原顺序补发。
	var deferredTail []map[string]any
	// errorSent 本流已向客户端写出过 error 帧（上游 error 透传 / 流内失败帧）：error 帧本身
	// 就是终态，流尾不得再补截断终态——客户端按最后一个终态判结果，「截断」会盖掉「失败」。
	errorSent := false

	// writeSSE 原样写出一帧并 flush。
	writeSSE := func(payload string) error {
		touchDL()
		if werr := writeSSEFrame(w, payload); werr != nil {
			return werr
		}
		flushIfDrained()
		return nil
	}

	// writeChunk 把一个 chunk 对象按规范白名单重建后写出并 flush，同时维护三件跨帧
	// 状态：tool_calls name 收敛（每 index 仅首片带 name）、消息 id 续传、以及上游
	// 已用过的最大 tool_call index（供标记修复接续编号）。
	// fallback 是规范化失败时的兜底原文（与修复前「marshal 失败即原样透传」一致）。
	writeChunk := func(obj map[string]any, fallback string) error {
		// 模型名回显覆写（issue #30）：别名请求时把帧的 model 换回客户端原发名，
		// 严格校验「响应 model == 请求 model」的客户端不会当场报错。echoModel 空 =
		// 零改动（未映射请求的常态路径）。
		if o.echoModel != "" {
			obj["model"] = o.echoModel
		}
		// 统一 tool_calls 的 id/type/name（首片补全 ID、后续分片不覆盖，issue #547），再规范化透传。
		normalizeStreamToolCalls(obj, toolCallState)
		// id 续传：首帧非空真实 id 缓存；后续帧缺 id / 空 id 一律用缓存值，
		// 有自己 id 的帧保持原样（不同流分裂的帧允许各自 id）。
		if firstID == "" {
			if v, ok := obj["id"].(string); ok && v != "" {
				firstID = v
			}
		} else if v, ok := obj["id"].(string); !ok || v == "" {
			obj["id"] = firstID
		}
		if chs, ok := obj["choices"].([]any); ok {
			for _, ci := range chs {
				c, _ := ci.(map[string]any)
				if c == nil {
					continue
				}
				// 终态记账：任何带非空 finish_reason 的帧都算「客户端已收到终态」
				// （含 continue 层回放的 length 截断终态——它同样经此处透传）。
				if fr, _ := c["finish_reason"].(string); fr != "" {
					finishSeen = true
				}
				d, _ := c["delta"].(map[string]any)
				if d == nil {
					continue
				}
				tcs, _ := d["tool_calls"].([]any)
				for _, tci := range tcs {
					tc, _ := tci.(map[string]any)
					if tc == nil {
						continue
					}
					if v, ok := tc["index"].(float64); ok && int(v) > maxToolIdx {
						maxToolIdx = int(v)
					}
				}
			}
		}
		raw, err := json.Marshal(normalizeFrame(obj))
		if err != nil {
			return writeSSE(fallback)
		}
		norm := string(raw)
		if !contentStarted && frameHasContent(norm) {
			contentStarted = true
		}
		return writeSSE(norm)
	}

	// repairFrame 在透传前跑标记修复，并把一帧展开成「可能多帧」：正文帧（标记被摘掉
	// 后的可见文本）+ N 个 delta.tool_calls 帧 + 收尾 finish_reason 帧。没有命中标记
	// 时原样返回入参帧（单元素），与修复前逐字节一致。
	repairFrame := func(obj map[string]any) []map[string]any {
		if repair == nil || !repair.Enabled() {
			return []map[string]any{obj}
		}
		chs, ok := obj["choices"].([]any)
		if !ok || len(chs) == 0 {
			// 纯 usage 尾帧：残缺流候选期先暂扣，流尾再决定补发还是丢弃。
			if !sawToolCall && synthIdx == 0 && repair.ResidueOnly() {
				deferredTail = append(deferredTail, obj)
				return nil
			}
			return []map[string]any{obj}
		}
		var calls []MarkupCall
		for _, ci := range chs {
			c, ok := ci.(map[string]any)
			if !ok {
				continue
			}
			d, ok := c["delta"].(map[string]any)
			if !ok {
				continue
			}
			if tcs, _ := d["tool_calls"].([]any); len(tcs) > 0 {
				sawToolCall = true
			}
			if hasFunctionCall(d) {
				sawToolCall = true
			}
			txt, ok := d["content"].(string)
			if !ok || txt == "" {
				continue
			}
			emit, got := repair.Feed(txt)
			calls = append(calls, got...)
			if emit == "" {
				delete(d, "content")
			} else {
				d["content"] = emit
			}
		}
		if len(calls) == 0 {
			// 本帧没命中标记；但本流此前还原过调用 → 把上游的 stop 收尾改写成
			// tool_calls，客户端据此知道「回合以工具调用结束」而不是「模型只说了话」。
			if synthIdx > 0 && rewriteFinishReason(obj, "tool_calls") {
				toolFinishSent = true
			} else if !sawToolCall && synthIdx == 0 && repair.ResidueOnly() {
				// 已剥离整行闭标签残片且尚无可见正文/工具调用：暂扣 stop 收尾帧
				// 与后续纯 usage 尾帧，避免提前把回合按正常完成收尾（下游协议如
				// Anthropic 的 message_stop 一旦发出就改不了）；流尾再定夺。
				if held, hasDelta := holdStopReason(obj); held != nil {
					if !hasDelta {
						if obj["usage"] != nil {
							deferredTail = append(deferredTail, obj)
						}
						deferredTail = append(deferredTail, held)
						return nil
					}
					deferredTail = append(deferredTail, held)
				}
			}
			return []map[string]any{obj}
		}
		sawToolCall = true
		// 命中：finish_reason 必须挪到工具调用帧之后，否则客户端在读到调用之前就
		// 认为回合已经结束。注意「本帧本来没有 finish_reason」时**不得**补一帧收尾
		// ——上游的收尾帧随后就到，补了会变成两个 finish_reason（后续那个由
		// rewriteFinishReason 改写）。
		fr := takeFinishReason(obj)
		out := []map[string]any{obj}
		for _, call := range calls {
			idx := maxToolIdx + 1 + synthIdx
			synthIdx++
			out = append(out, markupCallFrame(obj, idx, call))
		}
		if fr != "" {
			if fr == "stop" {
				fr = "tool_calls"
			}
			out = append(out, finishOnlyFrame(obj, fr))
			toolFinishSent = fr == "tool_calls"
		}
		return out
	}

	// echoModelRaw 预编码一次回显模型名（typed 快路径按 RawMessage 覆写 model）。
	var echoModelRaw json.RawMessage
	if o.echoModel != "" {
		if b, err := json.Marshal(o.echoModel); err == nil {
			echoModelRaw = b
		}
	}
	// writeTypedChunk 是纯文本/推理增量帧的 typed 直通（WB-04）：解码/规范化/序列化
	// 全部在 typed 结构上完成，输出字节与旧 map 路径一致。仅当标记修复真的命中
	// 标记（产出 MarkupCall）时才把该帧转回 map 走既有的多帧展开逻辑。
	writeTypedChunk := func(tf *streamFrameT, fallback string) error {
		var mod map[int]string
		var calls []MarkupCall
		if repair != nil && repair.Enabled() {
			for i, c := range *tf.Choices {
				if c == nil || c.Delta == nil || c.Delta.Content == "" {
					continue
				}
				emit, got := repair.Feed(c.Delta.Content)
				if len(got) > 0 {
					calls = append(calls, got...)
				}
				if emit != c.Delta.Content {
					if mod == nil {
						mod = map[int]string{}
					}
					mod[i] = emit
				}
			}
		}
		if len(calls) > 0 {
			sawToolCall = true
			obj := tf.toMap(mod)
			out := []map[string]any{obj}
			for _, call := range calls {
				idx := maxToolIdx + 1 + synthIdx
				synthIdx++
				out = append(out, markupCallFrame(obj, idx, call))
			}
			for _, ch := range out {
				if werr := writeChunk(ch, fallback); werr != nil {
					return werr
				}
			}
			return nil
		}
		// id 续传（与 writeChunk 同口径）：首帧非空真实 id 缓存；后续帧缺 id / 空 id
		// / 非字符串 id 一律用缓存值。
		idRaw := tf.ID
		idStr := rawJSONString(tf.ID)
		if firstID == "" {
			if idStr != "" {
				firstID = idStr
			}
		} else if idStr == "" {
			idRaw = quoteJSONString(firstID)
		}
		raw, err := tf.marshalNormalized(idRaw, echoModelRaw, mod)
		if err != nil {
			return writeSSE(fallback)
		}
		norm := string(raw)
		if !contentStarted && frameHasContent(norm) {
			contentStarted = true
		}
		return writeSSE(norm)
	}

	// writeRaw 原样写出一帧（绕过 normalizeFrame）并 flush。上游 error 帧（error-passthrough）
	// 与空流错误帧需保留 error 字段，不能被白名单剥掉，故经此写出。
	// gateway_hint：上游 error 帧透出前按 hintFn 附加 error.gateway_hint 字段
	// （error 对象上加一个键，message/code/requestId 等原文不动；hintFn 为
	// nil / 空串 / 非 JSON 帧 → 原样写出，零改写）。
	writeRaw := func(payload string) error {
		if hint := frameGatewayHint(hintFn, payload); hint != "" {
			payload = attachHintToErrorFrame(payload, hint)
		}
		touchDL()
		if werr := writeSSEFrame(w, payload); werr != nil {
			return werr
		}
		flushIfDrained()
		return nil
	}

	// writeFrame 把 payload 按规范白名单重建后以 data: 帧写出并 flush。
	// 仅 JSON 解析成功时计数记为一次有效转发（JSON 解析失败照常降级原样写出，但不计数）。
	// 声明与赋值分开：粘帧拆分需要递归调用本帧处理（见下方 issue #197 分支）。
	var writeFrame func(string) (int, error)
	writeFrame = func(payload string) (int, error) {
		// typed 快路径（WB-04）：纯文本/推理增量帧不建 map，直接 typed 解码+序列化；
		// 其余（error/usage/tool_calls/终态/粘帧/非 JSON）回落下面的既有 map 路径。
		if tf, tok := decodeStreamFrameT(payload); tok && tf.fastEligible() {
			if werr := writeTypedChunk(tf, payload); werr != nil {
				return 0, werr
			}
			return 1, nil
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) != nil {
			// 粘帧（issue #197）：上游偶发把两个 chunk 塞进同一个 data 行，形如
			// `data: {a} {b}`。原样透传会让客户端按 SSE 规范把整行当一个 JSON 解析，
			// 直接失败在「第二个对象」上——报错是
			// `Unexpected non-whitespace character after JSON at position N`
			// 并且整轮对话作废。这里拆成多个对象逐个走常规路径，客户端每秒都在
			// 解析合法帧，不会看到这个形态。
			if parts := SplitConcatenatedJSON(payload); len(parts) > 1 {
				// 帧原文就是模型输出，缺省只打不可逆摘要（见 logredact.go）。
				log.Printf("WARN: [upstream] data 帧内含 %d 个 JSON 对象（上游粘帧）→ 拆成独立帧透传，首个 %s",
					len(parts), textForLog(parts[0], 120))
				n := 0
				for _, part := range parts {
					c, werr := writeFrame(part)
					if werr != nil {
						return n, werr
					}
					n += c
				}
				return n, nil
			}
			// 非 JSON 帧：原样降级写出，不计数（与修复前一致）。留下 WARN 是因为
			// 这是「客户端收到非协议帧」的唯一线索，静默透传时线上完全查不到。
			if looksLikeJSON(payload) {
				// 帧原文可能是模型输出/用户数据：缺省只打不可逆摘要（见 logredact.go）。
				log.Printf("WARN: [upstream] data 帧不是合法 JSON → 原样透传 %s", textForLog(payload, 160))
			}
			return 0, writeSSE(payload)
		}
		// 上游错误帧透传（error-passthrough）：带 error 键的帧**原样写出**，不走
		// normalizeFrame 白名单——白名单会剥掉 error 字段，客户端就看不到上游
		// code/msg/requestId。error.message 即上游原文（如 6004 限流、审核拦截），
		// 计入有效帧（避免误判空流补写 "empty upstream stream"）。
		if _, hasErr := obj["error"]; hasErr {
			errorSent = true
			if werr := writeRaw(payload); werr != nil {
				return 0, werr
			}
			return 1, nil
		}
		// 流内失败帧（HTTP 200 内嵌 {code,msg,displayMsg}，无 choices）：白名单会把
		// code/msg 剥掉，客户端只看到「干净地停止、无任何失败」——如实透出为 error 帧，
		// 并留一行日志（此前这种帧完全无痕，策略拦截被误记成上游断流）。
		if code, msg, ok := StreamErrorFrame(obj); ok {
			// msg 是上游原文（可能回显用户内容）：缺省只打不可逆摘要，业务码照打。
			log.Printf("WARN: [upstream] 流内失败帧（HTTP 200 内嵌）code=%d msg=%s → 如实透出为 error 帧", code, textForLog(msg, 200))
			errorSent = true
			if werr := writeRaw(streamErrorPayload(code, msg, payload)); werr != nil {
				return 0, werr
			}
			return 1, nil
		}
		// 标记修复：命中时一帧展开成多帧（正文帧 + 调用帧 + 收尾帧）；未命中单帧原样。
		for _, ch := range repairFrame(obj) {
			if werr := writeChunk(ch, payload); werr != nil {
				return 0, werr
			}
		}
		return 1, nil
	}

	br = newSSEBufReader(r)
	defer putSSEBufReader(br)
	validFrames := 0
	// headOpen 首帧否决窗口：尚未向客户端写出任何字节。窗口内遇到上游 error 帧
	// （或整个流零有效帧）就返回 HeadVetoError 而不写字节——上层据此换号重试，
	// 客户端看不到这次失败（见 HeadVetoError）。
	headOpen := true
	// pending 否决窗口内攒下的「无可见产出」帧（role-only / usage-only / finish-only）。
	// 这些帧本身合法，但先写出去就把响应头交了，紧随其后的额度错误帧只能透传
	// （SSE 一旦发过字节就改不了状态码）。攒到第一个有正文/推理/工具调用的帧再按
	// 原顺序补发；窗口内真撞到 error 帧就整段丢弃、零字节否决换号。
	var pending []string
	// flushPending 按原顺序补发攒下的帧并把它们计入有效帧。只由本协程调用
	// （首帧心跳的注释也写在本协程，见 headkeepalive.go 的不变量）。
	flushPending := func() error {
		for _, p := range pending {
			n, werr := writeFrame(p)
			validFrames += n
			if werr != nil {
				return werr
			}
		}
		pending = nil
		return nil
	}
	// headSettled 保证 firstFrameOK 只回调一次（首帧确认可用 = 否决窗口关闭）。
	headSettled := false
	settleHead := func() {
		if headSettled || o.firstFrameOK == nil {
			return
		}
		headSettled = true
		o.firstFrameOK()
	}
	// upstreamDone 上游是否显式发过 data: [DONE]。与 finishSeen（本层是否已向客户端
	// 写出过 finish_reason）合起来判「这段流是不是被截断」：两者都没有 = 上游连接在
	// 说一半时断了，既没有正常收尾也没给终态。
	upstreamDone := false
	// 首帧心跳（见 headkeepalive.go）：否决窗口开着时经辅助协程读行、本协程按节拍写注释帧；
	// 窗口一关就直接读。注释帧不关闭否决窗口（它不是上游内容，首帧仍可能是 error 帧要换号）。
	// 注释帧的写失败不在这里返回（此时辅助协程可能正在读）：只停掉心跳，真实帧的写会碰到
	// 同一个错误并正常返回。
	var hb *headHeartbeat
	hbDead := false
	if o.headKeepalive > 0 {
		hb = newHeadHeartbeat(br, o.headKeepalive)
		defer hb.stop()
	}
	heartbeat := func() {
		if hbDead {
			return
		}
		touchDL()
		if _, werr := io.WriteString(w, ": keepalive\n\n"); werr != nil {
			hbDead = true
			return
		}
		// 只能直接 Flush：辅助协程此刻可能正在读 br，flushIfDrained 会去碰 br。
		if fl != nil {
			fl.Flush()
		}
	}
	readLine := func() (string, error) {
		if hb != nil && headOpen {
			return hb.readLine(heartbeat)
		}
		return br.ReadString('\n')
	}
readLoop:
	for {
		line, err := readLine()
		trimmed := strings.TrimRight(line, "\r\n")
		// SSE 规范允许字段名后的冒号省略空格（`data:{...}` / `data:[DONE]`）。旧实现
		// 只认 "data: "（带空格），这两种合法帧被当普通行原样写出、**不计 validFrames**，
		// 流尾因「零有效帧」补一个 empty upstream stream 错误——上游明明正常发了正文。
		// 统一识别 "data:" 前缀，剥掉后**只去掉一个**可选前导空格（不得 TrimSpace：
		// `data:  x` 的 payload 语义是 " x"，多吃掉空格就改了正文）。
		if payload, isData := ParseSSELine(trimmed); isData {
			if strings.HasPrefix(payload, "[DONE]") {
				// 上游显式结束：停止读取，DONE 之后的任何数据（含垃圾帧）一律不再透传。
				// [DONE] 统一在循环结束后写出，保证恰好一个。
				upstreamDone = true
				break readLoop
			}
			if headOpen {
				// 带 error 键的帧即上游 error-passthrough 形态（判据同 writeFrame）：
				// 它不含可用正文，换号重试对客户端无痕。
				// 粘帧（issue #197）：首行是 `{a} {b}` 时整行解析失败，首帧是其中第一个对象。
				// 不拆开探测的话粘在第一个位置的 error 帧会漏过否决，响应头照常提交、
				// 客户端拿到 200 + error 帧（writeFrame 随后才拆）。
				var probe map[string]any
				first := payload
				if json.Unmarshal([]byte(first), &probe) != nil {
					probe = nil
					if parts := SplitConcatenatedJSON(payload); len(parts) > 1 {
						first = parts[0]
						if json.Unmarshal([]byte(first), &probe) != nil {
							probe = nil
						}
					}
				}
				if probe != nil {
					if _, hasErr := probe["error"]; hasErr {
						return &HeadVetoError{Payload: first}
					}
					// 流内失败帧（HTTP 200 内嵌顶层 {code,msg}，无 choices；判据同
					// writeFrame 的 StreamErrorFrame）：首帧即失败同样否决换号——否则
					// 响应头一旦提交，可重试的失败（11140 审核拦截、6021 队列满）就只能
					// 以「200 + error 帧」透给客户端。payload 改写成标准 error 帧后再带出，
					// FrameKind 与末端错误映射的口径和 writeFrame 的透出形态一致。
					if code, msg, ok := StreamErrorFrame(probe); ok {
						return &HeadVetoError{Payload: streamErrorPayload(code, msg, first)}
					}
					// 无可见产出（role-only / usage-only / finish-only）：先攒着不写。
					// 写出去就交了响应头，紧随其后的额度错误帧只能以 200 透传——
					// 上游「先发 role 帧、再发额度错误帧」是实测形态，这条窗口不能只
					// 开到第一个 data 帧。
					if !frameHasClientOutput(probe) {
						pending = append(pending, payload)
						continue readLoop
					}
				}
				// 首个可见产出（或解析不出、只能原样透传的帧）：窗口关闭，先按原顺序
				// 补发攒下的帧，再写当前帧。
				headOpen = false
			}
			// 首帧确认可用（不是 error 帧/失败帧）：否决窗口关闭，成功记账可以落了。
			settleHead()
			if werr := flushPending(); werr != nil {
				return werr
			}
			n, werr := writeFrame(payload)
			validFrames += n
			if werr != nil {
				return werr
			}
		} else if trimmed != "" {
			// 注释/其他行：原样透传，并**补回帧分隔空行**。
			// shortcut: 这一行就提交了响应头，首帧否决窗口随之关闭（首帧即注释的
			// 形态罕见，不为此缓冲整段头部）。
			// 攒下的无产出帧在上游顺序里更早，先补发再写这一行（注释行本身是
			// no-op，但顺序反了会让客户端先看到正文、再看到 role 帧）。
			// 补空行的原因：本函数吞掉上游的分隔空行、自产 "\n\n" 只覆盖 data 帧；
			// 注释行只写单行的话，会与下一个 "data: " 帧粘成 ": heartbeat\ndata: ..."
			// ——Responses/Messages 适配器按 "\n\n" 切帧后整块没有 "data: " 前缀，
			// 直接丢弃。实测 GLM 的工具调用首帧（携带 id+name）正是被这样吞掉的：
			// 调用整个消失、completed 的 output 变 null，客户端对 null .map 崩溃。
			headOpen = false
			settleHead()
			if werr := flushPending(); werr != nil {
				return werr
			}
			touchDL()
			if _, werr := io.WriteString(w, line); werr != nil {
				return werr
			}
			if _, werr := io.WriteString(w, "\n"); werr != nil {
				return werr
			}
			flushIfDrained()
		}
		// 空行（帧分隔）吞掉：本函数自产 "\n\n"
		if err != nil {
			if err == io.EOF {
				break
			}
			// 正文尚未开始就断了/空闲超时：交给调用方决定是否重开一次，
			// 而不是把半截 200 流甩给客户端。客户端自己断开的不算（那是人走了）。
			if o.stallRetry && !contentStarted && !finishSeen && !errorSent &&
				(o.clientGone == nil || !o.clientGone()) {
				return &HeadStallError{Err: err}
			}
			return err
		}
	}
	// 整条流只发过 role/usage/finish 帧、没有任何可见产出：这些帧本身合法，照旧
	// 按原顺序补发（不能把「零正文但协议完整」的流判成失败）；只在这时关掉否决
	// 窗口——一个帧都没攒下时保持窗口开着，尾部照旧走空流否决。
	if len(pending) > 0 {
		headOpen = false
		if werr := flushPending(); werr != nil {
			return werr
		}
	}
	// 标记修复的尾部收尾：流结束时仍未判定的字节一律原文回吐（绝不吞字节，未闭合
	// 的块连起始标记一起交还）；若本流还原过调用、但上游从未给出收尾帧，补一帧
	// finish_reason: tool_calls，保证客户端不会把「工具调用回合」读成「模型只说了话」。
	orphanOnly := false
	if repair != nil && repair.Enabled() {
		tail := repair.Flush()
		orphanOnly = !sawToolCall && synthIdx == 0 && repair.ResidueOnly()
		// 残缺流（只剩空白/残片，无可见正文）不再写正文尾帧，流尾统一改发 error 帧。
		if tail != "" && !orphanOnly {
			tailObj := map[string]any{
				"object": "chat.completion.chunk",
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{"content": tail},
				}},
			}
			if werr := writeChunk(tailObj, ""); werr != nil {
				return werr
			}
			validFrames++
		}
		if !orphanOnly {
			for _, df := range deferredTail {
				if werr := writeChunk(df, ""); werr != nil {
					return werr
				}
			}
		}
		// 只在「本流一个终态都没发过」时兜底：补了就是一条流两个 finish_reason，
		// 而后一个会把前一个洗掉——最典型是 continue 层刚回放的 length 截断终态被
		// 后补的 tool_calls 覆盖，客户端把中断的回合读成正常收尾。
		if synthIdx > 0 && !toolFinishSent && !finishSeen {
			if werr := writeChunk(finishOnlyFrame(map[string]any{}, "tool_calls"), ""); werr != nil {
				return werr
			}
		}
	}
	// 截断兜底：上游既没给 finish_reason，也没发 data: [DONE] 就 EOF —— 这是上游连接
	// 说到一半断了，不是正常收尾。此前这种流只会补一个 [DONE]：chat 客户端看到「内容 +
	// 结束」但 finish_reason 为空，responses 适配器更直接回 response.completed，Agent 侧
	// 表现就是「说到一半停了、也不报错」，只能人工接着催。这里补一条 error 帧
	// （StreamInterruptedPayload）：客户端据此走请求失败的重试/退避，而不是把残句当答案；
	// responses / messages 适配器把它折成各自的失败事件（issue #418）。补 length 会让
	// 客户端误判成「输出额度用尽」直接收尾。
	// 只在本层一个终态都没发过时补（否则两个终态，后一个会洗掉前一个）；
	// 已写出 error 帧同样算终态。
	// 正文前就 EOF（只有 role/usage 这类协议帧）：先给调用方一次重开机会，
	// 不要用「截断终态」把它伪装成一次正常结束——客户端看到 finish_reason=length
	// 却一个字都没有，只能当成模型空回答。
	if o.stallRetry && !contentStarted && !finishSeen && !toolFinishSent && !errorSent && !orphanOnly &&
		(o.clientGone == nil || !o.clientGone()) {
		return &HeadStallError{Err: errEmptyStream}
	}
	if !orphanOnly && !upstreamDone && !finishSeen && !toolFinishSent && !errorSent && validFrames > 0 {
		// 客户端自己断开时上游只是被动跟随断连，这条不是上游故障——记 WARN 会把
		// 真正的中断盖掉（错误汇总按类别聚合，噪音会挤掉信噪比）。归因交给 handler
		// 的 interrupted 观测（499），这里只在客户端还在等时才告警。
		if o.clientGone == nil || !o.clientGone() {
			log.Printf("WARN: [server] stream 上游未给终态就结束（无 finish_reason、无 data: [DONE]，%d 个有效帧）→ 补 error 帧", validFrames)
		}
		if werr := writeRaw(StreamInterruptedPayload); werr != nil {
			return werr
		}
		errorSent = true
	}
	// 空流（0 有效帧）：尚未写出任何字节时先走首帧否决（上层换号比补一帧假成功的
	// error 更有价值）；已经写过注释/心跳行（响应头已提交）则只能照旧兜底——先写一帧
	// error（绕过 normalizeFrame 原样保留 error 字段），再补 [DONE] 保证客户端能正常
	// 收尾，并返回非 nil error 供调用方记录。
	// 网关本地空流兜底帧走 hintFn=nil 的直写路径：该形态未覆盖（不编造 hint），
	// 且 writeRaw 的 hintFn 闭包在空流路径下可能携带上一帧的上下文造成误配。
	if validFrames == 0 && !orphanOnly {
		if headOpen {
			return &HeadVetoError{}
		}
		// 注释/role 帧已写出（响应头提交了），但一个有效帧都没有：同样是「正文
		// 还没开始」，优先给调用方一次重开机会——写兜底 error 帧等于把可恢复的
		// 抖动变成客户端眼里的失败。
		if o.stallRetry && !contentStarted && !finishSeen && !errorSent &&
			(o.clientGone == nil || !o.clientGone()) {
			return &HeadStallError{Err: errEmptyStream}
		}
		_ = writeRaw(emptyStreamErrorFrame)
	}
	if orphanOnly {
		// 残缺孤立闭标签流：流尾改发 upstream_parse error 帧（客户端据此走失败/重试，
		// 而不是把空回复当正常完成），再补 [DONE] 保证能收尾。
		_ = writeRaw(orphanMarkupErrorFrame)
	}
	// 保证恰好写一个 [DONE]（上游漏发时兜底补上）。
	touchDL()
	if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if fl != nil {
		fl.Flush()
	}
	if orphanOnly {
		return errOrphanMarkupStream
	}
	if validFrames == 0 {
		return errEmptyStream
	}
	return nil
}

// frameGatewayHint 取 error 帧的 gateway_hint（hintFn 缺失/异常返回空串 → 不附加）。
func frameGatewayHint(hintFn func(string) string, payload string) string {
	if hintFn == nil {
		return ""
	}
	// panic 隔离：hint 判定是补充功能，任何实现缺陷不得击穿流透传主路径。
	defer func() { _ = recover() }()
	return strings.TrimSpace(hintFn(payload))
}

// attachHintToErrorFrame 在 error 帧的 error 对象上附加 gateway_hint 字段。
// message/code/requestId 等既有键原样保留（只加不改）；非 JSON / 无 error 对象 →
// payload 原样返回（宁可不加 hint 也不破坏原文透传）。
// takeFinishReason 取出并删除所有 choice 的 finish_reason，返回第一个非空值。
// 标记修复把一帧拆成多帧时需要它：finish_reason 必须落在工具调用帧之后，否则
// 客户端在读到调用之前就认为回合结束了。
func takeFinishReason(obj map[string]any) string {
	fr := ""
	chs, _ := obj["choices"].([]any)
	for _, ci := range chs {
		c, _ := ci.(map[string]any)
		if c == nil {
			continue
		}
		if v, ok := c["finish_reason"].(string); ok && v != "" && fr == "" {
			fr = v
		}
		delete(c, "finish_reason")
	}
	return fr
}

// rewriteFinishReason 把 choice 上「已有且为 stop」的 finish_reason 改写成 want。
// 本来就没有 finish_reason 的中间帧一律不动（绝不凭空造收尾），已有其他值
// （length / content_filter 等）时也不动——那些收尾语义更需要被客户端看到。
// 返回是否发生了改写。
func rewriteFinishReason(obj map[string]any, want string) bool {
	changed := false
	chs, _ := obj["choices"].([]any)
	for _, ci := range chs {
		c, _ := ci.(map[string]any)
		if c == nil {
			continue
		}
		if v, ok := c["finish_reason"].(string); ok && v == "stop" {
			c["finish_reason"] = want
			changed = true
		}
	}
	return changed
}

// markupCallFrame 以 src 帧为模板，构造一帧只带单个 delta.tool_calls 的 chunk。
// id 不在这里写：交给 writeChunk 的 id 续传逻辑补齐（src 帧先写出，firstID 已就位）。
func markupCallFrame(src map[string]any, idx int, call MarkupCall) map[string]any {
	frame := map[string]any{
		"object": "chat.completion.chunk",
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{
				"tool_calls": markupToolCalls([]MarkupCall{call}, idx),
			},
		}},
	}
	for _, k := range []string{"created", "model"} {
		if v, ok := src[k]; ok && v != nil {
			frame[k] = v
		}
	}
	return frame
}

// finishOnlyFrame 构造一帧只带 finish_reason 的收尾 chunk（空 delta）。
// hasFunctionCall 报告 delta.function_call 是否存在且非空占位噪声（name/arguments 至少一个非空）。
func hasFunctionCall(d map[string]any) bool {
	fc, exists := d["function_call"]
	if !exists || fc == nil {
		return false
	}
	fcm, ok := fc.(map[string]any)
	if !ok {
		return true
	}
	n, _ := fcm["name"].(string)
	a, _ := fcm["arguments"].(string)
	return n != "" || a != ""
}

// holdStopReason 当 choices 含 finish_reason == "stop" 时将其摘除并返回构造好的收尾帧；
// hasDelta 报告摘除后 choices 内是否仍含非空有效 delta 或其他 finish_reason。
func holdStopReason(obj map[string]any) (held map[string]any, hasDelta bool) {
	hasStop := false
	chs, _ := obj["choices"].([]any)
	for _, ci := range chs {
		c, _ := ci.(map[string]any)
		if c == nil {
			continue
		}
		if v, _ := c["finish_reason"].(string); v == "stop" {
			hasStop = true
			break
		}
	}
	if !hasStop {
		return nil, false
	}
	fr := takeFinishReason(obj)
	held = finishOnlyFrame(obj, fr)
	for _, ci := range chs {
		c, _ := ci.(map[string]any)
		if c == nil {
			continue
		}
		if v, _ := c["finish_reason"].(string); v != "" {
			return held, true
		}
		d, _ := c["delta"].(map[string]any)
		for _, k := range []string{"role", "content", "reasoning_content", "refusal"} {
			if v, _ := d[k].(string); v != "" {
				return held, true
			}
		}
		if tcs, _ := d["tool_calls"].([]any); len(tcs) > 0 {
			return held, true
		}
		if hasFunctionCall(d) {
			return held, true
		}
	}
	return held, false
}

func finishOnlyFrame(src map[string]any, finish string) map[string]any {
	frame := map[string]any{
		"object": "chat.completion.chunk",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{},
			"finish_reason": finish,
		}},
	}
	for _, k := range []string{"created", "model"} {
		if v, ok := src[k]; ok && v != nil {
			frame[k] = v
		}
	}
	return frame
}

func attachHintToErrorFrame(payload, hint string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) != nil {
		return payload
	}
	e, ok := obj["error"].(map[string]any)
	if !ok {
		return payload
	}
	e["gateway_hint"] = hint
	out, err := json.Marshal(obj)
	if err != nil {
		return payload
	}
	return string(out)
}

// EmptyCompletion 聚合体是否为「正常收尾但零可见输出」：无正文、无推理、
// 无工具调用，且 finish_reason=stop。伪流式用它把「空完成」当失败换号；
// finish_reason=length 是另一种截断语义，不算空完成。
func EmptyCompletion(resp map[string]any) bool {
	chs, _ := resp["choices"].([]any)
	if len(chs) == 0 {
		return true
	}
	c, _ := chs[0].(map[string]any)
	msg, _ := c["message"].(map[string]any)
	if msg == nil {
		return true
	}
	if s, _ := msg["content"].(string); strings.TrimSpace(s) != "" {
		return false
	}
	if s, _ := msg["reasoning_content"].(string); strings.TrimSpace(s) != "" {
		return false
	}
	if tcs, _ := msg["tool_calls"].([]any); len(tcs) > 0 {
		return false
	}
	fr, _ := c["finish_reason"].(string)
	return fr == "stop"
}

// SynthesizeStream 把一条聚合后的 chat.completion 展开成 OpenAI 兼容 SSE。
// 只在伪流式「上游已经完整成功」之后调用：帧粒度不重要（客户端按 delta 累加），
// 顺序必须是 role → reasoning_content → content → tool_calls → 终态+usage，
// 保证恰好一个 finish_reason、恰好一个 [DONE]。
func SynthesizeStream(w http.ResponseWriter, resp map[string]any, opts ...StreamOption) error {
	o := streamOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	setSSEHeaders(w.Header())
	fl, _ := w.(http.Flusher)
	write := func(obj map[string]any) error {
		raw, err := json.Marshal(normalizeFrame(obj))
		if err != nil {
			return err
		}
		TouchWriteDeadline(w)
		if _, err := io.WriteString(w, "data: "+string(raw)+"\n\n"); err != nil {
			return err
		}
		if fl != nil {
			TouchWriteDeadline(w)
			fl.Flush()
		}
		return nil
	}
	id, _ := resp["id"].(string)
	model, _ := resp["model"].(string)
	if o.echoModel != "" {
		model = o.echoModel
	}
	created := resp["created"]
	base := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		}
	}
	if err := write(base(map[string]any{"role": "assistant"}, nil)); err != nil {
		return err
	}
	var msg map[string]any
	if chs, ok := resp["choices"].([]any); ok && len(chs) > 0 {
		if c, ok := chs[0].(map[string]any); ok {
			msg, _ = c["message"].(map[string]any)
		}
	}
	if msg == nil {
		msg = map[string]any{}
	}
	if s, _ := msg["reasoning_content"].(string); s != "" {
		if err := write(base(map[string]any{"reasoning_content": s}, nil)); err != nil {
			return err
		}
	}
	if s, _ := msg["content"].(string); s != "" {
		if err := write(base(map[string]any{"content": s}, nil)); err != nil {
			return err
		}
	}
	if tcs, ok := msg["tool_calls"].([]any); ok && len(tcs) > 0 {
		// 聚合体的 tool_calls 已带 index/id/type/function.name/function.arguments，
		// 一次性整条下发；客户端按 index 归并，与真流分片等价。
		if err := write(base(map[string]any{"tool_calls": tcs}, nil)); err != nil {
			return err
		}
	}
	finish := "stop"
	if chs, ok := resp["choices"].([]any); ok && len(chs) > 0 {
		if c, ok := chs[0].(map[string]any); ok {
			if fr, _ := c["finish_reason"].(string); fr != "" {
				finish = fr
			}
		}
	}
	term := base(map[string]any{}, finish)
	if u, ok := resp["usage"].(map[string]any); ok && u != nil {
		term["usage"] = u
	}
	if err := write(term); err != nil {
		return err
	}
	TouchWriteDeadline(w)
	if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	if fl != nil {
		TouchWriteDeadline(w)
		fl.Flush()
	}
	return nil
}
