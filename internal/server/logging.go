// logging.go 请求级表格日志：每个 /v1/chat/completions 请求结束后打印一行到 stdout。
package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/jsonscan"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// maxUserAgentLen 归档与面板展示保留的 UA 字节上限。UA 是客户端完全可控的
// 自由文本（浏览器动辄 150+ 字符，恶意客户端可以塞几 KB），落盘前必须截断，
// 否则一条请求就能把归档行撑大。截断只影响展示，不影响请求处理。
const maxUserAgentLen = 200

// chatSeq 进程级请求序号。
var chatSeq atomic.Int64

// chatLogEnabled 聊天表格日志总开关。生产恒 true；
// 测试包经 TestMain 置 false 关闭 stdout 噪音，需要断言行输出的测试用 withChatLog 临时开启（R5）。
var chatLogEnabled = true

// chatLogOut 聊天表格日志的输出目标。生产默认 os.Stdout；main 在启用管理面板时
// 经 SetChatLogOutput 注入 MultiWriter，把每行镜像进 /panel/api/logs 的环形缓冲，
// stdout 行为不变。需在开始服务前调用一次（无并发竞争窗口）。
var chatLogOut io.Writer = os.Stdout

// SetChatLogOutput 替换聊天表格日志输出目标（仅 main 启动期调用一次）。
func SetChatLogOutput(w io.Writer) { chatLogOut = w }

// chatStat 单个 chat 请求的日志统计；handler 挂 defer，请求出口后落一行。
type chatStat struct {
	start time.Time
	model string
	mode  string // "stream" | "sync"
	uid   string // 完整 uid，展示时只取前 8 位
	nick  string // 账号昵称（随选号同步），流水行经 logfmt.Label 拼成 "昵称(uid8)"
	realm string // 选中账号所在域（cn / global），写入归档事件供面板区分同名模型
	ttfb  time.Duration
	toks  int // <0 表示 usage 缺失 → 显示 "-"
	// think：本次 completion_tokens 里有多少是思考 token（上游把思考算进 completion）。
	// <0 = 上游没给该字段（非推理模型/旧形态），此时行里不显示 think=。
	think  int
	status int
	// healthStatus 上游劣化滑窗用的状态码；0 = 用 status。
	// 仅在「响应头已提交（客户端拿到 200）、但实际是失败」时与 status 不同：
	// 流水/reqlog 按客户端实际拿到的 200 记，滑窗仍按真实失败码记，别把失败洗成成功。
	healthStatus int
	requestID    string
	outcome      string
	// finishReason 上游末帧 finish_reason 原值（流式路径，空 = 未走到末帧）。
	finishReason string
	attempts     int
	credit       float64
	hasCredit    bool
	// promptTokens/completionTokens/totalTokens 供请求指标归档（每次 attempt 覆盖）。
	promptTokens     int64
	completionTokens int64
	totalTokens      int64
	cacheHit         int
	cacheMiss        int
	hasCache         bool
	budget           *dailyBudget
	// caller 具名调用方名字（空 = 全局 key）。扣费同时记进 per-key 额度。
	caller  string
	callers *callerGates

	// 调用来源（客户端 IP / User-Agent）。空 = 未采集（logging.request_client_info
	// 关闭，或非 chat 路径），展示层一律以 "-" 兜底。
	clientIP  string
	userAgent string

	// toolsDeclared / toolCalls 本轮工具面观测量（issue #44）：声明数与实际调用数。
	// 前者 >0 且后者 ==0 即「零工具调用收尾」，归档里可据此算发生率。
	toolsDeclared int
	toolCalls     int

	// session 会话归集键（session.LogKey 的哈希值，不是原始会话 ID）：同一场对话的
	// 多轮请求共用，面板据此把一次任务的几十条请求收成一条时间线。空 = 提取不到。
	session string

	// 上游调用分段耗时（见 upstream.ChatTiming）：prep 本地准备、do 上游往返。
	// 零值 = 未测量（非流式/未走到上游）。
	prep, do time.Duration

	// effort 本次实际生效的思考档位（降级后出站值）。
	// effortReq 客户端原始请求档位（injectThinking 补默认档之前抓的）。
	// 两者分开的原因见 issue #43：只报生效值时，「客户端设了 max、日志显示 high」
	// 无法判断是客户端根本没发出去，还是被网关按模型档位表降级了。
	effort    string
	effortReq string

	// modelEff 模型降级（pool.model_fallback）后**实际使用**的模型（与 effort/effortReq
	// 同一哲学：请求值与实际生效值分开记录，未降级时为空）。
	modelEff string

	logged bool
}

// newChatStat 以请求进入 handler 的时刻为起点构造统计对象；toks 默认 -1（usage 缺失）。
// model 由调用方传入已解析的 peek.Model（空串按 "-" 展示），避免再解析一次 body。
// callers 可为 nil（测试与未启用 callers 的部署），nil 时 per-key 记账整支跳过。
func newChatStat(now time.Time, model string, stream bool, budget *dailyBudget, callers *callerGates) *chatStat {
	mode := "sync"
	if stream {
		mode = "stream"
	}
	if model == "" {
		model = "-"
	}
	return &chatStat{start: now, model: model, mode: mode, toks: -1, think: -1, budget: budget, callers: callers}
}

// done 幂等落一行表格日志。
func (s *chatStat) done() {
	if s.logged {
		return
	}
	s.logged = true
	total := time.Since(s.start)
	logChatRowFull(s.ttfb, total, s.model, s.mode, s.uid, s.nick, s.status, s.toks,
		s.think, s.cacheHit, s.cacheMiss, s.hasCache,
		s.requestID, s.outcome, s.attempts, s.credit, s.hasCredit,
		s.clientIP, s.userAgent, s.prep, s.do, s.effort, s.effortReq, s.modelEff)
	s.budget.add(s.credit, s.hasCredit)
	// per-key 额度：只认具名调用方；caller 为空时是全局 key，没有额度主体。
	s.callers.addCredit(s.caller, s.credit, s.hasCredit)
	s.budget.observeCache(int64(s.cacheHit), int64(s.cacheMiss), s.hasCache)
	// 上游劣化滑窗采样（见 upstreamhealth.go）：收口处唯一能同时拿到 status /
	// outcome / TTFB 的地方。纯观测，不改路径。
	healthStatus := s.status
	if s.healthStatus != 0 {
		healthStatus = s.healthStatus
	}
	chatUpHealth.record(healthStatus, s.outcome, s.ttfb)
	noteProm(s, total)
}

// chatStatsReader 在流式透传时抓取 SSE 末帧的 usage.completion_tokens 精确值，
// 并记录首个 data 帧的 TTFB；原始字节原样返回给下游透传。
// 注意：不做 rune 估算，token 数一律采信上游 usage。
type chatStatsReader struct {
	br                  *bufio.Reader
	start               time.Time
	ttfb                time.Duration
	seen                bool // 已见过首个 data 帧（TTFB 只记一次）
	promptTokens        int
	completionTokens    int
	totalTokens         int
	hasPromptTokens     bool
	hasCompletionTokens bool
	hasTotalTokens      bool
	// credit 上游末帧 usage.credit（本次真实扣费积分），供成本台账（NoteModelCost）。
	hasCredit    bool
	credit       float64
	cacheHit     int
	cacheMiss    int
	hasCache     bool
	hasCacheHit  bool
	hasCacheMiss bool
	// thinkTokens 末帧 usage 里的**思考 token 数**（上游把思考算进 completion_tokens：
	// 实测 completion=100 里 91 是思考）。用于解释「速率看着慢」——Codex 这类高推理档
	// 流量的 completion 里思考占七到八成，正文只占小头。
	thinkTokens int
	hasThink    bool
	errorFrame  bool
	// errorPayload 本流第一个 error 帧的原文（含上游原始 error 对象）。只为
	// 「已产出内容后罚号」留存：流式路径没法换号（字节已发），但账号该冷却的
	// 还得冷却，分类要 payload（流内顶层 {code,msg} 帧的码不在 message 里）。
	errorPayload string
	// 上游 usage.quota（#305）：该 (账号, 模型) 24h 免费窗口的已用百分比与重置时刻。
	// 只在免费/促销档模型上下发，付费档没有该对象。
	quotaModel   string
	quotaPercent int
	quotaReset   time.Time
	hasQuota     bool
	// issue #44 观测：本流是否出现过非空 delta.tool_calls、最后一个非空 finish_reason。
	// 两者组合用于识别「声明了 tools 却拿到 stop + 零 tool_calls」的静默回合。
	sawToolCalls bool
	finishReason string
	// 流尾工具调用完整性观测：按调用累积 name 与 arguments 分片（键规则同
	// stripToolCallNames：index → id → 最近一个调用）。收尾时参数不是完整 JSON
	// 说明上游把调用剪在半截，客户端只能弃跑这一回合（Hermes「只有思考没有正文」
	// 的真因），这条流不能再记 success。
	toolArg   map[string]string
	toolName  map[string]string
	toolSeq   []string
	lastToolK string
	pend      string // 已读未返回的行缓存（直接保存 ReadString 的字符串切片，省一次 []byte 拷贝）
}

// newChatStatsReaderSince 以 since 为 TTFB 计时起点（通常是请求进入 handler 的时刻）。
func newChatStatsReaderSince(r io.Reader, since time.Time) *chatStatsReader {
	return &chatStatsReader{br: bufio.NewReaderSize(r, sseReadBufSize), start: since}
}

// TTFB 返回首个 data 帧到达耗时；无帧时为 0。
func (s *chatStatsReader) TTFB() time.Duration { return s.ttfb }

// Thinking 返回末帧 usage 里的思考 token 数（上游字段 completion_thinking_tokens，
// 兼容 completion_tokens_details.reasoning_tokens）；两个都缺时 ok=false。
func (s *chatStatsReader) Thinking() (int, bool) { return s.thinkTokens, s.hasThink }

// Tokens 返回末帧 usage.completion_tokens 与是否缺失；无 usage 时 ok=false。
func (s *chatStatsReader) Tokens() (int, bool) { return s.completionTokens, s.hasCompletionTokens }

// SawToolCalls 报告本流是否出现过非空 delta.tool_calls（issue #44 观测）。
func (s *chatStatsReader) SawToolCalls() bool { return s.sawToolCalls }

// FinishReason 本流最后一个非空 finish_reason；上游没给过则为空串。
func (s *chatStatsReader) FinishReason() string { return s.finishReason }

// noteToolCallDelta 累积一个 delta.tool_calls 分片的 name 与 arguments。
// 键规则与 stripToolCallNames 一致：有 index 用 index，缺 index 用 id，两者都缺
// 归到最近一个调用（同一调用的延续分片）。
func (s *chatStatsReader) noteToolCallDelta(raw json.RawMessage) {
	var tc struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &tc) != nil {
		return
	}
	key := s.lastToolK
	switch {
	case tc.Index != nil:
		key = "i:" + strconv.Itoa(*tc.Index)
	case tc.ID != "":
		key = "id:" + tc.ID
	case key == "":
		key = "i:0"
	}
	if s.toolArg == nil {
		s.toolArg, s.toolName = map[string]string{}, map[string]string{}
	}
	if _, ok := s.toolArg[key]; !ok {
		s.toolSeq = append(s.toolSeq, key)
	}
	if tc.Function.Name != "" && s.toolName[key] == "" {
		s.toolName[key] = tc.Function.Name
	}
	s.toolArg[key] += tc.Function.Arguments
	s.lastToolK = key
}

// IncompleteToolCalls 返回本流里「缺函数名，或参数不是完整 JSON」的工具调用
// （按首次出现顺序，标签是工具名，缺名时用键）。判据与 continueReader.toolCallsComplete
// 一致：name 非空、arguments 为空或是合法 JSON。
func (s *chatStatsReader) IncompleteToolCalls() []string {
	var out []string
	for _, k := range s.toolSeq {
		a := strings.TrimSpace(s.toolArg[k])
		if s.toolName[k] != "" && (a == "" || json.Valid([]byte(a))) {
			continue
		}
		label := s.toolName[k]
		if label == "" {
			label = k
		}
		out = append(out, label)
	}
	return out
}

// Quota 返回末帧 usage.quota（该账号该模型的 24h 窗口已用百分比与重置时刻）。
//
// percent 的口径是**已用**：新开的窗口实测为 0 而不是 100。reset_at 是字符串形式的
// unix 秒（上游两种写法都见过，数字也接）。
func (s *chatStatsReader) Quota() (model string, percent int, resetAt time.Time, ok bool) {
	return s.quotaModel, s.quotaPercent, s.quotaReset, s.hasQuota
}

// Credit 返回末帧 usage.credit（本次真实扣费积分）与是否缺失。
func (s *chatStatsReader) Credit() (float64, bool) { return s.credit, s.hasCredit }

// TotalTokens 返回末帧 usage.total_tokens 与是否缺失。
func (s *chatStatsReader) TotalTokens() (int, bool) { return s.totalTokens, s.hasTotalTokens }

// Usage 返回流式响应中已收到的 token usage 字段。
func (s *chatStatsReader) Usage() pool.TokenUsageDelta {
	hit, miss, hasCache := s.Cache()
	return pool.TokenUsageDelta{
		HasPromptTokens:     s.hasPromptTokens,
		PromptTokens:        int64(s.promptTokens),
		HasCompletionTokens: s.hasCompletionTokens,
		CompletionTokens:    int64(s.completionTokens),
		HasTotalTokens:      s.hasTotalTokens,
		TotalTokens:         int64(s.totalTokens),
		HasCacheTokens:      hasCache,
		CacheHitTokens:      int64(hit),
		CacheMissTokens:     int64(miss),
		HasCredit:           s.hasCredit,
		Credit:              s.credit,
	}
}

// Cache 返回末帧 usage 的 prompt 缓存命中/未命中 token 与是否缺失。
// miss 缺失时按 prompt-hit 推导（与上游 issue #92 同步口径）；hit 与 miss 均不可得
// 时 ok=false（不参与命中率统计）。
func (s *chatStatsReader) Cache() (hit, miss int, ok bool) {
	if !s.hasCacheHit && !s.hasCacheMiss {
		return 0, 0, false
	}
	hit, miss = s.cacheHit, s.cacheMiss
	if !s.hasCacheMiss {
		if s.hasPromptTokens && s.promptTokens >= s.cacheHit {
			miss = s.promptTokens - s.cacheHit
		} else {
			miss = 0 // 推导不可信（prompt 缺失/矛盾）：留 0，不计假数据
		}
	}
	return hit, miss, true
}

// statsFrameOfInterest 是 chatStatsReader 的单遍预筛（WB-04）：除首帧（拿 TTFB）外，
// 统计层只关心带 "error" / 非 null "usage" / 非空 "finish_reason" / 非空 "tool_calls"
// 的帧；99% 的纯 content/reasoning 增量帧直接跳过，不做 json.Unmarshal（每帧省
// ~0.8µs 与 typed 解码分配）。只做存在性预筛：大小写折叠按 encoding/json 的键匹配
// 口径，误命中只是多解析一次，不会漏判。
func statsFrameOfInterest(payload string) bool {
	b := []byte(payload)
	for i := 0; i < len(b); i++ {
		if b[i] != '"' || i+1 >= len(b) {
			continue
		}
		c := b[i+1]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		var key string
		switch c {
		case 'e':
			key = "error"
		case 'u':
			key = "usage"
		case 'f':
			key = "finish_reason"
		case 't':
			key = "tool_calls"
		default:
			continue
		}
		end := i + 1 + len(key)
		if end >= len(b) || b[end] != '"' {
			continue
		}
		match := true
		for j := 0; j < len(key); j++ {
			ch := b[i+1+j]
			if 'A' <= ch && ch <= 'Z' {
				ch += 'a' - 'A'
			}
			if ch != key[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if c == 'e' {
			return true // error 帧：含 null 也按旧口径标记 sawError
		}
		j := end + 1
		for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\n' || b[j] == '\r') {
			j++
		}
		if j >= len(b) || b[j] != ':' {
			continue
		}
		j++
		for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\n' || b[j] == '\r') {
			j++
		}
		if j >= len(b) {
			continue
		}
		switch c {
		case 'u':
			if b[j] != 'n' { // "usage":null 不算关注帧
				return true
			}
		case 'f':
			if b[j] == '"' && j+1 < len(b) && b[j+1] != '"' {
				return true // 非空字符串 finish_reason
			}
		case 't':
			if b[j] == '[' {
				k := j + 1
				for k < len(b) && (b[k] == ' ' || b[k] == '\t' || b[k] == '\n' || b[k] == '\r') {
					k++
				}
				if k < len(b) && b[k] != ']' {
					return true // 非空数组 tool_calls
				}
			}
		}
	}
	return false
}

// parseSSELine 解析一行 "data: {...}"：首帧记 TTFB，含 usage 时采信精确 completion_tokens。
func (s *chatStatsReader) parseSSELine(line string) {
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "data: ") {
		return
	}
	payload := strings.TrimPrefix(line, "data: ")
	if payload == "[DONE]" {
		return
	}
	if !s.seen {
		s.seen = true
		s.ttfb = time.Since(s.start)
	} else if !statsFrameOfInterest(payload) {
		return
	}
	var chunk struct {
		Error json.RawMessage `json:"error"`
		// issue #44：只取 delta.tool_calls 与 finish_reason 两个字段。encoding/json
		// 会跳过未声明的键（含 content），不为正文分配内存。
		Choices []struct {
			Delta struct {
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     *int `json:"prompt_tokens"`
			CompletionTokens *int `json:"completion_tokens"`
			// 思考 token：上游两个字段都出现过（顶层 completion_thinking_tokens 与
			// 嵌套 completion_tokens_details.reasoning_tokens），取到哪个用哪个。
			CompletionThinkingTokens *int `json:"completion_thinking_tokens"`
			CompletionTokensDetails  *struct {
				ReasoningTokens *int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
			TotalTokens           json.RawMessage `json:"total_tokens"`
			Credit                json.RawMessage `json:"credit"`
			PromptCacheHitTokens  *int            `json:"prompt_cache_hit_tokens"`
			PromptCacheMissTokens *int            `json:"prompt_cache_miss_tokens"`
			Quota                 *struct {
				Model   string          `json:"model"`
				Percent int             `json:"percent"`
				ResetAt json.RawMessage `json:"reset_at"`
			} `json:"quota"`
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(payload), &chunk) != nil {
		return
	}
	if len(chunk.Error) > 0 {
		s.errorFrame = true
		if s.errorPayload == "" {
			s.errorPayload = payload
		}
	}
	for _, c := range chunk.Choices {
		// 上游每帧都带 "tool_calls":[]（空数组），所以判据是长度而不是字段存在。
		if len(c.Delta.ToolCalls) > 0 {
			s.sawToolCalls = true
			for _, raw := range c.Delta.ToolCalls {
				s.noteToolCallDelta(raw)
			}
		}
		if c.FinishReason != "" {
			s.finishReason = c.FinishReason
		}
	}
	if chunk.Usage == nil {
		return
	}
	if chunk.Usage.PromptTokens != nil {
		s.hasPromptTokens = true
		s.promptTokens = *chunk.Usage.PromptTokens
	}
	if chunk.Usage.CompletionTokens != nil {
		s.hasCompletionTokens = true
		s.completionTokens = *chunk.Usage.CompletionTokens
	}
	// 思考 token（两个字段都在就取顶层，上游顶层口径更直接）。
	if v := chunk.Usage.CompletionThinkingTokens; v != nil {
		s.hasThink = true
		s.thinkTokens = *v
	} else if d := chunk.Usage.CompletionTokensDetails; d != nil && d.ReasoningTokens != nil {
		s.hasThink = true
		s.thinkTokens = *d.ReasoningTokens
	}
	// total_tokens / credit 走「先判合法性再采信」：上游偶发小数字段或负值
	// （旧版直接断言 *int / *float64 会静默截断/采信脏值）。非法值置为「未知」
	// 并覆盖先前帧——迟到的坏帧不得把早帧的费用当成本响应的账（上游 PR #104）。
	if len(chunk.Usage.TotalTokens) > 0 {
		var total float64
		if json.Unmarshal(chunk.Usage.TotalTokens, &total) == nil {
			parsedTotal, valid := parseUsageTotalTokens(total)
			if !valid {
				s.hasTotalTokens = false
				s.totalTokens = 0
			} else {
				s.hasTotalTokens = true
				s.totalTokens = parsedTotal
			}
		} else {
			s.hasTotalTokens = false
			s.totalTokens = 0
		}
	}
	if len(chunk.Usage.Credit) > 0 {
		var credit float64
		if json.Unmarshal(chunk.Usage.Credit, &credit) == nil && validUsageCredit(credit, true) {
			s.hasCredit = true
			s.credit = credit
		} else {
			// 非法 credit 覆盖先前值：不得把早帧的费用归档成本响应的账。
			s.hasCredit = false
			s.credit = 0
		}
	}
	if chunk.Usage.PromptCacheHitTokens != nil {
		s.hasCache = true
		s.hasCacheHit = true
		s.cacheHit = *chunk.Usage.PromptCacheHitTokens
	}
	if chunk.Usage.PromptCacheMissTokens != nil {
		s.hasCache = true
		s.hasCacheMiss = true
		s.cacheMiss = *chunk.Usage.PromptCacheMissTokens
	}
	// usage.quota 只在免费/促销档模型上下发（#305）；reset_at 见过字符串与数字两种。
	if q := chunk.Usage.Quota; q != nil && q.Percent >= 0 {
		if resetAt, ok := unixSeconds(q.ResetAt); ok {
			s.hasQuota = true
			s.quotaModel = q.Model
			s.quotaPercent = q.Percent
			s.quotaReset = resetAt
		}
	}
}

// unixSeconds 解析上游的秒级时间戳（字符串或数字），失败返回零值。
func unixSeconds(raw json.RawMessage) (time.Time, bool) {
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		var str string
		if json.Unmarshal(raw, &str) != nil {
			return time.Time{}, false
		}
		v, err2 := strconv.ParseInt(strings.TrimSpace(str), 10, 64)
		if err2 != nil {
			return time.Time{}, false
		}
		n = v
	}
	if n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

// SawErrorFrame 报告流中是否透传过 SSE error 帧。
func (s *chatStatsReader) SawErrorFrame() bool { return s.errorFrame }

// ErrorFramePayload 本流第一个 error 帧的原文（无 error 帧时为空串）。
func (s *chatStatsReader) ErrorFramePayload() string { return s.errorPayload }

// Read 返回原始数据，同时解析统计 TTFB/token。
func (s *chatStatsReader) Read(p []byte) (int, error) {
	if s.pend != "" {
		n := copy(p, s.pend)
		s.pend = s.pend[n:]
		return n, nil
	}
	line, err := s.br.ReadString('\n')
	if line != "" {
		s.parseSSELine(line)
		n := copy(p, line)
		if n < len(line) {
			s.pend = line[n:]
		}
		return n, nil
	}
	return 0, err
}

// usageDeltaFromResponse 从非流式聚合响应中提取明确存在的 token 字段。
func usageDeltaFromResponse(resp map[string]any) pool.TokenUsageDelta {
	delta := pool.TokenUsageDelta{}
	u, ok := resp["usage"].(map[string]any)
	if !ok {
		return delta
	}
	read := func(key string) (int64, bool) {
		v, ok := u[key]
		if !ok {
			return 0, false
		}
		switch n := v.(type) {
		case float64:
			return int64(n), true
		case float32:
			return int64(n), true
		case int:
			return int64(n), true
		case int64:
			return n, true
		case json.Number:
			i, err := n.Int64()
			return i, err == nil
		default:
			return 0, false
		}
	}
	if n, ok := read("prompt_tokens"); ok {
		delta.HasPromptTokens, delta.PromptTokens = true, n
	}
	if n, ok := read("completion_tokens"); ok {
		delta.HasCompletionTokens, delta.CompletionTokens = true, n
	}
	if n, ok := read("total_tokens"); ok {
		delta.HasTotalTokens, delta.TotalTokens = true, n
	}
	if n, ok := read("prompt_cache_hit_tokens"); ok {
		delta.HasCacheTokens, delta.CacheHitTokens = true, n
	}
	missSet := false
	if n, ok := read("prompt_cache_miss_tokens"); ok {
		delta.HasCacheTokens, delta.CacheMissTokens = true, n
		missSet = true
	}
	// miss 缺失时按 prompt-hit 推导（issue #92 同步口径）；推导不可信则留 0。
	if !missSet && delta.HasCacheTokens && delta.CacheHitTokens > 0 {
		if p, okP := read("prompt_tokens"); okP && p >= delta.CacheHitTokens {
			delta.CacheMissTokens = p - delta.CacheHitTokens
		}
	}
	// 扣费积分（用量视图与成本台账同源）。这里不要求 total_tokens>0——
	// 历史口径要的是"这一笔花了多少"，拿不到 token 数不该把积分一起丢掉。
	if c, ok := u["credit"].(float64); ok {
		delta.HasCredit, delta.Credit = true, c
	}
	return delta
}

// completionTokens 从 Aggregate 返回的响应中提取 usage.completion_tokens；缺失返回 -1。
// toolCallCount 非流式聚合响应里的工具调用个数（issue #44 观测用）。
// 只计数，不解析名字与参数。
func toolCallCount(resp map[string]any) int {
	choices, _ := resp["choices"].([]any)
	if len(choices) == 0 {
		return 0
	}
	ch, _ := choices[0].(map[string]any)
	msg, _ := ch["message"].(map[string]any)
	// upstream.Aggregate 组包用 []map[string]any，直解上游 JSON 是 []any —— 两种都得认，
	// 否则非流式这一半永远是 0（issue #44 的比率就会被算高一倍）。
	if tcs, ok := msg["tool_calls"].([]map[string]any); ok {
		return len(tcs)
	}
	tcs, _ := msg["tool_calls"].([]any)
	return len(tcs)
}

func completionTokens(resp map[string]any) int {
	u, ok := resp["usage"].(map[string]any)
	if !ok {
		return -1
	}
	v, ok := u["completion_tokens"].(float64)
	if !ok {
		return -1
	}
	return int(v)
}

// uidPrefix 只显示 uid 前 8 位；空 uid 显示 "-"。
//
// 实现委托 logfmt.UID8，避免 "截 8 位" 的规则在 server 与 logfmt 两处各写一份而走样。
func uidPrefix(uid string) string {
	return logfmt.UID8(uid)
}

type requestTraceKey struct{}

// requestTrace 在一次 chat 请求内共享标识与最终统计，ServeHTTP 出口统一记账。
type requestTrace struct {
	id    string
	start time.Time
	stat  *chatStat
	// path 本次请求的真实入站路径（isChatEntry 四条之一），归档事件按它记录——
	// 来源采集与归档已覆盖 /v1/responses、/v1/messages，不能再写死 chat 路径。
	path string
	// 调用来源，进入 handler 时一次性采集（见 ServeHTTP / captureClientInfo）。
	clientIP  string
	userAgent string
	// context 本轮会话上下文（见 archiveContext），由 logging.request_archive_context
	// 决定是否填充；关掉时保持 nil，事件里不出现该字段。
	context json.RawMessage
}

// captureClientInfo 采集调用来源（客户端 IP + 截断后的 UA）。开关关闭时保持空串：
// 来源信息比 token 计数敏感，是否落盘由 logging.request_client_info 决定。
func (t *requestTrace) captureClientInfo(r *http.Request) {
	if t == nil || r == nil {
		return
	}
	t.clientIP = clientIPForLog(r)
	t.userAgent = logfmt.Truncate(r.UserAgent(), maxUserAgentLen)
}

// contextMaxBytes 单个事件的上下文上限。内存只留 100 条事件，16KB × 100 = 1.6MB
// 封顶；归档里也是同一份（超长上下文按「丢最旧的轮次」收敛，不截成半个 JSON）。
const contextMaxBytes = 16 << 10

// archiveContext 从入站请求体里抽出会话上下文（system + messages，或出图/embedding
// 的 prompt），供面板「请求事件日志」展开查看。开关关闭时调用方不调用本函数。
//
// 只取这三段：tools / 采样参数 / 传输字段与「上下文」无关，体积还可能吃掉整个预算。
// 超限时丢最旧的消息，仍超就把最后一条的 content 截断——保持输出始终是合法 JSON，
// 面板按结构渲染而不是按截断的文本渲染。
//
// 实现是单次尾部预算：messages 按 json.RawMessage 保留原始片段，先各自压缩取长度、
// 再从尾部累加选出能放进 contextMaxBytes 的最短后缀，最后只拼一次输出；不再每丢
// 一条就整树 Marshal 一次（旧实现 300KB/40 条实测 34ms / 38MB，O(n²)）。
func archiveContext(body []byte) json.RawMessage {
	var in struct {
		System   json.RawMessage   `json:"system"`
		Messages []json.RawMessage `json:"messages"`
		Prompt   json.RawMessage   `json:"prompt"`
	}
	if json.Unmarshal(body, &in) != nil {
		return nil
	}
	// null 与缺失同义（旧实现 unmarshal 进 any 后 nil 判定）；其它值（含数字/对象）原样保留。
	present := func(raw json.RawMessage) bool {
		return len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
	}
	// 每个片段压缩成 encoding/json 规范形式（去空白 + 转义，语义与旧 map Marshal 输出一致）。
	compact := func(raw json.RawMessage) ([]byte, bool) {
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, false
		}
		return b, true
	}
	var sys, prm []byte
	if present(in.System) {
		var ok bool
		if sys, ok = compact(in.System); !ok {
			return nil
		}
	}
	if present(in.Prompt) {
		var ok bool
		if prm, ok = compact(in.Prompt); !ok {
			return nil
		}
	}
	msgs := make([][]byte, len(in.Messages))
	suffix := make([]int, len(in.Messages)+1)
	for i, raw := range in.Messages {
		b, ok := compact(raw)
		if !ok {
			return nil
		}
		msgs[i] = b
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		suffix[i] = suffix[i+1] + len(msgs[i])
	}

	const (
		sysKey  = `"system":`
		prmKey  = `"prompt":`
		msgsKey = `"messages":`
	)
	// assemble 拼出最终 JSON（只分配一次），字段顺序与 encoding/json 的 map 排序一致
	// （messages / prompt / system）。
	assemble := func(kept [][]byte, sys, prm []byte) json.RawMessage {
		size := 2 // {}
		fields := 0
		if len(kept) > 0 {
			fields++
			size += len(msgsKey) + 2
			for i, m := range kept {
				if i > 0 {
					size++
				}
				size += len(m)
			}
		}
		if len(prm) > 0 {
			fields++
			size += len(prmKey) + len(prm)
		}
		if len(sys) > 0 {
			fields++
			size += len(sysKey) + len(sys)
		}
		if fields > 1 {
			size += fields - 1
		}
		b := make([]byte, 0, size)
		b = append(b, '{')
		first := true
		addKey := func(key string) {
			if !first {
				b = append(b, ',')
			}
			first = false
			b = append(b, key...)
		}
		if len(kept) > 0 {
			addKey(msgsKey)
			b = append(b, '[')
			for i, m := range kept {
				if i > 0 {
					b = append(b, ',')
				}
				b = append(b, m...)
			}
			b = append(b, ']')
		}
		if len(prm) > 0 {
			addKey(prmKey)
			b = append(b, prm...)
		}
		if len(sys) > 0 {
			addKey(sysKey)
			b = append(b, sys...)
		}
		b = append(b, '}')
		return b
	}
	// truncateText 只截断字符串形态的字段（非字符串原样保留）。
	truncateText := func(raw json.RawMessage) ([]byte, bool) {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil, false
		}
		b, err := json.Marshal(logfmt.Truncate(s, contextMaxBytes/2) + "…（超长已截断）")
		if err != nil {
			return nil, false
		}
		return b, true
	}
	// totalWith 计算固定字段 + 保留 n 条消息（字节和 msgSum）时的总长度。
	base, otherFields := 2, 0
	if len(sys) > 0 {
		otherFields++
		base += len(sysKey) + len(sys)
	}
	if len(prm) > 0 {
		otherFields++
		base += len(prmKey) + len(prm)
	}
	totalWith := func(msgSum, n int) int {
		total, fields := base, otherFields
		if n > 0 {
			fields++
			total += len(msgsKey) + 2 + msgSum + (n - 1)
		}
		if fields > 1 {
			total += fields - 1
		}
		return total
	}
	noMsgs := len(msgs) == 0
	if noMsgs && otherFields == 0 {
		return nil
	}
	if noMsgs && totalWith(0, 0) <= contextMaxBytes {
		return assemble(nil, sys, prm)
	}
	if !noMsgs {
		// 从全部消息开始（丢最旧），选能放进预算的最长后缀。
		for start := 0; start < len(msgs); start++ {
			if totalWith(suffix[start], len(msgs)-start) <= contextMaxBytes {
				return assemble(msgs[start:], sys, prm)
			}
		}
		// 单条就超预算（贴了一大段代码）：把 content 截成串。非字符串（多模态块数组）
		// 不再拆——整条保留，超出的由上游 context 上限决定，不在这里改结构。
		last := len(msgs) - 1
		var msg map[string]any
		if json.Unmarshal(in.Messages[last], &msg) == nil {
			if s, ok := msg["content"].(string); ok {
				msg["content"] = logfmt.Truncate(s, contextMaxBytes/2) + "…（超长已截断）"
				if nb, err := json.Marshal(msg); err == nil {
					return assemble([][]byte{nb}, sys, prm)
				}
			}
		}
		// 形态不可截断：保留最后一条，并像旧实现一样兜底压缩超长 system / prompt。
		if b, ok := truncateText(in.System); ok {
			sys = b
		}
		if b, ok := truncateText(in.Prompt); ok {
			prm = b
		}
		return assemble(msgs[last:], sys, prm)
	}
	// 没有 messages、只有超长 system / prompt（大段 system 提示词）：兜底压缩，
	// 否则单个事件能撑到几 MB 进归档。
	if b, ok := truncateText(in.System); ok {
		sys = b
	}
	if b, ok := truncateText(in.Prompt); ok {
		prm = b
	}
	return assemble(nil, sys, prm)
}

// requestClientIP 提取入站请求的客户端 IP，供日志展示与入站黑名单判定共用。
//
// 代理头只在**直连对端是回环/私网**时才采信：常规部署的反代与网关同机（Caddy
// 127.0.0.1）或同私网（Docker 桥接），此时 TCP 对端恒为反代、X-Forwarded-For 才是
// 真实客户端。反过来，端口若被直连暴露，XFF 完全由对端自己填——无条件采信等于让
// 黑名单可以被一行 header 绕过，也能让攻击者把任意 IP 塞进判定里栽赃。
// shortcut: 公网另一端的反代（跨机 nginx/CDN 直连网关端口）会只看到反代地址，
// 那种部署要把网关端口收回内网。
func requestClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		// 不带端口的 RemoteAddr（httptest 常见）原样当作 IP。
		host = strings.TrimSpace(r.RemoteAddr)
	}
	if ip, perr := netip.ParseAddr(host); perr == nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if fwd := upstream.ExtractClientIP(r); fwd != "" {
			return fwd
		}
	}
	return host
}

// clientIPForLog 提取用于日志展示的客户端 IP。
//
// 与 upstream.ExtractClientIP 的差别：后者只认代理头（X-Forwarded-For 首段 →
// X-Real-IP），因为它的用途是把客户端 IP **透传给上游**，回落到网关自身地址会
// 污染上游风控判据；日志场景相反——直连（无反代）时 RemoteAddr 就是唯一线索，
// 必须回落，否则面板里所有来源都显示 "-"。
func clientIPForLog(r *http.Request) string {
	return requestClientIP(r)
}

// dashIfEmpty 空串统一显示 "-"（来源字段未采集时不留空白列）。
func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func requestTraceFrom(r *http.Request) *requestTrace {
	if r == nil {
		return nil
	}
	tr, _ := r.Context().Value(requestTraceKey{}).(*requestTrace)
	return tr
}

func (t *requestTrace) event(status int) reqlog.Event {
	e := reqlog.Event{
		Time:      t.start,
		RequestID: t.id,
		Path:      t.path,
		Status:    status,
	}
	duration := time.Since(t.start)
	e.DurationMs = duration.Milliseconds()
	if e.DurationMs < 1 {
		e.DurationMs = 1
	}
	if t.stat != nil {
		s := t.stat
		// SSE 在选号/等首帧期间可能已提交 200 保活，之后失败改不了外层状态码；
		// 归档记录逻辑结果（请求统计里的状态），否则面板只按 status 会把失败当成功。
		if s.status != 0 {
			e.Status = s.status
		}
		e.Account = logfmt.Label(s.uid, s.nick)
		e.Model = s.model
		e.ModelEff = s.modelEff
		e.Realm = s.realm
		e.Outcome = s.outcome
		e.FinishReason = s.finishReason
		e.TTFBMs = s.ttfb.Milliseconds()
		e.Attempts = s.attempts
		e.PromptTokens = s.promptTokens
		e.CompletionTokens = s.completionTokens
		e.TotalTokens = s.totalTokens
		e.Credit = s.credit
		e.HasCredit = s.hasCredit
		// 缓存命中/未命中（issue #92 同步）：hasCache 未置位时为零值，omitempty 省略。
		e.CacheHitTokens = int64(s.cacheHit)
		e.CacheMissTokens = int64(s.cacheMiss)
		e.Mode = s.mode
		e.ReasoningEffort = s.effort
		e.ReasoningEffortRequested = s.effortReq
		if s.think >= 0 {
			e.ReasoningTokens = int64(s.think)
		}
		e.ToolsDeclared = s.toolsDeclared
		e.ToolCalls = s.toolCalls
		e.Session = s.session
	}
	e.ClientIP = t.clientIP
	e.UserAgent = t.userAgent
	e.Context = t.context
	e.ExecutorType = deriveExecutorType(t.userAgent)
	if e.Outcome == "" {
		if e.Status >= 200 && e.Status < 300 {
			e.Outcome = reqlog.OutcomeSuccess
		} else {
			e.Outcome = reqlog.OutcomeHTTPError
		}
	}
	e.OK = e.Status >= 200 && e.Status < 300 && e.Outcome == reqlog.OutcomeSuccess
	return e
}

// responseObserver 捕获 handler 实际写出的 HTTP 状态，同时保留 Flusher/Unwrap，
// 避免破坏 SSE 逐帧刷新。
type responseObserver struct {
	http.ResponseWriter
	status int
}

func (o *responseObserver) WriteHeader(code int) {
	if o.status == 0 {
		o.status = code
	}
	o.ResponseWriter.WriteHeader(code)
}

func (o *responseObserver) Write(p []byte) (int, error) {
	if o.status == 0 {
		o.status = http.StatusOK
	}
	return o.ResponseWriter.Write(p)
}

func (o *responseObserver) Flush() {
	if f, ok := o.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (o *responseObserver) Unwrap() http.ResponseWriter { return o.ResponseWriter }

// 请求流水行的固定列宽（显示列宽，非字节）。取固定宽度而不是让内容自然长度撑开，
// 是为了让 stdout 里成百上千行能竖着扫——否则模型名长短不一、中文昵称按字节补空格
// 错位，根本没法用肉眼对齐着一列列看（这正是上一版 11 字节硬截断要解决的问题）。
const (
	// chatModelWidth 覆盖 realm 前缀 + 最长模型名："global:" (7) + "deepseek-v4.1-flash" (19) = 26。
	// 旧的 11 字节截断会把 "cn:deepseek-v4-flash" 切成 "cn:deepseek"，让人误以为是另一个模型。
	chatModelWidth = 26
	// chatAcctWidth 容纳 "昵称(uid8)"：中文昵称按 2 列/字算，5 字中文 + "(xxxxxxxx)" = 20 列。
	chatAcctWidth  = 22
	chatTTFBWidth  = 8
	chatTokWidth   = 6
	chatRateWidth  = 11 // 形如 "183.6tok/s"
	chatCacheWidth = 6  // 形如 "97%" / "-"
)

// logChatRow 打印一行请求级表格日志（输出 chatLogOut，无 log 时间戳前缀）。
//
// 参数：
//   - model：模型名（含 realm 前缀），超 chatModelWidth 截断（模型名是 ASCII，字节截即列宽）；
//   - uid/nick：完整 uid 与账号昵称，经 logfmt.Label 拼成 "昵称(uid8)" 展示——只有
//     uid8 时人眼无法判断是哪个号，要辨认必须再查 auths/，排障多一跳；
//   - toks<0 表示 usage 缺失，显示 "-"。
//
// logChatRow 旧形态（带缓存命中率、无请求 ID）；新代码请用 logChatRowFull。
func logChatRow(ttfb, total time.Duration, model, mode, uid, nick string, status int, toks int, cacheHit, cacheMiss int, hasCache bool) {
	logChatRowFull(ttfb, total, model, mode, uid, nick, status, toks, -1, cacheHit, cacheMiss, hasCache, "", "", 0, 0, false, "", "", 0, 0, "", "", "")
}

// logChatRowEx 带请求 ID、结果、重试、积分与调用来源字段的扩展形态；缓存列不传
// （显示 "-"）；来源两参均为空时不追加来源段。
func logChatRowEx(ttfb, total time.Duration, model, mode, uid, nick string, status int, toks int,
	requestID, outcome string, attempts int, credit float64, hasCredit bool,
	clientIP, userAgent string) {
	logChatRowFull(ttfb, total, model, mode, uid, nick, status, toks, -1, 0, 0, false,
		requestID, outcome, attempts, credit, hasCredit, clientIP, userAgent, 0, 0, "", "", "")
}

// logChatRowFull 是本文件唯一的行输出点：宽表字段 + 缓存列 + 可选请求 ID/结果/重试/积分尾段 + 调用来源段。
//
// effort 为生效档位、effortReq 为客户端原始档位（见 chatStat 字段注释）：
// 两者相同只报 effort=；不同报 effort=max->high（客户端要什么、实际发出去什么
// 一眼可见）；客户端关思考（off/none/disabled）时生效值被清空，报客户端原值
// effort=off；连档位都没带时报 effort=-。
func logChatRowFull(ttfb, total time.Duration, model, mode, uid, nick string, status int, toks int,
	think int, cacheHit, cacheMiss int, hasCache bool,
	requestID, outcome string, attempts int, credit float64, hasCredit bool,
	clientIP, userAgent string, prep, do time.Duration, effort, effortReq, modelEff string) {
	if !chatLogEnabled {
		return
	}
	seq := chatSeq.Add(1)
	// 降级（model_eff 非空且与请求模型不同）时显示成 requested->effective——与 effort
	// 的双值口径一致：一个字段两处取值对不上时，才需要把两端都摊开给人看。未降级保持
	// 旧宽度。带箭头时允许超宽（同账号列：宁可该行变宽，不丢可辨性）。
	if modelEff != "" && modelEff != model {
		model = model + "->" + modelEff // 带箭头时允许超宽，不再截断补齐
	} else {
		model = logfmt.Pad(logfmt.Truncate(model, chatModelWidth), chatModelWidth)
	}
	// 账号标签只补不截：超宽时宁可让该行变宽，也不丢昵称信息（昵称是排查的主线索）。
	acct := logfmt.Pad(logfmt.Label(uid, nick), chatAcctWidth)
	tokField := "-"
	tokpsField := "-"
	if toks >= 0 {
		tokField = fmt.Sprintf("%d", toks)
		// 思考 token 单列：上游把思考算进 completion_tokens（实测 521 里 431 是思考），
		// 不分开看就分不清「模型慢」和「模型在想」——Codex 这类高推理档流量尤其明显。
		if think >= 0 {
			tokField += fmt.Sprintf(" think=%d", think)
		}
		// 速率与用量账本走同一个函数（扣掉 TTFB）。此前这里自己除 total，漏扣首
		// token 等待，于是控制台流水行的 tok/s 与面板数字对不上（吸收上游 8b18ab8）
		// ——本函数本来就收到了 ttfb，只是没拿它算速率。
		// 无 TTFB 观测（非流式）时不报速率：分母含预填，读数不可比，留 "-"。
		if tps, ok := tokensPerSecond(int64(toks), total, ttfb); ok {
			tokpsField = fmt.Sprintf("%.1ftok/s", tps)
		}
	}
	ttfbMS := "-"
	if ttfb > 0 {
		ttfbMS = fmt.Sprintf("%dms", ttfb.Milliseconds())
	}
	// 缓存命中率=hit/(hit+miss)。上游没给缓存字段时显示 "-"（不伪造 0%）。
	cacheField := "-"
	if hasCache && cacheHit+cacheMiss > 0 {
		cacheField = fmt.Sprintf("%d%%", cacheHit*100/(cacheHit+cacheMiss))
	}
	// 分段耗时尾段（见 upstream.ChatTiming）：把 TTFB 拆成「本地准备 prep + 上游往返 do」。
	// 只在本跳真测量过时输出——非流式/未启用留空，旧行格式不变。
	split := ""
	if do > 0 || prep > 0 {
		split = fmt.Sprintf(" prep=%dms do=%dms", prep.Milliseconds(), do.Milliseconds())
	}
	// 思考档位（见 upstream.normalizeReasoningEffort）：每一行都给出，便于对照
	// 「客户端要什么 / 网关实际发什么 / 根本没档位」三类情况：
	//   - 降级：effort=max->high（issue #43：只报生效值会被读成客户端没发 max）
	//   - 客户端关思考（off/none/disabled）：生效档位会被清空，显示客户端原值 effort=off
	//   - 客户端没带、网关补齐了默认档：effort=- ->max（"-" 是客户端侧；别读成降级）
	//   - 完全没档位：effort=-（网关关闭策略或模型不支持档位时就是这一种）
	switch {
	case effort != "" && effortReq != "" && !strings.EqualFold(effortReq, effort):
		split += " effort=" + effortReq + "->" + effort
	case effort != "" && effortReq != "":
		split += " effort=" + effort
	case effort != "":
		split += " effort=- ->" + effort
	case effortReq != "":
		split += " effort=" + effortReq
	default:
		split += " effort=-"
	}
	extra := ""
	if requestID != "" {
		if outcome == "" {
			outcome = reqlog.OutcomeHTTPError
			if status >= 200 && status < 300 {
				outcome = reqlog.OutcomeSuccess
			}
		}
		creditField := "-"
		if hasCredit {
			creditField = fmt.Sprintf("%.4f", credit)
		}
		extra = fmt.Sprintf(" rid=%s | out=%s | try=%d | credit=%s |", requestID, outcome, attempts, creditField)
	}
	// 调用来源：IP 用可解析的裸值（便于 grep），UA 用 ShortUA 压缩后的客户端标签
	// 并加引号（标签内可能含空格，如 `OpenAI/Python 1.30.0` 只会取到 OpenAI/Python）。
	// 两者都未采集时不追加，旧行格式保持不变。
	src := ""
	if clientIP != "" || userAgent != "" {
		ua := "-"
		if s := logfmt.ShortUA(userAgent); s != "" {
			ua = `"` + s + `"`
		}
		src = fmt.Sprintf(" src=%s ua=%s |", dashIfEmpty(clientIP), ua)
	}
	fmt.Fprintf(chatLogOut, "| #%03d | %s | %s | %s | %d | %s | TTFB=%s | tok=%s | %s | cache=%s | total=%.1fs |%s%s%s\n",
		seq,
		time.Now().Format("15:04:05"),
		model,
		mode,
		status,
		acct,
		logfmt.Pad(ttfbMS, chatTTFBWidth),
		logfmt.Pad(tokField, chatTokWidth),
		logfmt.Pad(tokpsField, chatRateWidth),
		logfmt.Pad(cacheField, chatCacheWidth),
		total.Seconds(),
		split,
		extra,
		src,
	)
}

// cacheMissSignal 低命中率告警信号（issue #92 同步 P1 轻量化）：同一模型此前观测到
// 过命中、本次大前缀（≥1000 tok）整段未命中（命中率 <10%）时打一条 WARN，每模型
// 10 分钟冷却。只报「本可命中却重算」的可行动信号——新模型/新会话的首请求天然
// 全 miss，不在此列。
//
// 2026-12 起按**会话**归因。原来的判据只有模型维度（everHit 按模型记一个 bool），
// 于是下面四种本来就该整段重算的情形也被报成 WARN，事件日志被噪音淹没，真问题
// 反而看不见：
//   - 换号：上游前缀缓存按账号隔离，同一段前缀在另一个号上是冷的；
//   - 换会话：会话 id 一变就是新缓存槽，首个请求天然全 miss；
//   - 客户端压缩/改写历史：输入 token、消息条数比上一轮少，前缀必然不连续；
//   - 换模型：模型之间不共享缓存槽。
//
// 这四种降级成 INFO 并写明原因；WARN 只留「同一会话、同一账号、同一模型，输入
// 没缩、条数没少，却整段未命中」这一种可行动信号。
type cacheMissSignal struct {
	mu sync.Mutex
	// conv 会话键 → 上一次观测。主索引：判「同一会话」是否仍整段未命中。
	conv map[string]*convCacheState
	// byAcct 账号 uid → 该账号最近一次观测的会话键。次索引：会话键一变，主索引
	// 里就查不到对照了，靠它才能把「换了会话」解释出来（否则只剩沉默，运维看不到
	// 为什么这次没告警）。键数受账号数约束（几十个），不需要淘汰。
	byAcct map[string]string
	// last 模型 → 上次 WARN 时刻。节流语义与旧实现逐字一致：每模型 10 分钟一条，
	// 否则真问题会随每次换号重试刷屏。
	last map[string]time.Time
	// infoLast 模型+原因 → 上次 INFO 时刻。为什么不与 last 共用一个槽位：共用会让
	// 一条「预期内」的 INFO 在冷却窗口里顶掉真 WARN——这正是本次要修的「误报淹没
	// 真问题」；而全局单槽又会让不同原因互相顶掉，运维只看到最后一条。按
	// (模型, 原因) 各自节流，键数 ≤ 模型数 × 5，有界。
	infoLast map[string]time.Time
}

// convCacheState 一个会话上一次缓存观测的归因快照。
//
// 为什么记「上一轮」而不是累计：判定要的是「这一轮相对上一轮变了没」。模型/账号/
// 会话 id 是这一轮的**上下文**，prompt/msgs 是**规模**——规模缩小时前缀必然不连续，
// 那是最常见的预期内整段重算（客户端压缩历史）。
type convCacheState struct {
	model  string // 本轮实际出站的模型（降级后 != 客户端原模型）
	uid    string // 客户端声明的会话键（sessKey；空 = 客户端没给），只作排查线索
	acct   string // 选中账号 uid：上游前缀缓存按账号隔离
	convID string // 网关认的缓存槽会话键（conversation_id 优先，否则内容派生键）
	msgs   int    // 本轮 messages 条数（0 = 数不清，不参与判定）
	prompt int64  // 本轮输入 token
	at     time.Time

	// hit 本会话是否**曾**命中过（只置位不清零，对齐旧 everHit 的「曾命中」语义）。
	// 这是旧的「按模型 everHit」换成按会话后的那一枚下标：别的会话命中过，不能拿来
	// 给这个会话的首轮 miss 背书——那正是「新会话天然全 miss」被误报的机制。
	hit bool
}

// cacheObs 一次缓存观测的归因维度（handler 在请求出口填）。
//
// 所有维度都按「拿不到就留空」处理：空值不会伪装成「变了」，只会让对应判据退出。
type cacheObs struct {
	Model  string
	UID    string
	Acct   string
	ConvID string
	Msgs   int
	Prompt int64
	Hit    int64
	Miss   int64
}

var cacheMissWarn = newCacheMissSignal()

// cacheMissWarnEvery 冷却间隔；变量供测试缩短。
var cacheMissWarnEvery = 10 * time.Minute

// cacheMissConvCap 会话状态条数上限；变量供测试收紧。
// 会话键是无限的（每个对话一个新键），长跑进程必须有上限，否则 map 随对话数无界增长。
var cacheMissConvCap = 512

// cacheMissMinPrompt 大前缀判据：更短的 miss 没有告警价值（短提示词天然全 miss）。
const cacheMissMinPrompt = 1000

// 归因原因：只用于 INFO 的节流键，保证同一 (模型, 原因) 不会重复刷屏。
const (
	cacheMissReasonModel  = "model"
	cacheMissReasonAcct   = "acct"
	cacheMissReasonConv   = "conv"
	cacheMissReasonPrompt = "prompt"
	cacheMissReasonMsgs   = "msgs"
)

func newCacheMissSignal() *cacheMissSignal {
	return &cacheMissSignal{
		conv:     map[string]*convCacheState{},
		byAcct:   map[string]string{},
		last:     map[string]time.Time{},
		infoLast: map[string]time.Time{},
	}
}

// init 惰性建表：允许 &cacheMissSignal{} 零值直接使用（测试与旧调用方都会这么构造）。
func (c *cacheMissSignal) init() {
	if c.conv == nil {
		c.conv = map[string]*convCacheState{}
	}
	if c.byAcct == nil {
		c.byAcct = map[string]string{}
	}
	if c.last == nil {
		c.last = map[string]time.Time{}
	}
	if c.infoLast == nil {
		c.infoLast = map[string]time.Time{}
	}
}

// cacheObsKey 会话状态的索引键：缓存槽会话键优先 → 客户端声明的会话键 → 模型。
//
// 三级回退是为了「拿不到会话维度的调用方」仍保持旧行为（键退化成模型，等于旧的
// 每模型判据），而带会话维度的请求之间互不覆盖。前缀避免 convID 恰好叫 "model:x"
// 时与回退键撞车。
func cacheObsKey(obs cacheObs) string {
	switch {
	case obs.ConvID != "":
		return "conv:" + obs.ConvID
	case obs.UID != "":
		return "sess:" + obs.UID
	default:
		return "model:" + obs.Model
	}
}

// noteCacheTokens 记录一次**无归因维度**的观测（model/prompt/hit/miss 版）。
//
// 保留这个入口是给拿不到会话/账号的调用方：维度全空 → 索引键退化成 "model:"+model，
// 判据与旧实现一致（同模型、曾命中、大前缀整段未命中），节流也还是每模型 10 分钟。
// 生产侧要拿到按对话归因，调用方必须改用 noteCache(cacheObs{...})（见 handler.go 的
// 两处出口：流式末帧 / 非流式聚合，维度取 acct.UID、sessKey、cacheKeyID、
// jsonscan.CountMessages(body,0) 与 st.promptTokens/cacheHit/cacheMiss）。
func (c *cacheMissSignal) noteCacheTokens(model string, prompt, hit, miss int64) {
	c.noteAt(time.Now(), cacheObs{Model: model, Prompt: prompt, Hit: hit, Miss: miss})
}

// noteCache 记录一次带归因的观测（handler 请求出口调用）。
func (c *cacheMissSignal) noteCache(obs cacheObs) { c.noteAt(time.Now(), obs) }

// conversationMsgCount 观测维度之一：本次请求的消息条数。
//
// 用 jsonscan 的零分配计数（不整包反序列化），解析失败返回 0 —— 0 在判据里表示
// 「这一维不可比」，只跳过「条数变少」那条分支，不影响其余归因。把它放在 logging.go
// 是为了让 handler 的接线不必新增 import。
func conversationMsgCount(body []byte) int {
	if n, ok := jsonscan.CountMessages(body, 0); ok {
		return n
	}
	return 0
}

// noteAt 是判定的全部实现；now 显式入参，测试注入假时钟即可，不用 sleep。
//
// 判定顺序（任一命中即降级为 INFO，全不命中才 WARN）：
//  1. model 变了           —— 模型之间不共享缓存槽；
//  2. acct 变了            —— 前缀缓存按账号隔离，换号必然整段重算；
//  3. convID 变了          —— 换了会话，新会话首个请求天然全 miss；
//  4. prompt 比上一轮少    —— 客户端压缩/改写了历史，前缀必然不连续；
//  5. msgs 比上一轮少      —— 同上（token 数可能没变多少，但条数少了也是改写）；
//  6. 全都没变             —— 真问题：WARN，并带「距上一轮」。
func (c *cacheMissSignal) noteAt(now time.Time, obs cacheObs) {
	if obs.Model == "" || obs.Prompt <= 0 {
		// 没有 prompt 就没有「前缀有多大」的判据，也无法给下一轮当对照；不记录状态，
		// 否则会把下一轮的 prev.prompt 写成 0，让「输入变少」这条判据永久失效。
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()

	key := cacheObsKey(obs)
	prev, exact := c.conv[key], true
	if prev == nil && obs.Acct != "" {
		// 主索引没有对照 → 这个会话键以前没见过。同一账号上若还有上一条观测，那只能
		// 是「换了会话」：会话键变了，前缀缓存槽也跟着换了。只借它归因，不借它判
		// WARN——不同会话的 prompt/条数本来就不可比。
		if k, ok := c.byAcct[obs.Acct]; ok && k != key {
			if st := c.conv[k]; st != nil {
				prev, exact = st, false
			}
		}
	}

	// 本轮是否「本来是告警」：同会话此前曾命中（证明它能命中）+ 大前缀 + 重算占比
	// 过半（<10% 命中率）。旧实现的第三项用模型级 everHit，换成会话级 hit 后，别的
	// 会话命中过不会再把这个会话的首轮 miss 报成 WARN。
	miss := obs.Miss
	if miss <= 0 {
		miss = obs.Prompt // 上游未回 miss 字段时按 prompt 全量视为未命中
	}
	alertable := prev != nil && prev.hit && obs.Hit == 0 &&
		obs.Prompt >= cacheMissMinPrompt && miss*2 >= obs.Prompt

	switch {
	case alertable && !exact:
		c.info(now, obs, miss, cacheMissReasonConv,
			fmt.Sprintf("会话 id 变了（%s → %s），新会话的首个请求天然全 miss",
				shortCacheKey(prev.convID), shortCacheKey(obs.ConvID)))
	case alertable:
		switch {
		case prev.model != obs.Model:
			c.info(now, obs, miss, cacheMissReasonModel,
				fmt.Sprintf("换了模型（%s → %s），模型之间不共享前缀缓存槽", prev.model, obs.Model))
		case prev.acct != obs.Acct:
			c.info(now, obs, miss, cacheMissReasonAcct,
				fmt.Sprintf("换了账号（%s → %s），上游前缀缓存按账号隔离，同一段前缀在新号上是冷的",
					uidPrefix(prev.acct), uidPrefix(obs.Acct)))
		case prev.convID != obs.ConvID:
			c.info(now, obs, miss, cacheMissReasonConv,
				fmt.Sprintf("会话 id 变了（%s → %s），新会话的首个请求天然全 miss",
					shortCacheKey(prev.convID), shortCacheKey(obs.ConvID)))
		case obs.Prompt < prev.prompt:
			c.info(now, obs, miss, cacheMissReasonPrompt,
				fmt.Sprintf("输入 token 比上一轮少（%d → %d），客户端压缩或改写了历史，缓存前缀必然不连续",
					prev.prompt, obs.Prompt))
		case obs.Msgs > 0 && prev.msgs > obs.Msgs:
			c.info(now, obs, miss, cacheMissReasonMsgs,
				fmt.Sprintf("消息条数比上一轮少（%d → %d），客户端压缩或改写了历史，缓存前缀必然不连续",
					prev.msgs, obs.Msgs))
		default:
			c.warn(now, obs, miss, prev)
		}
	}
	// 状态写回必须在判定之后：先写回会让「上一轮」恒等于本轮，四条比较判据全失效。
	c.store(key, obs, now)
}

// info 打一条「预期内」的归因日志；(模型, 原因) 各自 10 分钟冷却。
//
// 判据/顺序见 noteAt。文案里一律写清「为什么属预期」，运维一眼能判断这次 miss
// 不需要排查；原因也用短枚举进节流键，避免同一模型的五种原因互相顶掉。
func (c *cacheMissSignal) info(now time.Time, obs cacheObs, miss int64, reason, detail string) {
	k := obs.Model + "\x00" + reason
	if t, ok := c.infoLast[k]; ok && now.Sub(t) < cacheMissWarnEvery {
		return
	}
	c.infoLast[k] = now
	log.Printf("INFO: [server] cache miss: model=%s %s，本轮整段未命中属预期（prompt=%d miss=%d）",
		obs.Model, detail, obs.Prompt, miss)
}

// warn 打真问题：同会话、同账号、同模型，前缀没缩、条数没少，却整段未命中。
// 节流沿用旧语义（每模型 cacheMissWarnEvery 一条），否则换号重试链上每一跳都会刷一行。
func (c *cacheMissSignal) warn(now time.Time, obs cacheObs, miss int64, prev *convCacheState) {
	if t, ok := c.last[obs.Model]; ok && now.Sub(t) < cacheMissWarnEvery {
		return
	}
	c.last[obs.Model] = now
	log.Printf("WARN: [server] cache miss: model=%s acct=%s 同一会话大前缀整段未命中（prompt=%d miss=%d，距上一轮 %.1fs）；上游前缀缓存重算，费用会显著升高",
		obs.Model, uidPrefix(obs.Acct), obs.Prompt, miss, now.Sub(prev.at).Seconds())
}

// store 写回本轮观测（判定之后再调用）。
func (c *cacheMissSignal) store(key string, obs cacheObs, now time.Time) {
	st := c.conv[key]
	if st == nil {
		if len(c.conv) >= cacheMissConvCap {
			c.evictOldest()
		}
		st = &convCacheState{}
		c.conv[key] = st
	}
	if obs.Hit > 0 {
		st.hit = true // 只置位不清零：与旧 everHit 的「曾命中」语义一致
	}
	st.model, st.uid, st.acct, st.convID = obs.Model, obs.UID, obs.Acct, obs.ConvID
	st.msgs, st.prompt, st.at = obs.Msgs, obs.Prompt, now
	if obs.Acct != "" {
		c.byAcct[obs.Acct] = key
	}
}

// evictOldest 淘汰「最后一次观测最早」的会话，把 map 压回上限以内。
//
// 判据用 at（最后一次观测时刻）而不是插入顺序：还在用的对话每轮都会刷新 at，必须
// 留下——否则正在跑的会话每被淘汰一次就丢一次对照，真 WARN 会被漏掉；一次性的会话
// （at 不再更新）才是该走的。n ≤ cacheMissConvCap，O(n) 扫描的确定性比 LRU 链表
// 省下的常数更值钱：每次观测都要刷新 at，链表得同时维护顺序且要防重复插入。
func (c *cacheMissSignal) evictOldest() {
	var oldestKey string
	var oldest time.Time
	for k, v := range c.conv {
		if oldestKey == "" || v.at.Before(oldest) {
			oldestKey, oldest = k, v.at
		}
	}
	if oldestKey == "" {
		return
	}
	if st := c.conv[oldestKey]; st != nil && st.acct != "" && c.byAcct[st.acct] == oldestKey {
		delete(c.byAcct, st.acct) // 次索引不能继续指向已淘汰的会话
	}
	delete(c.conv, oldestKey)
}

// shortCacheKey 日志里截断会话键：是客户端可控的自由文本，不原样铺进日志行。
func shortCacheKey(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return logfmt.Truncate(s, 24)
}

func deriveExecutorType(ua string) string {
	lower := strings.ToLower(ua)
	switch {
	case strings.Contains(lower, "antigravity"):
		return "AntigravityExecutor"
	case strings.Contains(lower, "codex"):
		return "CodexExecutor"
	case strings.Contains(lower, "claude"):
		return "ClaudeCodeExecutor"
	case strings.Contains(lower, "cursor"):
		return "CursorExecutor"
	case strings.Contains(lower, "continue"):
		return "ContinueExecutor"
	case strings.Contains(lower, "asyncopenai") || strings.Contains(lower, "openai") || strings.Contains(lower, "python"):
		return "OpenAIClient"
	case strings.Contains(lower, "curl") || strings.Contains(lower, "http"):
		return "HTTPClient"
	default:
		if ua != "" {
			parts := strings.Split(ua, "/")
			if len(parts) > 0 && len(parts[0]) <= 20 {
				return parts[0] + "Executor"
			}
		}
		return "WorkBuddyExecutor"
	}
}
