// ratelimit_shape.go 429 响应体的 `retryable` 归一化。
//
// 为什么要有这一层：429 从前只有积分/窗口两条路径带 retryable，普通限流（上游
// 账号级限流、渠道排队、全池繁忙）没有这个字段。客户端只能一律当不可重试
// （ZCode 一类：把一次抖动判死整轮对话）或一律当可重试（额度耗尽时空转）。
// 三档来源按优先级合成，调用点不必各自记住该带什么：
//
//  1. 调用方已经写了 retryable（积分/窗口类自己知道要不要等）→ 原样保留；
//  2. code 或 type 命中「重试无用」清单 → false；
//  3. 其余 429 → true（上游限流、渠道排队、全池繁忙都是等一会儿有意义）。
//
// 只作用于 429：500/503 的重试语义由客户端自己按幂等性判，网关不替它下结论。
package server

import "net/http"

// rateLimitNotRetryable 已知「立刻重试没有意义」的 429 code。
//
// 判据是「同一个请求原样再发一次，短时间内会不会自己好」。注意只看 code 不看 type：
// 上游模型级业务码（6000/6004）的 type 也是 insufficient_quota，但那是模型级限流，
// 换模型就能继续跑，不能跟着一起标 false（理由见 applyRateLimitRetryable）。
//   - 额度/预算类：要等重置时刻（reset_at 另行给出），重试只会白烧客户端的退避预算；
//   - 窗口停车（model_limit_hold / local_quota_exhausted）：网关按窗口百分比主动停的，
//     窗口内重试必然还是 429。
//
// 反例都在清单外：rate_limit_exceeded（上游瞬时限流）、upstream_busy（渠道排队）、
// all_accounts_unavailable（健康号可能随时回来）——这些等几秒确实会好。
var rateLimitNotRetryable = map[string]bool{
	"insufficient_quota":    true, // 积分耗尽（写积分闸）：只带 reset_at，重试无意义
	"key_quota_exceeded":    true,
	"local_quota_exhausted": true,
	"model_limit_hold":      true,
	"budget_exceeded":       true,
	"daily_budget_exceeded": true,
}

// applyRateLimitRetryable 给 429 的 error 对象补 retryable（已存在则不动）。
//
// 数字 code（上游模型级 6000/6004）刻意**不**标 false：那是模型级限流，换模型就能
// 继续跑，标成不可重试会把客户端整轮对话打死（上游 #356 的评审结论）。这类响应只
// 带 reset_at，重试语义交给 429 本身。
func applyRateLimitRetryable(status int, e map[string]any) {
	if status != http.StatusTooManyRequests || e == nil {
		return
	}
	if _, exists := e["retryable"]; exists {
		return
	}
	code := asString(e["code"])
	switch {
	case rateLimitNotRetryable[code]:
		e["retryable"] = false
	case isNumericCode(code):
		// 上游业务码：语义交给 429 本身，不追加字段。
	default:
		e["retryable"] = true
	}
}

// isNumericCode 报告 code 是否为上游数字业务码（6004/6000/…）。
func isNumericCode(code string) bool {
	if code == "" {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}
