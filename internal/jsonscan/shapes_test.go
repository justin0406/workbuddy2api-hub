package jsonscan

import (
	"encoding/json"
	"reflect"
	"testing"
)

// 本文件锁死「严格形态扫描」与 encoding/json 整树解析的等价性：
// 只要扫描器返回 ok=true，它给出的判定必须与整树解析一字不差；任何拿不准的形态
// 必须返回 ok=false（由调用方回落），绝不能给出「看起来对但语义不同」的结果。

func refHasImagePart(body []byte) bool {
	var peek struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &peek) != nil {
		return false
	}
	for _, m := range peek.Messages {
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if p.Type == "image_url" {
				return true
			}
		}
	}
	return false
}

func refToolNames(body []byte) map[string]bool {
	var req struct {
		Tools []struct {
			Name     string `json:"name"`
			Function *struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		Functions []struct {
			Name string `json:"name"`
		} `json:"functions"`
		Messages []struct {
			ToolCalls []struct {
				Function *struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
			FunctionCall *struct {
				Name string `json:"name"`
			} `json:"function_call"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	names := map[string]bool{}
	for _, t := range req.Tools {
		if t.Function != nil && t.Function.Name != "" {
			names[t.Function.Name] = true
			continue
		}
		if t.Name != "" {
			names[t.Name] = true
		}
	}
	for _, f := range req.Functions {
		if f.Name != "" {
			names[f.Name] = true
		}
	}
	for _, m := range req.Messages {
		for _, tc := range m.ToolCalls {
			if tc.Function != nil && tc.Function.Name != "" {
				names[tc.Function.Name] = true
			}
		}
		if m.FunctionCall != nil && m.FunctionCall.Name != "" {
			names[m.FunctionCall.Name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

func refChatPeek(body []byte) (bool, string) {
	var peek struct {
		Stream bool   `json:"stream"`
		Model  string `json:"model"`
	}
	_ = json.Unmarshal(body, &peek)
	return peek.Stream, peek.Model
}

// 等价性判据：ok=true 时结果必须与整树解析一致。
func assertEquivalent(t *testing.T, body string) {
	t.Helper()
	b := []byte(body)

	if has, ok := HasImagePart(b); ok {
		if want := refHasImagePart(b); has != want {
			t.Errorf("HasImagePart(%s) = %v, 整树解析 = %v", body, has, want)
		}
	}
	if names, ok := ToolNames(b); ok {
		want := refToolNames(b)
		if !reflect.DeepEqual(names, want) {
			t.Errorf("ToolNames(%s) = %v, 整树解析 = %v", body, names, want)
		}
	}
	if stream, model, ok := ChatPeek(b); ok {
		wantStream, wantModel := refChatPeek(b)
		if stream != wantStream || model != wantModel {
			t.Errorf("ChatPeek(%s) = (%v,%q), 整树解析 = (%v,%q)", body, stream, model, wantStream, wantModel)
		}
	}
}

func TestStrictShapesEquivalentToTreeParse(t *testing.T) {
	bodies := []string{
		// 常规形态
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","stream":false,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`,
		`{"messages":[{"content":[{"type":"text"}]},{"content":[{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"type":"image_url"}]},{"content":"plain"}]}`,
		`{"messages":[]}`,
		`{"messages":null}`,
		`{}`,
		`{"model":null,"stream":null}`,
		`{"model":"cn:glm-5.3","stream":true,"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`,
		`{"tools":[{"name":"bare_tool"},{"function":{"name":"fn_tool"}},{"function":null,"name":"fallback"},{"function":{"name":""},"name":"bare2"}]}`,
		`{"functions":[{"name":"legacy"},{"name":""},null]}`,
		`{"messages":[{"tool_calls":[{"function":{"name":"hist_tool"}}]},{"function_call":{"name":"old_call"}}]}`,
		`{"messages":[{"tool_calls":null,"function_call":null},null]}`,
		`{"tools":null,"functions":null,"messages":null}`,
		`{"tools":[{"function":null}]}`,
		// 嵌套/转义/空白
		`{ "model" : "m" , "stream" : true , "messages" : [ { "content" : [ { "type" : "image_url" } ] } ] }`,
		`{"model":"a\"b\u4e2d","tools":[{"function":{"name":"esc\"aped"}}]}`,
		`{"tools":[{"function":{"name":""}}]}`,
		// content 形态：字符串 / null / 对象 / 数字
		`{"messages":[{"content":"str"}]}`,
		`{"messages":[{"content":null}]}`,
		`{"messages":[{"content":{"type":"image_url"}}]}`,
		`{"messages":[{"content":123}]}`,
		// content 数组里的异常元素：非对象元素 / type 非字符串 → 该消息跳过
		`{"messages":[{"content":["x",{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"type":123},{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[null,{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"type":null}]}]}`,
		`{"messages":[{"content":[{"type":"image_url","type":"text"}]}]}`,
		// 坏形态：整树解析报错
		`{"messages":"nope"}`,
		`{"messages":[1,2]}`,
		`{"messages":[{"content":[{"type":"image_url"}]},1]}`,
		`{"tools":{"name":"x"}}`,
		`{"tools":["x"]}`,
		`{"tools":[{"function":"x"}]}`,
		`{"tools":[{"name":1}]}`,
		`{"functions":[{"name":1}]}`,
		`{"messages":[{"tool_calls":"x"}]}`,
		`{"messages":[{"tool_calls":["x"]}]}`,
		`{"messages":[{"tool_calls":[{"function":1}]}]}`,
		`{"messages":[{"function_call":"x"}]}`,
		`{"stream":"yes"}`,
		`{"model":123}`,
		`not-json`,
		``,
		`null`,
		`[]`,
		`{"a":1x}`,
	}
	for _, body := range bodies {
		assertEquivalent(t, body)
	}
}

// 歧义形态（大小写变体 / 重复键 / 转义键 / 非 ASCII 键）必须 ok=false 交回落，
// 绝不能给出「看起来对但语义不同」的结果；与己无关的歧义不影响本函数（结果仍等价）。
func TestStrictShapesBailOutOnAmbiguousShapes(t *testing.T) {
	imageCases := []string{
		`{"Messages":[{"content":[{"type":"image_url"}]}]}`,
		`{"MESSAGES":[{"content":[{"TYPE":"image_url"}]}]}`,
		`{"messages":[{"Content":[{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"Type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"type":"image_url"}]},{"content":[{"type":"text"}]}],"messages":[]}`,
		`{"messages":[{"content":[{"type":"text"}],"content":[{"type":"image_url"}]}]}`,
		`{"mes\u0073ages":[{"content":[{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"t\u0079pe":"image_url"}]}]}`,
		`{"messages":[{"contènt":[{"type":"image_url"}]}]}`,
	}
	for _, body := range imageCases {
		if _, ok := HasImagePart([]byte(body)); ok {
			t.Errorf("HasImagePart 应回落（形态有歧义）: %s", body)
		}
		assertEquivalent(t, body)
	}
	toolCases := []string{
		`{"Tools":[{"function":{"name":"x"}}]}`,
		`{"tools":[{"Function":{"name":"x"}}]}`,
		`{"tools":[{"function":{"Name":"x"}}]}`,
		`{"tools":[{"name":"a","name":"b"}]}`,
		`{"tools":[{"function":{"name":"a","name":"b"}}]}`,
		`{"tools":[{"function":{"name":"a"},"function":{"name":"b"}}]}`,
		`{"messages":[{"tool_calls":[{"function":{"name":"a"}}],"tool_calls":[]}]}`,
		`{"messages":[{"function_call":{"name":"a"},"function_call":{"name":"b"}}]}`,
		`{"tools":[{"function":{"nàme":"x"}}]}`,
		`{"t\u006fols":[{"function":{"name":"x"}}]}`,
	}
	for _, body := range toolCases {
		if _, ok := ToolNames([]byte(body)); ok {
			t.Errorf("ToolNames 应回落（形态有歧义）: %s", body)
		}
		assertEquivalent(t, body)
	}
	peekCases := []string{
		`{"model":"a","model":"b"}`,
		`{"stream":true,"stream":false}`,
		`{"Model":"a"}`,
		`{"STREAM":true}`,
		`{"mod\u0065l":"a"}`,
		`{"modèle":"x"}`,
	}
	for _, body := range peekCases {
		if _, _, ok := ChatPeek([]byte(body)); ok {
			t.Errorf("ChatPeek 应回落（形态有歧义）: %s", body)
		}
		assertEquivalent(t, body)
	}
}

// 常规形态必须走快路径（ok=true），否则这次改动等于没做。
func TestStrictShapesTakeFastPath(t *testing.T) {
	img := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}],"tools":[{"type":"function","function":{"name":"read_file"}}]}`)
	if has, ok := HasImagePart(img); !ok || !has {
		t.Fatalf("HasImagePart 快路径失败: has=%v ok=%v", has, ok)
	}
	names, ok := ToolNames(img)
	if !ok || !names["read_file"] {
		t.Fatalf("ToolNames 快路径失败: names=%v ok=%v", names, ok)
	}
	stream, model, ok := ChatPeek(img)
	if !ok || !stream || model != "m" {
		t.Fatalf("ChatPeek 快路径失败: stream=%v model=%q ok=%v", stream, model, ok)
	}
	// 空名单仍返回 nil（调用方据此决定是否启用弱判定）。
	if names, ok := ToolNames([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)); !ok || names != nil {
		t.Fatalf("无工具名时应返回 (nil,true)，got (%v,%v)", names, ok)
	}
}

// 已校验入口在合法 JSON 上必须与普通入口逐项一致；跳过 json.Valid 不得改变显式
// 报错的形态（歧义/截断仍 ok=false 交回落），否则会从「回落整树」变成「误判」。
func TestValidatedEntriesMatchStrict(t *testing.T) {
	bodies := []string{
		`{"model":"m","stream":true,"messages":[{"role":"user","content":[]}]}`,
		`{}`,
		`{"messages":[{"content":[{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"type":"image_url"}]},{"content":"plain"}]}`,
		`{"model":"m","tools":[{"type":"function","function":{"name":"read_file"}}]}`,
		`{"tools":[{"name":"bare"}],"functions":[{"name":"legacy"}],"messages":[{"tool_calls":[{"function":{"name":"hist"}}]}]}`,
		// 歧义形态：两个入口都应 ok=false（已校验入口也不猜）
		`{"Messages":[{"content":[{"type":"image_url"}]}]}`,
		`{"messages":[{"content":[{"type":"image_url"}]}],"messages":[]}`,
		`{"tools":[{"Function":{"name":"x"}}]}`,
		`{"tools":[{"name":"a","name":"b"}]}`,
		// 截断/语法错误（根对象未闭合）：两者都不得 ok=true
		`{"messages":[{"content":[{"type":"image_url"}]}]`,
		`{"tools":[{"name":"a"}]`,
		`not-json`,
		``,
	}
	// 注意：Validated 入口不做 json.Valid（契约要求调用方先确认合法 JSON），像
	// `{"a":1x}` 这种「整包不合法但恰好能跳过根对象」的输入它不负责识别——这种
	// 输入必须走普通入口（json.Valid→ok=false）。
	for _, body := range bodies {
		b := []byte(body)
		wantHas, wantHasOK := HasImagePart(b)
		gotHas, gotHasOK := HasImagePartValidated(b)
		if gotHas != wantHas || gotHasOK != wantHasOK {
			t.Errorf("HasImagePartValidated(%s) = (%v,%v), HasImagePart = (%v,%v)", body, gotHas, gotHasOK, wantHas, wantHasOK)
		}
		wantNames, wantNamesOK := ToolNames(b)
		gotNames, gotNamesOK := ToolNamesValidated(b)
		if !reflect.DeepEqual(gotNames, wantNames) || gotNamesOK != wantNamesOK {
			t.Errorf("ToolNamesValidated(%s) = (%v,%v), ToolNames = (%v,%v)", body, gotNames, gotNamesOK, wantNames, wantNamesOK)
		}
	}
}
