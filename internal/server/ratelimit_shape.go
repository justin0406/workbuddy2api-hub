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

// rateLimitNotRetryable 已知「立刻重试没有意义」的 429 code/type。
//
// 判据是「同一个请求原样再发一次，短时间内会不会自己好」：
//   - 额度/积分/预算类：要等重置时刻（reset_at 另行给出），重试只会白烧客户端
//     的退避预算；
//   - 窗口停车（model_limit_hold / local_quota_exhausted）：网关按窗口百分比主动
//     停的，窗口内重试必然还是 429。
//
// 反例都在清单外：rate_limit_exceeded（上游瞬时限流）、upstream_busy（渠道排队）、
// all_accounts_unavailable（健康号可能随时回来）——这些等几秒确实会好。
var rateLimitNotRetryable = map[string]bool{
	"insufficient_quota":    true,
	"key_quota_exceeded":    true,
	"local_quota_exhausted": true,
	"model_limit_hold":      true,
	"budget_exceeded":       true,
	"daily_budget_exceeded": true,
}

// applyRateLimitRetryable 给 429 的 error 对象补 retryable（已存在则不动）。
//
// code 可能是数字（模型配额沿用上游 6004/6000 业务码），所以同时看 type：
// insufficient_quota 落在清单里，数字业务码不必逐个列举。
func applyRateLimitRetryable(status int, e map[string]any) {
	if status != http.StatusTooManyRequests || e == nil {
		return
	}
	if _, exists := e["retryable"]; exists {
		return
	}
	if rateLimitNotRetryable[asString(e["code"])] || rateLimitNotRetryable[asString(e["type"])] {
		e["retryable"] = false
		return
	}
	e["retryable"] = true
}
