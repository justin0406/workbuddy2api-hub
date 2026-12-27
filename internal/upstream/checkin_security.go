// checkin_security.go 签到接口的安全风控拦截识别（借鉴 Magpie #2845 / free-llm-router PR #7）。
//
// 上游风控拦截签到时文案是「This check-in was blocked for security reasons」等，
// 有时还包在 HTTP 500/503 + code=10000/10001 的通用失败信封里。它不是瞬时抖动：
// 按瞬时错误做 2s/4s 内联重试或 10m/40m 补签，只会在当天反复撞风控枪口。
package upstream

import (
	"errors"
	"regexp"
)

var checkinSecurityBlockedRe = regexp.MustCompile(
	`(?i)blocked\s+for\s+security|security\s+reasons|安全原因.{0,8}拦截|签到.{0,8}风控拦截`,
)

// IsCheckinSecurityBlockedMsg 文案是否命中签到安全风控拦截。
func IsCheckinSecurityBlockedMsg(text string) bool {
	return checkinSecurityBlockedRe.MatchString(text)
}

// IsCheckinSecurityBlocked 判断签到/计费返回的 error 是否命中安全风控拦截。
// *Error 同时检查完整 Msg（含截断后的原始信封）与 Error() 文本，兼容 HTTP 503/500 包裹。
func IsCheckinSecurityBlocked(err error) bool {
	if err == nil {
		return false
	}
	var ue *Error
	if errors.As(err, &ue) && ue != nil && IsCheckinSecurityBlockedMsg(ue.Msg) {
		return true
	}
	return IsCheckinSecurityBlockedMsg(err.Error())
}
