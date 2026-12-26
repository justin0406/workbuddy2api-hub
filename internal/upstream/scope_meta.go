// scope_meta.go 会话头族按账号隔离（换号不沿用旧账号的会话/链路 ID）。
//
// 背景（2026-12-26 参考仓实证：yreidev #38 / jin66god v1.30.4）：官方桌面端一个会话
// 只绑定单个账号；网关账号池在 6004/限流时把同一请求换到另一个号，若新号仍沿用它
// 上一轮在旧号上用过的 X-Conversation-ID / X-Conversation-Request-ID / X-Root-Request-ID
// / X-Trace-ID / baggage / extra_vars.contextWindowId，短时间内同一组会话与链路 ID
// 出现在两个 X-User-Id 下，是明显的号池轮换特征（实测样本 21 秒后 401、refresh
// token 被吊销 12153）。故出站前按 (账号, 原值) 稳定派生每个账号自己的 ID：
//   - 同账号内多轮、重试、降级保持稳定（前缀缓存槽与后台聚合语义不变）；
//   - 换到别的账号得到该号独立的 ID（不再跨账号复用）；
//   - uid 或原值为空时原样返回（零值 meta / 面板任务不伪造）。
package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// ForAccount 返回按账号隔离后的会话头族元数据副本。
//
// 客户端给了 conversation_id / trace 的请求不能原样发给所有账号：同一会话 id 短时间
// 内出现在两个 X-User-Id 下就是号池轮换特征。CacheKeyID / Model / AgentType 原样保留
// （CacheKeyID 只用于 prompt_cache_key 的会话段，其值本身按账号哈希隔离）。
func (m ChatMeta) ForAccount(uid string) ChatMeta {
	if uid == "" {
		return m
	}
	m.ConversationID = scopedConversationID(uid, m.ConversationID)
	m.ConversationRequestID = scopedTurnID(uid, m.ConversationRequestID)
	m.RootRequestID = scopedTurnID(uid, m.RootRequestID)
	m.TraceID = scopedTraceID(uid, m.TraceID)
	return m
}

// scopedConversationID 按 (账号, 客户端会话 id) 派生该账号专属的 X-Conversation-ID：
// 同账号内稳定（多轮与重试同值），换到别的账号得到该号自己的 UUIDv7——绝不把上一
// 账号的会话 id 带给新号。
func scopedConversationID(uid, id string) string {
	if uid == "" || id == "" {
		return id
	}
	return buildTimeOrderedUUID(uid, id, "conv")
}

// scopedTurnID 同口径派生 X-Conversation-Request-ID / X-Root-Request-ID（32 hex）。
func scopedTurnID(uid, id string) string {
	if uid == "" || id == "" {
		return id
	}
	return stripDashes(buildTimeOrderedUUID(uid, id, "turn"))
}

// scopedTraceID 同口径派生 X-Trace-ID（32 hex）：入站透传的 trace 换号后不再是同一条。
func scopedTraceID(uid, id string) string {
	if uid == "" || id == "" {
		return id
	}
	sum := sha256.Sum256([]byte("wb2a:scoped-trace:" + uid + "|" + id))
	return hex.EncodeToString(sum[:16])
}

// stripDashes 去掉 UUID 连字符，得到 32 位小写 hex 形态。
func stripDashes(s string) string { return strings.ReplaceAll(s, "-", "") }
