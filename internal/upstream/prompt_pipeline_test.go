package upstream

import (
	"bytes"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/prompt"
)

// WB-03 对拍：prompt 改写并入 prepareBody 单次管线后，出站字节必须与
// 「prompt.Rewrite/Append/EnsureSystemFirst 先整树往返 → PrepareBodyOpt」逐字节一致。
func TestPrepareBodyPromptTransformByteIdenticalToBodyLevel(t *testing.T) {
	bodies := []string{
		`{"model":"cn:glm-5.3","messages":[{"role":"system","content":"client sys"},{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"developer","content":"dev"},{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"system","content":"a"},{"role":"system","content":"b"},{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"system","content":"a"},{"role":"developer","content":"b"},{"role":"user","content":"hi"},{"role":"assistant","content":"yo"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:x"}}]}]}`,
		`{"model":"glm-5.3","messages":"not-an-array"}`,
		`{"model":"glm-5.3","messages":[]}`,
		`{"model":"glm-5.3"}`,
		`{"model":"cn:glm-5.3","max_tokens":10,"messages":[{"role":"user","content":"u"}],"tools":[{"type":"function","function":{"name":"f"}}]}`,
	}
	modes := []struct{ mode, text string }{
		{"custom", "网关系统提示词"},
		{"append", "网关追加提示词"},
		{"passthrough", ""},
		{"passthrough", "兜底提示词"},
		{"custom", ""},
		{"append", ""},
	}
	for _, b := range bodies {
		for _, m := range modes {
			old := []byte(b)
			switch m.mode {
			case "custom":
				old = prompt.Rewrite(old, m.text)
			case "append":
				old = prompt.Append(old, m.text)
			}
			old = prompt.EnsureSystemFirst(old, m.text)
			want := PrepareBodyOpt(old, false)

			prompt.ResetParseCount()
			ResetPrepareBodyParseCount()
			pt := PromptTransform(func(obj map[string]any) {
				prompt.ApplyOutboundObj(obj, m.mode, m.text)
			})
			got, _, _ := prepareBodyOptConsole([]byte(b), false, false, nil, nil, nil, "cn", nil, "", "", false, 0, "", "", "", false, pt)
			if !bytes.Equal(want, got) {
				t.Errorf("mode=%s text=%q body=%s\n want=%s\n  got=%s", m.mode, m.text, b, want, got)
			}
			// 合并后：prompt 包 0 次整树解析，prepareBody 仅 1 次。
			if n := prompt.ParseCount(); n != 0 {
				t.Errorf("mode=%s: prompt 包不应整树解析, ParseCount=%d", m.mode, n)
			}
			if n := PrepareBodyParseCount(); n != 1 {
				t.Errorf("mode=%s: prepareBody 应只解析 1 次, got %d", m.mode, n)
			}
		}
	}
}
