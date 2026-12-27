package upstream

import "bytes"

// PreparedBodyMemo 请求级出站体 memo（WB-17）：同一请求内「同账号 + 同 body」的
// 重试/重开（11-128 重发、11133 偶发重试、首包卡死同号重开）复用上一次
// prepareBody + gzip 的产物，避免每次重试重跑 ~1.3–1.9ms 的整树解析/序列化与压缩。
//
// 命中条件（全部相等才复用）：uid / realm / conversationID / convReqID / traceID /
// consoleSystem，以及 body 字节逐字节相等（bytes.Equal）。换号或 body 被改写
// （降级换模型、Rescue 改写、11153 插空 assistant 等）都会 miss 并按新参重算。
//
// **非并发安全**：只服务单请求内的顺序重试；续写层构造 continueReader 时会清空
// meta.Memo，避免跨 goroutine 共享。调用方不得原地改写传入 ChatStreamContext 的
// body 切片（本仓库 handler 的 body 改写全部是返回新切片）。
type PreparedBodyMemo struct {
	valid         bool
	uid           string
	realm         string
	conversation  string
	convReqID     string
	traceID       string
	consoleSystem bool

	body      []byte
	prepared  []byte
	gzipped   []byte
	hasGzip   bool
	requested string
	effort    string
}

// hit 报告缓存是否与本次出站参数完全匹配。
func (m *PreparedBodyMemo) hit(uid, realm, conversation, convReqID, traceID string, consoleSystem bool, body []byte) bool {
	if m == nil || !m.valid {
		return false
	}
	return m.uid == uid && m.realm == realm && m.conversation == conversation &&
		m.convReqID == convReqID && m.traceID == traceID &&
		m.consoleSystem == consoleSystem && bytes.Equal(m.body, body)
}

// store 记下本次出站参数与 prepareBody/gzip 结果（只保留最近一次）。
func (m *PreparedBodyMemo) store(uid, realm, conversation, convReqID, traceID string, consoleSystem bool, body, prepared, gzipped []byte, hasGzip bool, requested, effort string) {
	m.valid = true
	m.uid, m.realm = uid, realm
	m.conversation, m.convReqID, m.traceID = conversation, convReqID, traceID
	m.consoleSystem = consoleSystem
	m.body = body
	m.prepared = prepared
	m.gzipped = gzipped
	m.hasGzip = hasGzip
	m.requested = requested
	m.effort = effort
}
