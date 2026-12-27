package server

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/jsonscan"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		// 序列化失败不能写 `null`（旧实现 `raw, _ :=` 吞错）：客户端会把 null 当成
		// 「成功但结果为空」。如实回 500 + 错误体，并留一行日志。
		log.Printf("ERR: [server] writeJSON: marshal failed (status=%d): %v", status, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"response serialization failed","type":"api_error","code":"internal_error"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrame(status, "api_error", code, msg, "")
		return
	}
	e := map[string]any{
		"message": msg,
		"type":    "api_error",
		"code":    code,
	}
	applyRateLimitRetryable(status, e)
	writeJSON(w, status, map[string]any{"error": e})
}

// wafCooldownBase WAF 403 软冷却基数（建议 60s 起；抖动 ±25% 后落 [45s,75s]，
// 实际进入 CooldownSoftRate 后再按 softStreak 指数、封顶 soft_rate_max）。
// 与 SoftCooldown 分流的原因：WAF 403 是 IP/指纹维频控，信号比 429「账号级限流」轻
// （账号本身健康），但比 404 重（带粘性会连环）；60s 级的快速避让已足够让频控窗口
// 滑过。抖动复用 backoff.go jitterDur（单一来源）。
const wafCooldownBase = 60 * time.Second

// writeOpenAIErrorHint 同 writeOpenAIError，另在 error 对象上附加
// error.gateway_hint（hint 为空串时不带字段——未覆盖形态不编造）。
// message 仍是上游原文透传（hint 只做并列补充，绝不替换/包装 message）。
func writeOpenAIErrorHint(w http.ResponseWriter, status int, code, msg, hint string) {
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrame(status, "api_error", code, msg, hint)
		return
	}
	if hint == "" {
		writeOpenAIError(w, status, code, msg)
		return
	}
	e := map[string]any{
		"message":      msg,
		"type":         "api_error",
		"code":         code,
		"gateway_hint": hint,
	}
	applyRateLimitRetryable(status, e)
	writeJSON(w, status, map[string]any{"error": e})
}

// writeUpstreamBusyError 6020/6021 渠道排队错误出口。
//
// 未提交响应头：标准 429 JSON + Retry-After（调用点已设置），客户端按 OpenAI
// 限流语义退避重试，语义最干净。
//
// 已提交响应头（head keepalive 注释帧已经写出 200）：只能在协议内写 error 帧，
// 但必须把「可重试」说清楚——ZCode 等客户端只认 HTTP 状态码或已知业务码，
// 不认识网关自造的 upstream_busy，会把整轮对话判死（retryable=false）。故帧内用
// OpenAI 限流口径 type/code=rate_limit_error，并附 statusCode=429 与 retry_after
// 秒数；上游原文仍在 message 里原样透传，gateway_hint 保留排队位置等信息。
func writeUpstreamBusyError(w http.ResponseWriter, retryAfterSec int, msg, hint string) {
	extra := map[string]any{"statusCode": http.StatusTooManyRequests}
	if retryAfterSec > 0 {
		extra["retry_after"] = retryAfterSec
	}
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrameExtra(http.StatusTooManyRequests, "rate_limit_error", "rate_limit_error", msg, hint, extra)
		return
	}
	writeOpenAIErrorHint(w, http.StatusTooManyRequests, "upstream_busy", msg, hint)
}

// writeOpenAIQuotaError 积分耗尽专用响应：429 + type/code 同为 insufficient_quota
// （OpenAI 自身 quota 错误的字段口径，客户端按 type 或 code 任一即可识别「不是限流、
// 重试无意义」）。message 照旧装上游原文或自有文案。
func writeOpenAIQuotaError(w http.ResponseWriter, msg, hint string) {
	writeOpenAIQuotaErrorExtra(w, msg, hint, nil)
}

// writeOpenAIQuotaErrorExtra 同 writeOpenAIQuotaError，另在 error 对象里附加结构化
// 字段（reset_at / retryable）。未提交响应头写 JSON，已提交（head keepalive 已出帧）
// 写协议内错误帧——两条路径都必须带，否则客户端能不能看懂重置时刻取决于时序。
func writeOpenAIQuotaErrorExtra(w http.ResponseWriter, msg, hint string, extra map[string]any) {
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrameExtra(http.StatusTooManyRequests, "insufficient_quota", "insufficient_quota", msg, hint, extra)
		return
	}
	e := map[string]any{
		"message": msg,
		"type":    "insufficient_quota",
		"code":    "insufficient_quota",
	}
	if hint != "" {
		e["gateway_hint"] = hint
	}
	for key, v := range extra {
		if _, exists := e[key]; !exists {
			e[key] = v
		}
	}
	applyRateLimitRetryable(http.StatusTooManyRequests, e)
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": e})
}

// writeModelQuotaError 全池该模型用量配额耗尽（6004/6000）专用响应：429 + 上游业务码。
// code 用**数字**是刻意的：客户端是按数字业务码判「能不能重试」的（codebuddy CLI
// 对 429 只重试 14003/6001/6002/6005/6006 这类瞬时速率码，6004 直接在黑名单外），
// 写成 "insufficient_quota" 字符串会让它既认不出配额也认不出业务码。
// type 仍标 insufficient_quota：OpenAI 口径里这就是「别重试，去等额度」。
func writeModelQuotaError(w http.ResponseWriter, code int, msg, hint string) {
	writeModelQuotaErrorExtra(w, code, msg, hint, nil)
}

// writeModelQuotaErrorExtra 同 writeModelQuotaError，另附 reset_at 这类结构化字段。
func writeModelQuotaErrorExtra(w http.ResponseWriter, code int, msg, hint string, extra map[string]any) {
	if k, ok := w.(*sseCommitWriter); ok && k.Committed() {
		k.writeErrorFrameExtra(http.StatusTooManyRequests, "insufficient_quota", strconv.Itoa(code), msg, hint, extra)
		return
	}
	e := map[string]any{
		"message": msg,
		"type":    "insufficient_quota",
		"code":    code,
	}
	if hint != "" {
		e["gateway_hint"] = hint
	}
	for key, v := range extra {
		if _, exists := e[key]; !exists {
			e[key] = v
		}
	}
	applyRateLimitRetryable(http.StatusTooManyRequests, e)
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": e})
}

// toolNamesIfPresent 是 ToolNameAllowlist 的廉价前置闸门：body 里没有 "tool
// 或 "function 这类键前缀时不可能出现工具名，直接返回 nil（与解析结果为空的
// 语义一致）。文本里偶然出现这些词只会多解析一次，不改变结果。
func toolNamesIfPresent(body []byte) map[string]bool {
	if !bytes.Contains(body, []byte(`"tool`)) && !bytes.Contains(body, []byte(`"function`)) {
		return nil
	}
	return upstream.ToolNameAllowlist(body)
}

// toolNamesIfPresentValidated 同 toolNamesIfPresent，但要求 body 已确认是合法 JSON
// （本请求入口已通过 ChatPeek/json.Valid），跳过整包 json.Valid 的重复扫描。
func toolNamesIfPresentValidated(body []byte) map[string]bool {
	if !bytes.Contains(body, []byte(`"tool`)) && !bytes.Contains(body, []byte(`"function`)) {
		return nil
	}
	return upstream.ToolNameAllowlistValidated(body)
}

// imagePartIfPresent 是 hasImagePart 的前置闸门：hasImagePart 只认 content
// part 的 type == "image_url"，它必然以 "image_url" 子串出现；没有该子串时
// 跳过整段解析。
func imagePartIfPresent(body []byte) bool {
	return bytes.Contains(body, []byte(`"image_url"`)) && hasImagePart(body)
}

// imagePartIfPresentValidated 同 imagePartIfPresent，但要求 body 已确认是合法 JSON，
// 跳过 jsonscan 内的整包 json.Valid。
func imagePartIfPresentValidated(body []byte) bool {
	if !bytes.Contains(body, []byte(`"image_url"`)) {
		return false
	}
	if has, ok := jsonscan.HasImagePartValidated(body); ok {
		return has
	}
	return hasImagePartTree(body)
}

// estimatePromptTokens 粗估一次请求的 prompt token 数（字节/4），只用于 TPM 预扣。
// 真实值由响应 usage 校正（pool.noteTPM 的 reconcile），估偏不会长期占额度。
func estimatePromptTokens(body []byte) int64 { return int64(len(body)/4) + 1 }
