// Package glob 「模型名通配」：只认一个元字符 '*'。
//
// 为什么单独成包，而不是 path.Match / filepath.Match / regexp：
//   - path.Match 认 '?'、'[' ']' 和 '\\' 转义，还按 '/' 分段。模型名里出现 '?' 或 '['
//     （手抄错、从别处粘来的名字）时，用户拿到的是「明明写了却不匹配」或者
//     「pattern 语法错误」，两种都看不出原因；'hy4[1]' 还会变成字符类。
//   - regexp 要么每次匹配编译一次（选号是热路径：每个账号 × 每个候选模型都要判一次），
//     要么缓存编译结果、再管一层缓存失效；更麻烦的是把运维输入直接当正则——
//     '(' ')' '+' '|' 这些字符会静默变成元字符，一个手抄错的模型名能把一条规则
//     改造成意图之外的匹配面。这是**错误面**，不只是性能问题。
//
// 所以这里只实现最必要的 '*'：按 '*' 切段 + 顺序子串查找，不编译、不解释、无元字符
// 注入面。代价是 '?'、'[]'、转义一律按字面量处理——这正是想要的口径（模型名里
// 这些字符本来就是字面量）。
//
// 匹配口径（与 internal/pool/modelrules.go 的精确匹配对齐，见该文件 ruleSetHas 注释）：
//   - 大小写**不敏感**。pool 侧写规则时 normalizeRuleModel 已把规则串 lower、判定时
//     入参也 lower，所以「精确匹配」本来就不区分大小写；通配必须跟着这条口径，
//     不能比精确更严（否则 'hy4*' 拦不住 'HY4-PREVIEW-1'，而 'hy4-preview-1' 能拦住）。
//   - '*' 匹配任意长度，**含空串**：'hy4*' 命中 'hy4' 本身。运维写 'hy4*' 的意图
//     几乎总是「hy4 全系列」，族名自己当然算族的一员；若 '*' 至少要吞一个字符，
//     'hy4*' 就会漏掉 'hy4'，这种漏拦比多拦难发现得多。
//   - 多个 '*'：按 '*' 切段后顺序找，段与段之间不重叠、整体锚定首尾；
//     连续 '**' 等价于 '*'（切出来的空段直接跳过，不当成语法错误）。
//   - 大小写折叠只做 ASCII（A-Z）：模型 id 全是 ASCII，非 ASCII 字节原样比较。
//     这样 MatchCapture 返回的下标在**原始串**里始终成立——strings.ToLower 对某些
//     非 ASCII 字符会改变字节长度，用它折叠会让捕获切片错位。
package glob

import "strings"

// asciiLower 只在 A-Z 上折叠，字节长度不变（见包注释最后一条）。
// 全小写 / 不含字母时直接返回原串，不分配——热路径上多数模型名命中这条。
func asciiLower(s string) string {
	need := false
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			need = true
			break
		}
	}
	if !need {
		return s
	}
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// Match 报告 s 是否匹配 pattern（大小写不敏感，只认 '*'）。
// 不含 '*' 时等价于「忽略大小写的相等」，与改造前的精确比较同义。
func Match(pattern, s string) bool {
	p, t := asciiLower(pattern), asciiLower(s)
	if !strings.Contains(p, "*") {
		return p == t
	}
	parts := strings.Split(p, "*")
	// 首段锚定 s 开头：'hy4*' 不能命中 'xhy4'。
	head := parts[0]
	if len(t) < len(head) || t[:len(head)] != head {
		return false
	}
	pos := len(head)
	last := len(parts) - 1
	// 中段按顺序找（顺序子串查找，不是「先找完再比对」）：'a*b*c' 要求 b 在 a 之后、
	// c 在 b 之后，且先找到的 b 就是最靠前的那个——贪心取最左匹配对 '*' 语义是正确的，
	// 因为把 b 往后挪只会让后面更没地方放。
	for _, part := range parts[1:last] {
		if part == "" {
			continue // '**' 合并，空段不需要找
		}
		idx := strings.Index(t[pos:], part)
		if idx < 0 {
			return false
		}
		pos += idx + len(part)
	}
	// 尾段锚定 s 末尾，且不能吃掉中段已经消费掉的部分（len(t)-pos 是剩余空间）。
	tail := parts[last]
	if len(t)-pos < len(tail) {
		return false
	}
	return t[len(t)-len(tail):] == tail
}

// MatchCapture 在 pattern **恰含一个** '*' 时返回该 '*' 覆盖的原文子串（保留原始大小写）。
//
// 0 个或 2 个以上 '*' 返回 ("", false)：多个 '*' 时「哪个星号覆盖了什么」不唯一，
// 硬挑一个等于替调用方猜；这种模板一律让调用方回落到 Match 的布尔判定。
// 返回的捕获值来自**原始** s，不是折叠后的串——调用方拿它拼模型名时不能变形。
func MatchCapture(pattern, s string) (string, bool) {
	if strings.Count(pattern, "*") != 1 {
		return "", false
	}
	i := strings.IndexByte(pattern, '*')
	prefix, suffix := pattern[:i], pattern[i+1:]
	// 首尾两段不能重叠：'a*b' 至少要 2 个字符（中间可以空）。
	if len(s) < len(prefix)+len(suffix) {
		return "", false
	}
	head, tail := asciiLower(prefix), asciiLower(suffix)
	low := asciiLower(s)
	if low[:len(head)] != head || low[len(low)-len(tail):] != tail {
		return "", false
	}
	return s[len(prefix) : len(s)-len(suffix)], true
}

// ExpandStar 把 template 里**第一个** '*' 换成 capture；不含 '*' 时原样返回。
//
// 只换第一个，不换全部：模板表达的是「把捕获值放这儿」，而 capture 是从**一个** '*' 得来的
// （见 MatchCapture），第二个 '*' 没有对应的捕获来源。全部替换等于把同一个值复制到
// 多个位置——那是调用方没说过的事。留字面量至少让它暴露出来，不会被静默猜错。
func ExpandStar(template, capture string) string {
	i := strings.IndexByte(template, '*')
	if i < 0 {
		return template
	}
	return template[:i] + capture + template[i+1:]
}
