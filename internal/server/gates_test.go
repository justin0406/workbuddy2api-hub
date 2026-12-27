package server

import (
	"reflect"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// 闸门只允许产生「假阳性」（多解析一次）；结果必须与无条件解析逐项相等。
func TestToolNamesGateEquivalence(t *testing.T) {
	bodies := []string{
		`{"model":"m","messages":[]}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","tools":[{"type":"function","function":{"name":"read_file"}}]}`,
		`{"model":"m","tools":[{"name":"flat_name"}]}`,
		`{"model":"m","messages":[{"role":"assistant","tool_calls":[{"function":{"name":"bash"}}]}]}`,
		`{"model":"m","messages":[{"role":"assistant","function_call":{"name":"legacy"}}]}`,
		`{"model":"m","functions":[{"name":"legacy_fn"}]}`,
		`{"model":"m","tool_choice":"auto","messages":[]}`,
		`{"model":"m","messages":[{"role":"user","content":"mention tool in text"}]}`,
		`not json`,
		``,
	}
	for _, body := range bodies {
		want := upstream.ToolNameAllowlist([]byte(body))
		got := toolNamesIfPresent([]byte(body))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("gate mismatch for %s: got=%v want=%v", body, got, want)
		}
	}
}

func TestImagePartGateEquivalence(t *testing.T) {
	bodies := []string{
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/1.png"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":"https://x/1.png"}]}]}`,
		// 非 content part 里出现 image_url 键：闸门假阳性，结果仍须一致（false）。
		`{"model":"m","metadata":{"image_url":"https://x/1.png"},"messages":[]}`,
		`not json`,
		``,
	}
	for _, body := range bodies {
		want := hasImagePart([]byte(body))
		got := imagePartIfPresent([]byte(body))
		if got != want {
			t.Errorf("gate mismatch for %s: got=%v want=%v", body, got, want)
		}
		wantValidated := hasImagePart([]byte(body))
		if got := imagePartIfPresentValidated([]byte(body)); got != wantValidated {
			t.Errorf("validated gate mismatch for %s: got=%v want=%v", body, got, wantValidated)
		}
	}
}

// 已校验闸门只在入口刚过 ChatPeek/json.Valid 后使用：合法 JSON 上与普通闸门同口径。
func TestValidatedGatesOnValidBodies(t *testing.T) {
	bodies := []string{
		`{"model":"m","messages":[]}`,
		`{"model":"m","tools":[{"type":"function","function":{"name":"read_file"}}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/1.png"}}]}]}`,
	}
	for _, body := range bodies {
		wantTools := toolNamesIfPresent([]byte(body))
		if got := toolNamesIfPresentValidated([]byte(body)); !reflect.DeepEqual(got, wantTools) {
			t.Errorf("validated tool gate mismatch for %s: got=%v want=%v", body, got, wantTools)
		}
		wantImg := imagePartIfPresent([]byte(body))
		if got := imagePartIfPresentValidated([]byte(body)); got != wantImg {
			t.Errorf("validated image gate mismatch for %s: got=%v want=%v", body, got, wantImg)
		}
	}
}
