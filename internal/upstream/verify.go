package upstream

import (
	"errors"
	"net/http"
	"strings"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// VerifyVerdict 网关 401 的求证结论。
//
// 为什么需要这个枚举（20261024 两次踩坑）：网关 401 的响应体是 APISIX/openresty
// 的 HTML 页，**「token 真失效」与「瞬时拦截」的响应完全一样**，单看 401 分不出来。
// 同一个坑在两处各踩了一次（chat 路径 issue #66、面板探活），故把判据收敛到这里，
// 任何新加的 401 处理都走同一套口径，不再各自发明。
type VerifyVerdict int

const (
	// VerifyAlive 会话仍有效：401 属瞬时拦截（风控 / 边缘抖动 / 并发限流），不该罚。
	VerifyAlive VerifyVerdict = iota
	// VerifyDead 登录态确实失效：refresh 被上游应用层明确拒绝，需重登。
	VerifyDead
	// VerifyInconclusive 无明确判词：网络 / 5xx / 429 / refresh 端点自身也被拦截。
	// 这种既不能判活也不能判死 —— 计入 session dead 就等于换个地方复发同一个误杀。
	VerifyInconclusive
)

func (v VerifyVerdict) String() string {
	switch v {
	case VerifyAlive:
		return "alive"
	case VerifyDead:
		return "dead"
	default:
		return "inconclusive"
	}
}

// SessionDeadButUsable 报告「refresh 判死，但账号此刻仍能用」。
//
// refresh token 失效与账号不可用是两件事：AT 未过期时上游 chat 仍正常。2026-10-25
// 生产实测（issue #83）：29 个账号里 4 个 refresh 恒回 12153，AT 却还有 26~333 天，
// /v2/chat/completions 全 200。把这种号计 session dead 会在连续 3 次保活后永久禁用
// 一个完全健康的账号，正是「面板一片橙色、对话却秒回」的成因。
//
// 注意判据不是上游文案（"Session doesn't have required client" 只是同一次失败的措辞，
// 同一账号重试就变成 "Invalid refresh token"），也不是 JWT 的 azp：实测 29 个账号
// azp 全是 console，其中 25 个 plugin 源 refresh 正常。唯一稳定判据是 AT 是否还能用。
//
// 只适用于「AT 尚未被上游拒绝」的路径（保活 / 余额探测 / 发请求前的预刷新）：那些
// 地方 refresh 失败只说明 RT 死了，AT 还能干活。chat 路径拿到网关 401 时 AT 已被
// 上游拒过，那里 refresh 判死就该计死，不适用本函数。
func SessionDeadButUsable(a *auth.Auth) bool {
	return a != nil && !a.NeedsRefresh(0)
}

// IsExplicitRevokeKind 报告 RefreshDeadKind 的标签是否属于确定性吊销铁证
// （revoked / invalid_grant / expired）。裸 "12153" / gateway401 / unknown 不算。
func IsExplicitRevokeKind(kind string) bool {
	switch kind {
	case "revoked", "invalid_grant", "expired":
		return true
	}
	return false
}

// VerifySessionStrict 用 refresh 求证「非明确吊销文案的 12153」会话是否已死。
//
// 与 VerifySessionByRefresh 的差别：后者把 refresh 返回的裸 "12153" 也判 VerifyDead；
// 本函数只把 invalid_grant / revoked / refresh token expired（RefreshDeadKind 的
// revoked / invalid_grant / expired）判 VerifyDead，其余 12153 / 4xx 拒绝与网关页
// 一律归 VerifyInconclusive，由调用方走退避而不是禁号。依据 Magpie 0.2.89/0.2.90
// 复盘（经 free-llm-router PR #7 整理）：上游对临时会话冲突也会回 12153 信封。
// 第二返回值：VerifyDead 时为明确死法标签（revoked/invalid_grant/expired），VerifyInconclusive
// 且 refresh 回了裸 12153 应用拒绝时为 "12153"，其余情况（成功、网络/5xx/网关拦截、非 12153 拒绝）为空。
func (c *Client) VerifySessionStrict(a *auth.Auth) (VerifyVerdict, string) {
	if c == nil || a == nil || a.RefreshTokenValue() == "" {
		return VerifyInconclusive, ""
	}
	err := c.RefreshToken(a)
	if err == nil {
		return VerifyAlive, ""
	}
	var re *Error
	if !errors.As(err, &re) {
		return VerifyInconclusive, ""
	}
	kind := RefreshDeadKind(re)
	if re.Status >= 500 || re.Status == http.StatusTooManyRequests ||
		IsGatewayUnauthorized(re.Status, re.Msg) || IsWafBlocked(re.Status, re.Msg) || kind == "gateway401" {
		return VerifyInconclusive, ""
	}
	if IsExplicitRevokeKind(kind) {
		return VerifyDead, kind
	}
	// 非吊销铁证的应用层拒绝只在标签确为 "12153" 时透出，其余（HTML 4xx/空体等）按无判词处理。
	if kind == "12153" {
		return VerifyInconclusive, kind
	}
	return VerifyInconclusive, ""
}

// RefreshDeadKind 把 refresh 失败的原文归成短标签，供日志区分死法。
//
// 上游对两种完全不同的情况用同一个 12153 信封：真被吊销（`invalid_grant:
// refresh token revoked`）和网关层直接回 HTML 页。运维决策正好相反——前者是
// 平台批量清 session（重登即可，见 #296），后者可能只是边缘拦截，RT 还活着。
// 只有原文能分开，而这个原文只出现在 refresh 的 *Error.Msg 里。
func RefreshDeadKind(e *Error) string {
	if e == nil {
		return "unknown"
	}
	m := strings.ToLower(e.Msg)
	switch {
	case strings.Contains(m, "revoked"):
		return "revoked"
	case strings.Contains(m, "expired"):
		return "expired"
	case strings.Contains(m, "invalid_grant"):
		return "invalid_grant"
	case strings.Contains(m, "12153"):
		return "12153"
	case strings.Contains(m, "<html"):
		return "gateway401"
	}
	return "unknown"
}

// VerifySessionByRefresh 用 refresh 求证会话是否仍有效（网关 401 的唯一可靠判据）。
//
// 判据：
//   - refresh 成功                        → VerifyAlive（会话活，401 只是那次被拦）
//   - refresh 被应用层明确拒绝（4xx 业务） → VerifyDead（token 真失效）
//   - 其它（网络错 / 5xx / 429 / refresh 端点自己也被 WAF 拦）→ VerifyInconclusive
//
// ⚠️ 第三条是关键：refresh 端点同样挂在 /v2/* 上，边缘拦截时它也回 HTML 页。
// 把「refresh 也失败」一律当死号，就等于在同一层再误杀一次。
//
// 调用方职责（本函数不做）：成功时落盘（上游会轮换 RT，不落盘重启即真死）、
// 按结论决定罚不罚。
func (c *Client) VerifySessionByRefresh(a *auth.Auth) VerifyVerdict {
	if c == nil || a == nil || a.RefreshTokenValue() == "" {
		return VerifyInconclusive
	}
	err := c.RefreshToken(a)
	if err == nil {
		return VerifyAlive
	}
	var re *Error
	if !errors.As(err, &re) {
		return VerifyInconclusive // 传输层错误：没有判词
	}
	// refresh 端点自身被拦截 / 上游抖动：都不是「token 失效」的证据。
	if re.Status >= 500 || re.Status == http.StatusTooManyRequests ||
		IsGatewayUnauthorized(re.Status, re.Msg) || IsWafBlocked(re.Status, re.Msg) {
		return VerifyInconclusive
	}
	// 只有「应用层明确拒绝」才是死号判词。
	//
	// 这里不能沿用「不是上面那几类 4xx 就当死」的写法：refresh 的失败路径与 chat 不同，
	// 4xx 可能来自路由没发布（404）、参数被拒（400）、业务侧拒绝（403）、冲突（409）……
	// 这些只说明 refresh 这次走了另一条错误分支，与 token 有效性无关。把它们计成
	// session dead，累计到阈值就会禁用完全健康的账号（本仓在网关 401 求证上踩过两次
	// 同一类误杀，见 issue #66）。判死只认三类证据：
	//   - Classify 明确归 ErrSessionDead（12153 / Offline user session not found）；
	//   - 原文是吊销/过期/invalid_grant（RefreshDeadKind 能拆开 12153 的两种形态）；
	//   - 其余一律无判词，交给调用方继续观察。
	switch RefreshDeadKind(re) {
	case "revoked", "expired", "invalid_grant", "12153":
		return VerifyDead
	case "gateway401":
		// HTML 页是边缘/网关形态，不是业务判词（上面 401/403 分支已覆盖常见路径，
		// 这里兜住「状态码不是 401 却回 HTML」的奇怪口径）。
		return VerifyInconclusive
	}
	if re.Kind == ErrSessionDead {
		return VerifyDead
	}
	return VerifyInconclusive
}
