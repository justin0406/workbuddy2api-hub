package session

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// 本文件对拍 WB-02 的形态扫描快路径（TurnKey / DeriveCacheKey / ExtractKey 派生）
// 与整树解析旧实现：结果必须逐字节一致，扫描器拿不准时回落且计数只增一次。

func refTurnKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var obj struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		return ""
	}
	for i := len(obj.Messages) - 1; i >= 0; i-- {
		if obj.Messages[i].Role != "user" {
			continue
		}
		sig := contentSignature(obj.Messages[i].Content)
		if sig == "" {
			return ""
		}
		return fmt.Sprintf("u%d:%s", i, sig)
	}
	return ""
}

func refDeriveCacheKey(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return ""
	}
	return deriveKey(obj)
}

func scanEquivBodies() []string {
	bodies := []string{
		// 典型派生 / 轮级
		`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"first"},{"role":"assistant","content":"a"},{"role":"user","content":"last"}]}`,
		`{"model":"glm","messages":[{"role":"user","content":"only-user"}]}`,
		`{"messages":[{"role":"user","content":"第一问"},{"role":"assistant","content":"答"},{"role":"user","content":"第二问"}]}`,
		`{"messages":[{"role":"developer","content":"dev"},{"role":"user","content":"u"}]}`,
		// 空 / null / 缺失
		`{"messages":[]}`,
		`{"messages":null}`,
		`{"model":"x"}`,
		`{}`,
		``,
		`null`,
		`[]`,
		`{broken`,
		// 最后一条 user 无内容（不往前找）
		`{"messages":[{"role":"user","content":"前面有"},{"role":"user","content":""}]}`,
		`{"messages":[{"role":"user","content":"前面有"},{"role":"user","content":null}]}`,
		`{"messages":[{"role":"user","content":"前面有"},{"role":"user"}]}`,
		// 首条 system/user 无内容时继续找下一条（deriveKey 的 `if x == ""` 语义）
		`{"messages":[{"role":"system","content":""},{"role":"system","content":"s2"},{"role":"user","content":""},{"role":"user","content":"u2"}]}`,
		`{"messages":[{"role":"system","content":null},{"role":"system","content":"s2"},{"role":"user","content":[]},{"role":"user","content":[{"type":"text","text":"u2"}]}]}`,
		// 多模态 part
		`{"messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:x"}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"  a  "},{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		`{"messages":[{"role":"user","content":[null,{"type":"text","text":"t"},{"text":"x"},{"type":"input_audio"}]}]}`,
		`{"messages":[{"role":"system","content":[{"type":"text","text":"s1"},{"type":"image_url","text":"ignored"}]},{"role":"user","content":"u"}]}`,
		`{"messages":[{"role":"user","content":123},{"role":"user","content":"ok"}]}`,
		`{"messages":[{"role":"user","content":{"a":1}},{"role":"user","content":["str",{"text":"q"}]}]}`,
		// 转义 / Unicode
		`{"messages":[{"role":"user","content":"a\"b\\c 中文 \u4e2d"}]}`,
		`{"messages":[{"role":"user","content":"<tag>&"}]}`,
		// user_id / metadata
		`{"user_id":"u1","messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`,
		`{"metadata":{"user_id":"m1"},"user_id":"u1","messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`,
		`{"metadata":{"user_id":null},"user_id":"u1","messages":[{"role":"user","content":"u"}]}`,
		`{"metadata":"not-an-object","user_id":"u1","messages":[{"role":"user","content":"u"}]}`,
		`{"metadata":{"user_id":123},"messages":[{"role":"user","content":"u"}]}`,
		// 非对象消息 / 非字符串 role / 未知角色
		`{"messages":[null,"str",123,{"role":"user","content":"u"}]}`,
		`{"messages":[{"role":123,"content":"skip"},{"role":"user","content":"u"}]}`,
		`{"messages":[{"role":"tool","content":"t"},{"role":"user","content":"u"}]}`,
		// 深层嵌套 / tools 在前
		`{"tools":[{"function":{"parameters":{"$defs":{"a":{"b":[1,2,{"c":"}"}]}}}}}],"messages":[{"role":"user","content":"u"}]}`,
		// 键顺序 / 重复未知键
		`{"extra":{"messages":"ignored"},"messages":[{"role":"user","content":"u"}],"extra2":[1,2]}`,
		// 形态歧义 → 必须回落（大小写变体 / 转义键 / 重复键 / 尾随垃圾）
		`{"Messages":[{"role":"user","content":"u"}]}`,
		`{"messages":[{"Role":"user","content":"u"}]}`,
		`{"messages":[{"role":"user","Content":"u"}]}`,
		`{"messages":[{"role":"user","content":[{"Type":"text","Text":"u"}]}]}`,
		`{"messages":[{"role":"user","content":"a"}],"messages":[{"role":"user","content":"b"}]}`,
		`{"messages":[{"role":"user","content":"u"}]} trailing`,
		`{"messages":[{"role":"user","content":"u"}]}{"x":1}`,
		`{"messages":[{"role":"user","content":{"bad":}}]}`,
	}
	// 结构化生成：多模态文本 + 非文本混合，遮盖 hasNonText TrimSpace 分支
	mk, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"user_id": "caller-9", "conversation_id": ""},
		"messages": []any{
			map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": "sys"}}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": " 问题 "},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "x"}},
			}},
			map[string]any{"role": "assistant", "content": "答"},
			map[string]any{"role": "user", "content": "最后"},
		},
	})
	bodies = append(bodies, string(mk))
	return bodies
}

func TestScanFastPathEquivalence(t *testing.T) {
	for _, b := range scanEquivBodies() {
		wantT := refTurnKey([]byte(b))
		if got := TurnKey([]byte(b)); got != wantT {
			t.Errorf("TurnKey(%s) = %q want %q", b, got, wantT)
		}
		wantE := refExtractKey([]byte(b))
		if got := ExtractKey([]byte(b)); got != wantE {
			t.Errorf("ExtractKey(%s) = %q want %q", b, got, wantE)
		}
		wantD := refDeriveCacheKey([]byte(b))
		if got := DeriveCacheKey([]byte(b)); got != wantD {
			t.Errorf("DeriveCacheKey(%s) = %q want %q", b, got, wantD)
		}
	}
}

// 规范形态走快路径：整树解析计数不增长（不再为派生键解析整棵树）。
func TestDerivedKeysNoFullParse(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"u"}]}`)
	ResetParseCount()
	_ = ExtractKey(body)
	_ = DeriveCacheKey(body)
	_ = TurnKey(body)
	if n := ParseCount(); n != 0 {
		t.Fatalf("规范形态的派生键不应做整树解析, ParseCount=%d", n)
	}

	// 歧义形态必须回落整树：结果与旧实现一致，派生路径计数增长。
	amb := []byte(`{"messages":[{"Role":"user","content":"u"}]}`)
	if got, want := TurnKey(amb), refTurnKey(amb); got != want {
		t.Fatalf("歧义形态回落结果不一致: got %q want %q", got, want)
	}
	ResetParseCount()
	if got, want := DeriveCacheKey(amb), refDeriveCacheKey(amb); got != want {
		t.Fatalf("歧义形态回落结果不一致: got %q want %q", got, want)
	}
	if n := ParseCount(); n != 1 {
		t.Fatalf("歧义形态 DeriveCacheKey 应整树解析 1 次, got %d", n)
	}
}

func benchBody(size int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"glm-5.3","messages":[{"role":"system","content":"你是助手，请简洁回答。"}`)
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, `,{"role":"%s","content":"第 %d 条历史消息 0123456789 abcdefghijklmnopqrstuvwxyz 中文"}`, map[bool]string{true: "user", false: "assistant"}[i%2 == 0], i)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

func BenchmarkTurnKeyLarge(b *testing.B) {
	body := benchBody(300 << 10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if TurnKey(body) == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkTurnKeyRefLarge(b *testing.B) {
	body := benchBody(300 << 10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if refTurnKey(body) == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkDeriveCacheKeyLarge(b *testing.B) {
	body := benchBody(300 << 10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if DeriveCacheKey(body) == "" {
			b.Fatal("empty")
		}
	}
}

func BenchmarkDeriveCacheKeyRefLarge(b *testing.B) {
	body := benchBody(300 << 10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if refDeriveCacheKey(body) == "" {
			b.Fatal("empty")
		}
	}
}
