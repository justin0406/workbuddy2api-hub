package upstream

import (
	"crypto/sha256"
	"fmt"
	"os"
)

// logredact.go 上游原文进 stdout 日志的脱敏闸门。
//
// 为什么需要：reqlog 侧（面板「请求事件日志」）已经脱敏，但 stdout 这条线没有。
// 上游 4xx 的 body 与流里的非 JSON 帧原文都可能是**模型输出或用户数据**（审核
// 拦截会把原文回显、粘帧/坏帧就是模型正文本身），整段进容器日志等于把对话内容
// 落进日志采集系统。
//
// 缺省只打「长度 + 前 32 字节的不可逆摘要」：足够判断「两次失败是不是同一份内容」
// 「内容大概多长」，但无法还原原文。排查需要原文时显式开
// WB2A_DEBUG_UPSTREAM_BODY=1（会把截断后的原文写进日志，注意日志留存）。
const debugUpstreamBodyEnv = "WB2A_DEBUG_UPSTREAM_BODY"

// debugUpstreamBody 报告是否显式打开了「上游原文进日志」。
func debugUpstreamBody() bool { return os.Getenv(debugUpstreamBodyEnv) != "" }

// bodyDigest 返回「长度 + 前 32 字节的 SHA-256 前 8 个 hex」——不可逆摘要。
func bodyDigest(raw []byte) string {
	head := raw
	if len(head) > 32 {
		head = head[:32]
	}
	sum := sha256.Sum256(head)
	return fmt.Sprintf("len=%d sha256[:8]=%x", len(raw), sum[:4])
}

// bodyForLog 给出用于日志的 body 表示：调试开关打开时是截断后的原文，否则是不可逆摘要。
func bodyForLog(raw []byte, max int) string {
	if debugUpstreamBody() {
		return truncate(string(raw), max)
	}
	return bodyDigest(raw)
}

// textForLog 同 bodyForLog，针对已经是 string 的片段（流帧原文）。
func textForLog(s string, max int) string {
	if debugUpstreamBody() {
		return truncate(s, max)
	}
	return bodyDigest([]byte(s))
}
