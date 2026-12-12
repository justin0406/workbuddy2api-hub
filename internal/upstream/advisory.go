// advisory.go 上游「请求被拦截，请重新发送」的建议重发判定。
//
// 上游会间歇性地对本来合法的请求回 400 code 11-128（数字形态 11128），
// displayMsg 写「请求被拦截，请重新发送」。这是渠道级反滥用暂停，不是对报文本身的
// 判决：同一 body 隔几百毫秒重发通常就能过（上游 2.3.1 实测）。
//
// 判定必须窄：11-128 / 11128 这两个 code 也被上游**内容审核**复用（既有用例里是
// `{"code":11128,"msg":"blocked by security policy"}`），那类拦截换 body 才有用、
// 重发同一份只会再被拦一次。因此 code 是必要条件而非充分条件，必须再配上
// 「建议重发」的文案或渠道校验文案才算。
package upstream

import "strings"

// IsAdvisoryBlock 报告响应体是否为「建议重发」的渠道校验拦截。
// 调用方还需确认 HTTP 状态是 400（frame 错误没有状态，不在此列）。
func IsAdvisoryBlock(body string) bool {
	lower := strings.ToLower(body)
	// 建议重发文案（上游中英文 displayMsg 原文）：任何形态下都算。
	if strings.Contains(lower, "send it again") ||
		strings.Contains(body, "重新发送") || strings.Contains(body, "重新傳送") {
		return true
	}
	// 两个 code 都认：字符串形态 "11-128" 与数字形态 11128。写成 `!A && !B`
	// 而不是 `!A` 一个——只认其中一个会让另一半流量继续被当账号故障罚号。
	if !HasCodeMarker(body, "11-128") && !HasCodeMarker(body, "11128") {
		return false
	}
	// code 对上还得有渠道校验文案：内容审核复用同一组 code。
	return strings.Contains(lower, "request illegal") ||
		strings.Contains(lower, "unapproved channel")
}
