package jsonscan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// scanAllBodies 覆盖 scan_all 与单项入口对拍所需的边界形态（与 shapes_test /
// session_scan 对拍语料同源：规范形态 + 空/null/缺失 + 转义/Unicode + 多模态 +
// 大小写变体/转义键/重复键/尾随垃圾/坏 JSON）。
func scanAllBodies() []string {
	return []string{
		`{"model":"cn:glm-5.2","stream":true,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"first"},{"role":"assistant","content":"a"},{"role":"user","content":"last"}]}`,
		`{"model":"glm","stream":false,"messages":[{"role":"user","content":"only-user"}]}`,
		`{"messages":[{"role":"user","content":"第一问"},{"role":"assistant","content":"答"},{"role":"user","content":"第二问"}]}`,
		`{"messages":[{"role":"developer","content":"dev"},{"role":"user","content":"u"}]}`,
		`{"messages":[]}`,
		`{"messages":null}`,
		`{"stream":null,"model":null,"messages":[]}`,
		`{"model":"x"}`,
		`{}`,
		``,
		`null`,
		`[]`,
		`{broken`,
		`{"model":123}`,
		`{"stream":"yes"}`,
		`{"model":"a","model":"b"}`,
		`{"stream":true,"stream":false}`,
		`{"messages":[{"role":"user","content":"前面有"},{"role":"user","content":""}]}`,
		`{"messages":[{"role":"user","content":"前面有"},{"role":"user","content":null}]}`,
		`{"messages":[{"role":"user","content":"前面有"},{"role":"user"}]}`,
		`{"messages":[{"role":"system","content":""},{"role":"system","content":"s2"},{"role":"user","content":""},{"role":"user","content":"u2"}]}`,
		`{"messages":[{"role":"system","content":null},{"role":"system","content":"s2"},{"role":"user","content":[]},{"role":"user","content":[{"type":"text","text":"u2"}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:x"}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"  a  "},{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		`{"messages":[{"role":"user","content":[null,{"type":"text","text":"t"},{"text":"x"},{"type":"input_audio"}]}]}`,
		`{"messages":[{"role":"system","content":[{"type":"text","text":"s1"},{"type":"image_url","text":"ignored"}]},{"role":"user","content":"u"}]}`,
		`{"messages":[{"role":"user","content":123},{"role":"user","content":"ok"}]}`,
		`{"messages":[{"role":"user","content":{"a":1}},{"role":"user","content":["str",{"text":"q"}]}]}`,
		`{"messages":[{"role":"user","content":"a\"b\\c 中文 \u4e2d"}]}`,
		`{"messages":[{"role":"user","content":"<tag>&"}]}`,
		`{"user_id":"u1","messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`,
		`{"metadata":{"user_id":"m1"},"user_id":"u1","messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`,
		`{"metadata":{"user_id":null},"user_id":"u1","messages":[{"role":"user","content":"u"}]}`,
		`{"metadata":"not-an-object","user_id":"u1","messages":[{"role":"user","content":"u"}]}`,
		`{"metadata":{"user_id":123},"messages":[{"role":"user","content":"u"}]}`,
		`{"metadata":{"conversation_id":"c1","conversationId":"c2"},"conversation_id":"t1","conversationId":"t2","prompt_cache_key":"p1","user_id":"u1"}`,
		`{"metadata":{"conversation_id":null,"conversationId":"c2"},"conversation_id":123,"prompt_cache_key":"p1"}`,
		`{"metadata":{"conversation_id":"c1","conversation_id":"c2"},"conversation_id":"t1","conversation_id":"t2"}`,
		`{"metadata":null,"conversation_id":"t1"}`,
		`{"messages":[null,"str",123,{"role":"user","content":"u"}]}`,
		`{"messages":[{"role":123,"content":"skip"},{"role":"user","content":"u"}]}`,
		`{"messages":[{"role":"tool","content":"t"},{"role":"user","content":"u"}]}`,
		`{"messages":[{"role":null,"content":"x"},{"role":"user","content":"u"}]}`,
		`{"tools":[{"function":{"parameters":{"$defs":{"a":{"b":[1,2,{"c":"}"}]}}}}}],"messages":[{"role":"user","content":"u"}]}`,
		`{"extra":{"messages":"ignored"},"messages":[{"role":"user","content":"u"}],"extra2":[1,2]}`,
		// 形态歧义（单项入口各自可能回落）
		`{"Messages":[{"role":"user","content":"u"}]}`,
		`{"messages":[{"Role":"user","content":"u"}]}`,
		`{"messages":[{"role":"user","Content":"u"}]}`,
		`{"messages":[{"role":"user","content":[{"Type":"text","Text":"u"}]}]}`,
		`{"messages":[{"role":"user","content":"a"}],"messages":[{"role":"user","content":"b"}]}`,
		`{"messages":[{"role":"user","content":"u"}]} trailing`,
		`{"messages":[{"role":"user","content":"u"}]}{"x":1}`,
		`{"messages":[{"role":"user","content":{"bad":}}]}`,
		`{"中文键":"x","model":"m","stream":true,"messages":[{"role":"user","content":"u"}]}`,
		`{"mod\u0065l":"m","stream":true,"messages":[{"role":"user","content":"u"}]}`,
		`{"metadata":{"conversation_id":"c1"},"metadata":{"conversation_id":"c2"}}`,
		`{"metadata":{"user_id":"a","user_id":"b"}}`,
		`{"user_id":"a","user_id":"b","messages":[{"role":"user","content":"u"}]}`,
		// 结构化生成：多模态 + system/first user
		func() string {
			raw, _ := json.Marshal(map[string]any{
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
			return string(raw)
		}(),
	}
}

// 规范形态必须全部走 ScanAll 快路径（各 ok 标志为 true）。
func TestScanAllCanonicalFastPath(t *testing.T) {
	canonical := []string{
		`{"model":"cn:glm-5.2","stream":true,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"first"},{"role":"assistant","content":"a"},{"role":"user","content":"last"}]}`,
		`{"messages":[]}`,
		`{"metadata":{"conversation_id":"c1","user_id":"u1"},"conversation_id":"t1","prompt_cache_key":"p1","messages":[]}`,
	}
	for _, b := range canonical {
		sc := ScanAll([]byte(b))
		if !sc.Valid || !sc.PeekOK || !sc.LookupOK || !sc.MsgCountOK || !sc.LastUserOK || !sc.DeriveOK {
			t.Errorf("canonical body 应全部走快路径: %s\n got %+v", b, sc)
		}
	}
	// 无 messages 键的 body：MsgCountOK 本就应为 false（CountMessages 语义），其余字段可用。
	if sc := ScanAll([]byte(`{}`)); !sc.Valid || !sc.PeekOK || !sc.LookupOK || sc.MsgCountOK || !sc.LastUserOK || !sc.DeriveOK {
		t.Errorf("{} 字段语义异常: %+v", sc)
	}
}

// 与单项入口逐项对拍：ScanAll 声明 ok 的字段必须与单项入口一致；ok=false 时调用方
// 回落单项入口/整树解析（不在此断言结果，单项入口自身已有整树对拍）。
func TestScanAllMatchesStrictEntries(t *testing.T) {
	q := Query{
		Top:        []string{"conversation_id", "conversationId", "prompt_cache_key", "user_id"},
		Nested:     "metadata",
		NestedKeys: []string{"conversation_id", "conversationId", "user_id"},
	}
	for _, b := range scanAllBodies() {
		body := []byte(b)
		sc := ScanAll(body)
		if wantValid := json.Valid(body); sc.Valid != wantValid {
			t.Errorf("Valid(%q) = %v want %v", b, sc.Valid, wantValid)
		}
		if !sc.Valid {
			continue
		}
		if sc.PeekOK {
			st, model, ok := ChatPeek(body)
			if !ok || st != sc.Stream || model != sc.Model {
				t.Errorf("Peek(%q): scan=(%v,%q) single=(%v,%q,%v)", b, sc.Stream, sc.Model, st, model, ok)
			}
		}
		if sc.LookupOK {
			res := Lookup(body, q)
			if !res.Ok {
				t.Errorf("Lookup(%q) 应 ok", b)
			} else {
				for _, k := range q.Top {
					if sc.Top[k] != res.Top[k] {
						t.Errorf("Lookup top %q(%q): scan=%q single=%q", b, k, sc.Top[k], res.Top[k])
					}
				}
				for _, k := range q.NestedKeys {
					if sc.Nested[k] != res.Nested[k] {
						t.Errorf("Lookup nested %q(%q): scan=%q single=%q", b, k, sc.Nested[k], res.Nested[k])
					}
				}
			}
		}
		if sc.MsgCountOK {
			n, ok := CountMessages(body, 0)
			if !ok || n != sc.MsgCount {
				t.Errorf("MsgCount(%q): scan=(%d) single=(%d,%v)", b, sc.MsgCount, n, ok)
			}
		}
		if sc.FirstRoleOK {
			role, ok := FirstMessageRole(body)
			if !ok || role != sc.FirstRole {
				t.Errorf("FirstRole(%q): scan=%q single=(%q,%v)", b, sc.FirstRole, role, ok)
			}
		}
		if sc.LastUserOK {
			idx, raw, ok := LastUserMessage(body)
			if !ok || idx != sc.LastUserIdx || !bytes.Equal(raw, sc.LastUserContent) {
				t.Errorf("LastUser(%q): scan=(%d,%q) single=(%d,%q,%v)", b, sc.LastUserIdx, sc.LastUserContent, idx, raw, ok)
			}
		}
		if sc.DeriveOK {
			sys, sig, caller, ok := DeriveInput(body)
			if !ok || sys != sc.SystemText || sig != sc.FirstUserSig || caller != sc.CallerID {
				t.Errorf("Derive(%q): scan=(%q,%q,%q) single=(%q,%q,%q,%v)", b, sc.SystemText, sc.FirstUserSig, sc.CallerID, sys, sig, caller, ok)
			}
		}
	}
}

// 大 body（多轮消息，含中文）对拍 + 基准。
func scanAllLargeBody(size int) []byte {
	var sb strings.Builder
	sb.WriteString(`{"model":"cn:glm-5.2","stream":true,"messages":[{"role":"system","content":"` +
		strings.Repeat("系统提示词占位。", 400) + `"}`)
	chunk := strings.Repeat("这是一段用于填充上下文的中文内容，模拟长对话。", 20)
	for i := 0; sb.Len() < size; i++ {
		fmt.Fprintf(&sb, `,{"role":"%s","content":"%s"}`, map[bool]string{true: "user", false: "assistant"}[i%2 == 0], chunk)
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}

func TestScanAllLargeBodyParity(t *testing.T) {
	body := scanAllLargeBody(300 << 10)
	sc := ScanAll(body)
	if !sc.Valid || !sc.PeekOK || !sc.LookupOK || !sc.MsgCountOK || !sc.LastUserOK || !sc.DeriveOK {
		t.Fatalf("large body 应全部走快路径: %+v", sc)
	}
	if !sc.Stream || sc.Model != "cn:glm-5.2" {
		t.Fatalf("peek mismatch: %v %q", sc.Stream, sc.Model)
	}
	n, _ := CountMessages(body, 0)
	if n != sc.MsgCount {
		t.Fatalf("count mismatch: %d vs %d", sc.MsgCount, n)
	}
	idx, raw, ok := LastUserMessage(body)
	if !ok || idx != sc.LastUserIdx || !bytes.Equal(raw, sc.LastUserContent) {
		t.Fatalf("last user mismatch")
	}
	sys, sig, caller, ok := DeriveInput(body)
	if !ok || sys != sc.SystemText || sig != sc.FirstUserSig || caller != sc.CallerID {
		t.Fatalf("derive mismatch")
	}
}

func BenchmarkScanAll300K(b *testing.B) {
	body := scanAllLargeBody(300 << 10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sc := ScanAll(body)
		if !sc.Valid || !sc.PeekOK || !sc.LastUserOK {
			b.Fatal("bad")
		}
	}
}

func BenchmarkIndividualScans300K(b *testing.B) {
	body := scanAllLargeBody(300 << 10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _, _ = ChatPeek(body)
		_ = Lookup(body, Query{Top: []string{"conversation_id", "conversationId", "prompt_cache_key", "user_id"}, Nested: "metadata", NestedKeys: []string{"conversation_id", "conversationId", "user_id"}})
		_, _ = CountMessages(body, 0)
		_, _, _ = LastUserMessage(body)
		_, _, _, _ = DeriveInput(body)
	}
}
