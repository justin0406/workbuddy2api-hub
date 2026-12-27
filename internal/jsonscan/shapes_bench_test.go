package jsonscan

import (
	"encoding/json"
	"strings"
	"testing"
)

// benchShapesBody 约 300KB 的典型 agentic 请求体：长会话 + tools 声明 + 一个图片 part。
func benchShapesBody(b *testing.B) []byte {
	b.Helper()
	obj := map[string]any{
		"model":  "cn:glm-5.2",
		"stream": true,
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object"}}},
			map[string]any{"type": "function", "function": map[string]any{"name": "run_shell", "parameters": map[string]any{"type": "object"}}},
		},
		"messages": []any{
			map[string]any{"role": "system", "content": strings.Repeat("系统提示词占位。", 300)},
		},
	}
	chunk := strings.Repeat("这是一段用于填充上下文的中文内容，模拟长对话。", 20)
	for i := 0; ; i++ {
		msg := map[string]any{"role": "user", "content": chunk}
		if i == 1 {
			msg["content"] = []any{
				map[string]any{"type": "text", "text": chunk},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
			}
		}
		obj["messages"] = append(obj["messages"].([]any), msg)
		raw, err := json.Marshal(obj)
		if err != nil {
			b.Fatal(err)
		}
		if len(raw) >= 300<<10 {
			return raw
		}
	}
}

// 门禁基准：普通入口含一次整包 json.Valid，Validated 入口跳过它；两者扫描量相同。
func BenchmarkStrictShapesEntries(b *testing.B) {
	body := benchShapesBody(b)
	b.Run("ToolNames", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, ok := ToolNames(body); !ok {
				b.Fatal("应走快路径")
			}
		}
	})
	b.Run("ToolNamesValidated", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, ok := ToolNamesValidated(body); !ok {
				b.Fatal("应走快路径")
			}
		}
	})
	b.Run("HasImagePart", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if has, ok := HasImagePart(body); !ok || !has {
				b.Fatal("应走快路径并判带图")
			}
		}
	})
	b.Run("HasImagePartValidated", func(b *testing.B) {
		b.SetBytes(int64(len(body)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if has, ok := HasImagePartValidated(body); !ok || !has {
				b.Fatal("应走快路径并判带图")
			}
		}
	})
}
