// mcp_preflight_test.go MCP 调用预检：JSON-RPC 信封 + 工具参数在执行前挡掉。
//
// 守四件事：
//  1. 批量请求明说不支持（不是 Parse error）；
//  2. 缺 method / id 类型非法回 -32600 且 id 置 null；
//  3. params 非对象回 -32602；
//  4. 工具参数：未知工具（带可用列表）、必填缺失、必填空串、枚举越界都在
//     打上游之前回 -32602——坏调用不该白占一次账号尝试。
package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func newPreflightHandler() *Handler {
	return NewHandler(Config{Pool: imagePool(), Upstream: (&imageFake{status: 200, body: imageOK}).client()})
}

func TestMCPPreflightEnvelope(t *testing.T) {
	h := newPreflightHandler()
	cases := []struct {
		name    string
		body    string
		wantErr float64
		wantSub string
	}{
		{"批量", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, -32600, "不支持批量"},
		{"缺 method", `{"jsonrpc":"2.0","id":1}`, -32600, "缺少 method"},
		{"method 空白", `{"jsonrpc":"2.0","id":1,"method":"   "}`, -32600, "缺少 method"},
		{"id 是对象", `{"jsonrpc":"2.0","id":{"a":1},"method":"ping"}`, -32600, "id 只能是"},
		{"id 是数组", `{"jsonrpc":"2.0","id":[1],"method":"ping"}`, -32600, "id 只能是"},
		{"params 是数组", `{"jsonrpc":"2.0","id":1,"method":"ping","params":[]}`, -32602, "params 必须是对象"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, out := mcpCall(t, h, c.body)
			if rec.Code != 200 {
				t.Fatalf("code=%d want 200（JSON-RPC 错误也走 200）", rec.Code)
			}
			errObj, _ := out["error"].(map[string]any)
			if errObj == nil {
				t.Fatalf("应回 error，得到 %v", out)
			}
			if code, _ := errObj["code"].(float64); code != c.wantErr {
				t.Fatalf("code=%v want %v（%v）", code, c.wantErr, errObj["message"])
			}
			if msg, _ := errObj["message"].(string); !strings.Contains(msg, c.wantSub) {
				t.Fatalf("message=%q 应含 %q", msg, c.wantSub)
			}
			// -32600 时 id 必须回 null：坏请求里的 id 可能是对象，回显会再次违反规范。
			if c.wantErr == -32600 && out["id"] != nil {
				t.Fatalf("-32600 的 id 应为 null，得到 %v", out["id"])
			}
		})
	}
}

func TestMCPPreflightToolArgs(t *testing.T) {
	h := newPreflightHandler()
	cases := []struct {
		name    string
		body    string
		wantSub string
	}{
		{"未知工具", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
			"未知工具"},
		{"必填缺失", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"generate_image","arguments":{"model":"cn:x"}}}`,
			`缺少必填参数 "prompt"`},
		{"必填为空串", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"generate_image","arguments":{"prompt":"   "}}}`,
			`"prompt" 不能是空串`},
		{"枚举越界", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_generation_models","arguments":{"kind":"audio"}}}`,
			"只能是 image / video"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, out := mcpCall(t, h, c.body)
			errObj, _ := out["error"].(map[string]any)
			if errObj == nil {
				t.Fatalf("应回 error，得到 %v", out)
			}
			if code, _ := errObj["code"].(float64); code != -32602 {
				t.Fatalf("code=%v want -32602", code)
			}
			msg, _ := errObj["message"].(string)
			if !strings.Contains(msg, c.wantSub) {
				t.Fatalf("message=%q 应含 %q", msg, c.wantSub)
			}
		})
	}

	// 未知工具的错误要把可用工具名列出来，模型下一次调用就能自纠。
	_, out := mcpCall(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`)
	errObj, _ := out["error"].(map[string]any)
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "generate_image") {
		t.Fatalf("错误文案应列出可用工具，得到 %q", msg)
	}
}

// 合法调用照旧放行：预检不能把正常请求挡下来。
func TestMCPPreflightAllowsValidCall(t *testing.T) {
	h := newPreflightHandler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_generation_models","arguments":{"kind":"image"}}}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("合法调用不该回 error：%s", rec.Body)
	}
}
