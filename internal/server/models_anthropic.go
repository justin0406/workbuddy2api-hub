package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// anthropicAuthKey 标记「本次请求用 x-api-key 认证」。
//
// /v1/models 是双协议共用端点，返回形状必须跟着调用方走：Anthropic SDK 只认
// {data:[{type,id,display_name,created_at}],has_more,first_id,last_id}，OpenAI 系
// 只认 {object:"list",data:[...]}。x-api-key 在 withDualAuth 里会被提升成
// Authorization，提升后就分不出原始凭据了，所以在那一步把协议记进 context。
type anthropicAuthKey struct{}

// wantsAnthropicShape 请求方是否要 Anthropic 形状的模型列表。
//
// 判据与 withDualAuth 的错误形状判据一致：显式带 anthropic-version，或用
// x-api-key 认证。两个都不带的 OpenAI 系客户端继续拿原来的形状。
func wantsAnthropicShape(r *http.Request) bool {
	if r.Header.Get("anthropic-version") != "" {
		return true
	}
	v, _ := r.Context().Value(anthropicAuthKey{}).(bool)
	return v
}

// anthropicModelList 把 OpenAI 形状的条目投影成 Anthropic 的 ModelInfo 形状。
//
// 只映射四件套（type/id/display_name/created_at）：Anthropic 的 SDK 用
// display_name 做下拉展示、created_at 做「新模型」标记，其余字段（context_length、
// reasoning_supported_efforts 等）OpenAI 侧才有人读，混进来只是噪音。
//
// 分页按 Anthropic 文档实现 after_id + limit（before_id 忽略：客户端拿到的
// first_id/last_id 已经能走到整表）。模型表通常十几条，不做游标表。
func anthropicModelList(entries []map[string]any, r *http.Request) map[string]any {
	afterID := strings.TrimSpace(r.URL.Query().Get("after_id"))
	limit := -1
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	start := 0
	if afterID != "" {
		for i, e := range entries {
			if asString(e["id"]) == afterID {
				start = i + 1
				break
			}
		}
	}
	rest := entries[start:]
	hasMore := false
	if limit >= 0 && len(rest) > limit {
		rest, hasMore = rest[:limit], true
	}
	data := make([]map[string]any, 0, len(rest))
	for _, e := range rest {
		id := asString(e["id"])
		name := asString(e["name"])
		if name == "" {
			name = id
		}
		data = append(data, map[string]any{
			"type":         "model",
			"id":           id,
			"display_name": name,
			"created_at":   anthropicModelCreatedAt(e["created"]),
		})
	}
	out := map[string]any{
		"data":     data,
		"has_more": hasMore,
	}
	if len(data) > 0 {
		out["first_id"] = data[0]["id"]
		out["last_id"] = data[len(data)-1]["id"]
	} else {
		out["first_id"] = nil
		out["last_id"] = nil
	}
	return out
}

// anthropicModelCreatedAt 把 OpenAI 的 created（unix 秒）转成 Anthropic 的
// RFC3339 时间串。缺值/类型不认识时用包内固定基准时间——Anthropic 的
// created_at 必填，返回 null 会让严格的反序列化直接报错。
func anthropicModelCreatedAt(v any) string {
	var sec int64
	switch n := v.(type) {
	case int:
		sec = int64(n)
	case int64:
		sec = n
	case float64:
		sec = int64(n)
	}
	if sec <= 0 {
		sec = 1753600000 // 与 modelList 里的兜底一致
	}
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}
