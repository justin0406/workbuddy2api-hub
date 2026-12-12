// mcp_preflight.go MCP 调用的预检：JSON-RPC 信封与工具参数在**执行前**挡掉。
//
// 为什么要有这一层：mcpProxyCall 把工具参数原样当请求体打给 REST 入口，缺字段
// 的调用要走到选号、构造出站 body 才被上游 400 掉——一次坏调用会白占一个账号的
// 一次尝试，还留下一行 fail 台账。工具 schema 本来就写在 mcpTools() 里，用它做
// 预检是零额外维护的（不引入第二份参数表，避免两边漂移）。
//
// 刻意**不做**严格类型校验：老客户端常见把 n 写成字符串 "2"，REST 侧能接受，
// 预检若把它判死就是倒退。这里只挡「必然失败」的三种：结构不认识（未知工具）、
// 必填缺失/空串、枚举值不在表里。
package server

import (
	"bytes"
	"fmt"
	"strings"
)

// mcpRejectBatch 批量请求预检。2025-06-18 起规范已移除批量，明说「不支持」比让
// 客户端看到 Parse error 更好排查——数组解不进 mcpRequest，原本会落成 -32700
// 「Parse error: cannot unmarshal array」，看着像我们连 JSON 都解析不了。
//
// 必须在 json.Unmarshal 之前调用：一旦进了结构体解码就只剩 -32700 这一条路。
func mcpRejectBatch(raw []byte) *mcpRPCError {
	if trimmed := bytes.TrimLeft(raw, " \t\r\n"); len(trimmed) > 0 && trimmed[0] == '[' {
		return &mcpRPCError{Code: -32600, Message: "Invalid Request: 本端点不支持批量（JSON 数组）请求，请逐条发送"}
	}
	return nil
}

// mcpPreflightEnvelope JSON-RPC 信封预检（批量已由 mcpRejectBatch 在解析前拦掉）。
//
//   - method 缺失/纯空白：回 -32600 而不是 -32601「Method not found: 」，后者会
//     让客户端以为方法名写错。
//   - id 必须是 string/number/null（对象/数组是非法的），否则回 -32600 且 id 置 null。
//   - params 必须是对象（规范如此）；数组/标量回 -32602。
//
// 返回 nil = 通过。调用方负责在需要时直接回包。
func mcpPreflightEnvelope(req mcpRequest) *mcpRPCError {
	if strings.TrimSpace(req.Method) == "" {
		return &mcpRPCError{Code: -32600, Message: "Invalid Request: 缺少 method"}
	}
	if len(req.ID) > 0 && string(req.ID) != "null" {
		switch c := bytes.TrimLeft(req.ID, " \t\r\n"); {
		case len(c) > 0 && (c[0] == '{' || c[0] == '['):
			return &mcpRPCError{Code: -32600, Message: "Invalid Request: id 只能是字符串、数字或 null"}
		}
	}
	if len(req.Params) > 0 {
		if c := bytes.TrimLeft(req.Params, " \t\r\n"); len(c) > 0 && c[0] != '{' && string(c) != "null" {
			return &mcpRPCError{Code: -32602, Message: "Invalid params: params 必须是对象"}
		}
	}
	return nil
}

// mcpToolSchema 预检需要的最小 schema 视图（从 mcpTools() 的 inputSchema 里取）。
type mcpToolSchema struct {
	required []string
	enum     map[string][]string // 属性名 → 允许值（只取 type:string + enum 的属性）
}

// mcpToolPreflight 工具参数预检：未知工具、必填缺失/空串、枚举越界。
func (h *Handler) mcpToolPreflight(name string, args map[string]any) *mcpRPCError {
	schema, ok := h.mcpToolSchemas()[name]
	if !ok {
		// 未知工具：把可用工具名列出来，模型下一次调用就能自纠（不必再 tools/list）。
		return &mcpRPCError{
			Code:    -32602,
			Message: fmt.Sprintf("Invalid params: 未知工具 %q（可用：%s）", name, strings.Join(h.mcpToolNames(), ", ")),
		}
	}
	for _, field := range schema.required {
		v, present := args[field]
		if !present || v == nil {
			return &mcpRPCError{Code: -32602, Message: fmt.Sprintf("Invalid params: %s 缺少必填参数 %q", name, field)}
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			return &mcpRPCError{Code: -32602, Message: fmt.Sprintf("Invalid params: %s 的 %q 不能是空串", name, field)}
		}
	}
	for field, allowed := range schema.enum {
		v, present := args[field]
		if !present || v == nil {
			continue
		}
		s, isStr := v.(string)
		if !isStr {
			continue // 类型不对留给执行层：老客户端可能传数字，REST 侧自有口径
		}
		if !containsString(allowed, s) {
			return &mcpRPCError{
				Code:    -32602,
				Message: fmt.Sprintf("Invalid params: %s 的 %q 只能是 %s，收到 %q", name, field, strings.Join(allowed, " / "), s),
			}
		}
	}
	return nil
}

// mcpToolSchemas 从 mcpTools() 现场提取预检视图。
//
// 每次调用重建（工具表几项、字段十几个）：比维护缓存 + 失效逻辑便宜，也不可能
// 出现「schema 改了预检没跟上」。threeD 开关变化时列表本身就会变，缓存反而要
// 跟着 livecfg 走。
func (h *Handler) mcpToolSchemas() map[string]mcpToolSchema {
	out := map[string]mcpToolSchema{}
	for _, tool := range h.mcpTools() {
		name, _ := tool["name"].(string)
		if name == "" {
			continue
		}
		schema := mcpToolSchema{enum: map[string][]string{}}
		input, _ := tool["inputSchema"].(map[string]any)
		if input == nil {
			out[name] = schema
			continue
		}
		if req, ok := input["required"].([]string); ok {
			schema.required = req
		}
		props, _ := input["properties"].(map[string]any)
		for field, rawProp := range props {
			prop, _ := rawProp.(map[string]any)
			if prop == nil || prop["type"] != "string" {
				continue
			}
			if values := enumStrings(prop["enum"]); len(values) > 0 {
				schema.enum[field] = values
			}
		}
		out[name] = schema
	}
	return out
}

// enumStrings 把 schema 里的 enum 取成字符串表。非字符串枚举（数字档位等）
// 一律忽略：那类字段的取值校验留给执行层，预检只管字符串枚举。
func enumStrings(v any) []string {
	switch list := v.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// mcpToolNames 当前可用的工具名（按 mcpTools 声明顺序，供错误文案用）。
func (h *Handler) mcpToolNames() []string {
	tools := h.mcpTools()
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		if name, _ := tool["name"].(string); name != "" {
			out = append(out, name)
		}
	}
	return out
}
