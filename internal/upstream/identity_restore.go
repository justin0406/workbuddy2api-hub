package upstream

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// -----------------------------------------------------------------------------
// 响应身份还原（features.response_identity_restore，默认关闭）
//
// 入站时网关把 DSH 的身份句改写成 DeepSeekRuntime（见 sanitizeIdentityRewrites，
// 不改写会被上游以 400 11-128 整单拦截）。代价是模型此后会照着「新名字」自我介绍，
// 客户端看到的是 DeepSeekRuntime，而不是它自己声明的 DeepSeek Harness。
//
// 开启本功能后，只对**响应正文与推理正文**做子串级反向还原：
//   - 命中紧贴 ASCII 标识符的跳过（my_DeepSeekRuntime、DeepSeekRuntime2 不动）；
//   - URL、域名、文件路径里的跳过（https://x/deepseekruntime、/opt/deepseekruntime/bin）；
//   - 入站请求、出站请求体、工具参数、协议结构一概不动；
//   - 关闭时逐字节透传（默认值，行为与旧版完全一致）。
//
// 已知局限：地址识别靠「当前词段里出现过 : / \ @ =」的跨片状态，词段被空白切开即重置。
// 因此 `some text/deepseekruntime` 这种「地址与正文之间没有空白」的写法仍会被还原；
// 正常排版（地址自成一词）不受影响。
// -----------------------------------------------------------------------------

// identityRestoreRules 从入站改写表反向生成还原规则：[改写后的值, 原文]。
//
// 只反 sanitizeIdentityRewrites（品牌词），不反 sanitizeRewrites（指纹/错误码那批）：
// 那些是「请求里不该出现的东西」，模型正常不会复述，反向还原只会凭空制造它们。
func identityRestoreRules() [][2]string {
	out := make([][2]string, 0, len(sanitizeIdentityRewrites))
	for _, rw := range sanitizeIdentityRewrites {
		if rw[0] == "" || rw[1] == "" || rw[0] == rw[1] {
			continue
		}
		out = append(out, [2]string{rw[1], rw[0]})
	}
	return out
}

// IdentityRestorer 一次请求内的还原器：正文与推理正文各用一个实例（流式 carry 不能混）。
// nil 接收者表示关闭，Write/Flush 原样返回。
type IdentityRestorer struct {
	rules [][2]string
	hold  int    // 最长规则的字节数，流式末端的最大回看窗口
	carry []byte // 末尾可能是规则前缀的字节，等下一片再判
	addr  addrState
}

// NewIdentityRestorer 构造还原器；enabled=false 返回 nil（调用方无需判空即可用）。
func NewIdentityRestorer(enabled bool) *IdentityRestorer {
	if !enabled {
		return nil
	}
	rules := identityRestoreRules()
	if len(rules) == 0 {
		return nil
	}
	hold := 0
	for _, rw := range rules {
		if n := len(rw[0]); n > hold {
			hold = n
		}
	}
	return &IdentityRestorer{rules: rules, hold: hold}
}

// Active 报告还原器是否真的会改文本。
func (r *IdentityRestorer) Active() bool { return r != nil && len(r.rules) > 0 }

// Write 处理一个流式分片，返回可立即下发的部分；跨片的规则前缀扣在 carry 里。
func (r *IdentityRestorer) Write(delta string) string {
	if !r.Active() || delta == "" {
		return delta
	}
	var buf []byte
	if len(r.carry) > 0 {
		buf = make([]byte, 0, len(r.carry)+len(delta))
		buf = append(buf, r.carry...)
		buf = append(buf, delta...)
	} else {
		buf = []byte(delta)
	}
	cut := r.pendingCut(buf)
	out := restoreIdentityText(&r.addr, r.rules, buf[:cut])
	r.carry = append(r.carry[:0], buf[cut:]...)
	return out
}

// Flush 交还尾部残留（流结束时调用一次）。被上游截断在半个规则上时按原文下发。
func (r *IdentityRestorer) Flush() string {
	if !r.Active() || len(r.carry) == 0 {
		return ""
	}
	out := restoreIdentityText(&r.addr, r.rules, r.carry)
	r.carry = r.carry[:0]
	return out
}

// pendingCut 决定本片能立即下发到哪。
//
// 目标是「不让任何一条规则被切在两片之间」：前半下发、后半留 carry 的话，前半已经
// 出口就再也拼不回来（实测漏还原）。做法是：
//   - 基础切点 base = len - (hold+1)：末尾 hold+1 字节一律扣留，覆盖「规则被切断」
//     与「规则 + 句号（要等下个字节区分句号与域名后缀）」两种情形；
//   - 再向前找最近的「可能是规则开头」的位置：buf[i:] 与某条规则有非空公共前缀即算
//     候选。找到就把切点回退到那里，让整条规则留在 carry 里等下一片。
//
// 代价是每条分片最多多扣 15 字节（输出延迟 ≤ hold+1+hold 字节），SSE 场景无感；
// 换来的是「流式拼接结果 == 整段还原结果」这条硬保证。
func (r *IdentityRestorer) pendingCut(buf []byte) int {
	base := len(buf) - (r.hold + 1)
	if base < 0 {
		return 0
	}
	base = runeStartAtOrBefore(buf, base)
	// 再回退 1 字节：命中起点前的那个字节决定左边界（`_`、数字会把标识符内部
	// 的命中判掉），它必须留在 carry 里，否则下一片看不到。
	cut := base
	if cut > 0 {
		cut--
	}
	scan := base - r.hold - 1
	if scan < 0 {
		scan = 0
	}
	for i := scan; i < cut; i++ {
		if r.rulePrefixAt(buf, i) {
			// 候选起点再回退 1 字节：那个字节（可能是 `_`、数字）决定左边界，
			// 留在 carry 里才能把 `my_DeepSeekRuntime` 这类标识符判掉。
			cut = i
			if cut > 0 {
				cut--
			}
			break
		}
	}
	for cut > 0 && cut < len(buf) && !utf8.RuneStart(buf[cut]) {
		cut--
	}
	if !utf8.Valid(buf[cut:]) {
		cut = lastRuneStart(buf)
	}
	return cut
}

// rulePrefixAt 报告 buf[i:] 是否与某条规则共享非空前缀（规则可能在这里开始或继续）。
func (r *IdentityRestorer) rulePrefixAt(buf []byte, i int) bool {
	for _, rw := range r.rules {
		from := []byte(rw[0])
		n := len(buf) - i
		if n > len(from) {
			n = len(from)
		}
		if n > 0 && bytes.Equal(buf[i:i+n], from[:n]) {
			return true
		}
	}
	return false
}

// runeStartAtOrBefore 把下标回退到所在 rune 的起点。
func runeStartAtOrBefore(buf []byte, index int) int {
	if index <= 0 {
		return 0
	}
	if index > len(buf) {
		index = len(buf)
	}
	for index > 0 && index < len(buf) && !utf8.RuneStart(buf[index]) {
		index--
	}
	return index
}

// lastRuneStart 返回最后一个完整 rune 的起点。
func lastRuneStart(buf []byte) int {
	if len(buf) == 0 {
		return 0
	}
	start := len(buf) - 1
	for start > 0 && !utf8.RuneStart(buf[start]) {
		start--
	}
	return start
}

// RestoreIdentityText 非流式整段还原；关闭时原样返回。
func RestoreIdentityText(enabled bool, text string) string {
	if !enabled || text == "" {
		return text
	}
	rules := identityRestoreRules()
	if len(rules) == 0 {
		return text
	}
	var addr addrState
	return restoreIdentityText(&addr, rules, []byte(text))
}

// restoreIdentityText 逐处替换：跳过标识符内部与地址上下文里的命中，并推进地址状态。
func restoreIdentityText(addr *addrState, rules [][2]string, text []byte) string {
	if len(text) == 0 {
		return ""
	}
	var b strings.Builder
	grown := false
	cursor := 0
	for {
		start, end, to, ok := nextIdentityMatch(addr, rules, text, cursor)
		if !ok {
			// 剩余部分不再有命中，即将原样下发：地址状态要跟着走，否则下一片
			// 就丢了「本词段出现过 / : @」这一事实（逐字节分片时必现）。
			addr.advance(text[cursor:])
			break
		}
		if !grown {
			b.Grow(len(text) + 8)
			grown = true
		}
		b.Write(text[cursor:start])
		b.WriteString(to)
		addr.advance(text[start:end])
		cursor = end
	}
	if cursor == 0 {
		return string(text)
	}
	b.Write(text[cursor:])
	return b.String()
}

// nextIdentityMatch 在 from 之后找最早一处可还原的命中；位置最靠前者优先，同位置取最长规则。
//
// 每次判定前把 [cursor, 命中起点) 的原文喂给地址状态机，保证「本词段迄今出现过 : / \ @ =」
// 这一事实在分片之间也能累积。
func nextIdentityMatch(addr *addrState, rules [][2]string, text []byte, from int) (start, end int, to string, ok bool) {
	best := -1
	bestEnd := 0
	bestTo := ""
	var bestAddr addrState
	for _, rw := range rules {
		needle := []byte(rw[0])
		search := from
		for {
			at := bytes.Index(text[search:], needle)
			if at < 0 {
				break
			}
			s := search + at
			e := s + len(needle)
			search = s + 1
			if !identifierBoundary(text, s, e) {
				continue
			}
			// 判定用的地址状态是「扫到命中起点为止」的副本，命中之间不互相污染。
			probe := *addr
			probe.advance(text[from:s])
			if probe.address || trailingAddress(text, e) {
				continue
			}
			if best < 0 || s < best || (s == best && e > bestEnd) {
				best, bestEnd, bestTo, bestAddr = s, e, rw[1], probe
			}
			break
		}
	}
	if best < 0 {
		return 0, 0, "", false
	}
	*addr = bestAddr
	return best, bestEnd, bestTo, true
}

// identifierBoundary 报告命中两端是否都不紧贴 ASCII 标识符（字母/数字/下划线）。
func identifierBoundary(text []byte, start, end int) bool {
	if start > 0 && isIdentByte(text[start-1]) {
		return false
	}
	if end < len(text) && isIdentByte(text[end]) {
		return false
	}
	return true
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// trailingAddress 报告命中右侧是否直接接地址/文件后缀的延续（`/`、`.`+标识符 等）。
func trailingAddress(text []byte, end int) bool {
	if end >= len(text) {
		return false
	}
	switch text[end] {
	case '/', '\\', ':', '@', '-':
		return true
	case '.':
		return end+1 < len(text) && isIdentByte(text[end+1])
	}
	return false
}

// addrState 跨分片累积「当前词段是否处于地址上下文」。
//
// 只记状态、不缓存文本：遇到空白/引号/括号/逗号即重置词段；词段里出现过
// : / \ @ = 就标记为地址，命中一律跳过。
type addrState struct {
	address bool
}

func (s *addrState) advance(text []byte) {
	for _, c := range text {
		switch c {
		case ' ', '\t', '\n', '\r', '"', '\'', '`', '(', ')', '<', '>':
			s.address = false
		case '/', '\\', ':', '@', '=':
			s.address = true
		}
	}
}

// RestoreAggregatedIdentity 非流式响应整段还原：就地改写每个 choice 的
// message.content 与 message.reasoning_content。
//
// 与流式路径同一套判定（RestoreIdentityText），区别只是整段一次过——没有字符被
// 切在两段之间，不需要 carry。工具参数（tool_calls.arguments）不在还原范围内：
// 那是模型产出的结构化数据，路径/URL 居多，保护规则会把它跳过，改它反而有风险。
func RestoreAggregatedIdentity(resp map[string]any) {
	choices, _ := resp["choices"].([]any)
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := cm["message"].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"content", "reasoning_content"} {
			s, ok := msg[key].(string)
			if !ok || s == "" {
				continue
			}
			if out := RestoreIdentityText(true, s); out != s {
				msg[key] = out
			}
		}
	}
}
