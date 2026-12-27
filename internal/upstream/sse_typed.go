package upstream

// sse_typed.go 流式帧的 typed struct 解码（WB-04 第 1 步）。
//
// 旧路径把每一帧 Unmarshal 成 map[string]any（顶层 + choices + 每 choice + delta 多层
// map/[]any），normalizeFrame 再把白名单字段拷贝进新 map，最后 json.Marshal(map) 按
// 字典序反射输出。长流 1.4 万帧里 99% 是「只有 content/reasoning 增量」的简单帧，
// 走 map 路径每帧 ~70 次分配。
//
// 这里给简单内容帧提供 typed 直通：
//   - typed 解码一次（只保留白名单字段；choices 用 []*choice，null 元素按旧语义跳过）；
//   - 输出结构体字段按旧 map marshal 的字典序排列，json.Marshal 出来的字节与旧路径
//     逐字节一致（usage 恒输出 null、空 choices 补占位 choice、id/object 缺省兜底）；
//   - 含 usage / tool_calls / function_call / 非空 finish_reason / error 的复杂帧
//     仍回落旧 map 路径（tool_calls 的 id/name 收敛、usage 别名归一等逻辑原样保留），
//     仅极少数尾帧付旧成本，出站语义零变化。

import (
	"bytes"
	"encoding/json"
)

type streamFrameT struct {
	ID                json.RawMessage   `json:"id"`
	Object            json.RawMessage   `json:"object"`
	Created           json.RawMessage   `json:"created"`
	Model             json.RawMessage   `json:"model"`
	SystemFingerprint json.RawMessage   `json:"system_fingerprint"`
	ServiceTier       json.RawMessage   `json:"service_tier"`
	Choices           *[]*streamChoiceT `json:"choices"`
	Usage             json.RawMessage   `json:"usage"`
	Error             json.RawMessage   `json:"error"`
}

type streamChoiceT struct {
	Index        json.RawMessage `json:"index"`
	Delta        *streamDeltaT   `json:"delta"`
	FinishReason json.RawMessage `json:"finish_reason"`
}

type streamDeltaT struct {
	Role             string          `json:"role"`
	Content          string          `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	Refusal          string          `json:"refusal"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
	FunctionCall     json.RawMessage `json:"function_call"`
}

// 输出结构体：字段顺序严格按旧 map marshal 的字典序排列，保证出站字节有序一致。
type outFrameT struct {
	Choices           []outChoiceT    `json:"choices"`
	Created           json.RawMessage `json:"created,omitempty"`
	ID                json.RawMessage `json:"id"`
	Model             json.RawMessage `json:"model,omitempty"`
	Object            json.RawMessage `json:"object"`
	ServiceTier       json.RawMessage `json:"service_tier,omitempty"`
	SystemFingerprint json.RawMessage `json:"system_fingerprint,omitempty"`
	Usage             json.RawMessage `json:"usage"`
}

type outChoiceT struct {
	Delta        outDeltaT       `json:"delta"`
	FinishReason json.RawMessage `json:"finish_reason,omitempty"`
	Index        json.RawMessage `json:"index,omitempty"`
}

type outDeltaT struct {
	Content          string          `json:"content,omitempty"`
	FunctionCall     json.RawMessage `json:"function_call,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	Refusal          string          `json:"refusal,omitempty"`
	Role             string          `json:"role,omitempty"`
	ToolCalls        json.RawMessage `json:"tool_calls,omitempty"`
}

var (
	rawNullJSON   = json.RawMessage("null")
	rawDefaultID  = json.RawMessage(`"chatcmpl-wb2api"`)
	rawDefaultObj = json.RawMessage(`"chat.completion.chunk"`)
	rawZeroIndex  = json.RawMessage(`0`)
)

// rawNonNil 报告 RawMessage 是否对应一个存在且非 null 的字段值。
func rawNonNil(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(raw, rawNullJSON)
}

// decodeStreamFrameT 把 payload 解码成 typed 帧。失败（非法 JSON / choices 非数组 /
// 字段类型与结构体不符）返回 ok=false，调用方回落旧 map 路径（含粘帧拆分/非 JSON 降级）。
func decodeStreamFrameT(payload string) (*streamFrameT, bool) {
	var t streamFrameT
	if err := json.Unmarshal([]byte(payload), &t); err != nil {
		return nil, false
	}
	return &t, true
}

// rawJSONString 取 RawMessage 的字符串值；非字符串/null/缺失返回 ""。
func rawJSONString(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// quoteJSONString 把字符串编码成 JSON 字面量（与 encoding/json 同转义）。
func quoteJSONString(s string) json.RawMessage {
	b, err := json.Marshal(s)
	if err != nil {
		return rawDefaultID
	}
	return b
}

// fastEligible 报告该帧能否走 typed 直通：仅「choices 数组 + 纯文本/推理增量」帧；
// error / usage / tool_calls / function_call / 非空 finish_reason / 空 choices 均回落 map。
func (t *streamFrameT) fastEligible() bool {
	if len(t.Error) > 0 {
		return false
	}
	if t.Choices == nil {
		return false // choices 缺失/null/非数组：旧路径决定是否原样/错误帧
	}
	if rawNonNil(t.Usage) {
		return false // usage 帧（含 cache 别名归一）走旧路径
	}
	for _, c := range *t.Choices {
		if c == nil {
			continue
		}
		if len(c.FinishReason) > 0 && rawJSONString(c.FinishReason) != "" {
			return false // 终态帧交给旧路径做 repair 改写/暂扣
		}
		if c.Delta == nil {
			continue
		}
		if rawNonNil(c.Delta.ToolCalls) {
			var tcs []json.RawMessage
			if json.Unmarshal(c.Delta.ToolCalls, &tcs) != nil || len(tcs) > 0 {
				return false
			}
		}
		if rawNonNil(c.Delta.FunctionCall) {
			return false
		}
	}
	return true
}

// marshalNormalized 按旧 normalizeFrame 的白名单口径序列化；idRaw 为已经过 id 续传
// 规则修正的 id 值，echoModelRaw 非空时覆写 model，mod 为 repair 改写后的 content
// （key 为 Choices 下标；缺失表示未改动）。
func (t *streamFrameT) marshalNormalized(idRaw, echoModelRaw json.RawMessage, mod map[int]string) ([]byte, error) {
	var out outFrameT
	out.ID = idRaw
	if !rawNonNil(out.ID) {
		out.ID = rawDefaultID
	}
	out.Object = t.Object
	if !rawNonNil(out.Object) {
		out.Object = rawDefaultObj
	}
	if len(echoModelRaw) > 0 {
		out.Model = echoModelRaw
	} else if rawNonNil(t.Model) {
		out.Model = t.Model
	}
	if rawNonNil(t.Created) {
		out.Created = t.Created
	}
	if rawNonNil(t.ServiceTier) {
		out.ServiceTier = t.ServiceTier
	}
	if rawNonNil(t.SystemFingerprint) {
		out.SystemFingerprint = t.SystemFingerprint
	}
	// usage：fastEligible 已排除非 null usage，这里恒为 null。
	out.Usage = nil

	n := 0
	if t.Choices != nil {
		for _, c := range *t.Choices {
			if c != nil {
				n++
			}
		}
	}
	out.Choices = make([]outChoiceT, 0, n+1)
	for i, c := range *t.Choices {
		if c == nil {
			continue
		}
		var oc outChoiceT
		if len(c.Index) > 0 {
			oc.Index = c.Index
		}
		if c.Delta != nil {
			d := c.Delta
			content := d.Content
			if mod != nil {
				if v, changed := mod[i]; changed {
					content = v
				}
			}
			oc.Delta = outDeltaT{
				Content:          content,
				ReasoningContent: d.ReasoningContent,
				Refusal:          d.Refusal,
				Role:             d.Role,
			}
		}
		// 旧 normalizeFrame：finish_reason 仅保留非空字符串，否则输出 null。
		if fr := rawJSONString(c.FinishReason); fr != "" {
			oc.FinishReason = quoteJSONString(fr)
		} else {
			oc.FinishReason = rawNullJSON
		}
		out.Choices = append(out.Choices, oc)
	}
	if len(out.Choices) == 0 {
		// 空 choices 帧按规范补一个空 delta 占位 choice（无 finish_reason 键）。
		out.Choices = append(out.Choices, outChoiceT{Delta: outDeltaT{}, Index: rawZeroIndex})
	}
	return json.Marshal(&out)
}

// toMap 仅在 repair 命中标记（需要生成额外 tool_calls 帧）时使用：把 typed 帧还原成
// 旧 map 路径可继续处理的等价对象（仅含快路径已确认的字段）。
func (t *streamFrameT) toMap(mod map[int]string) map[string]any {
	obj := map[string]any{}
	put := func(k string, raw json.RawMessage) {
		if !rawNonNil(raw) {
			return
		}
		var v any
		if json.Unmarshal(raw, &v) == nil {
			obj[k] = v
		}
	}
	put("id", t.ID)
	put("object", t.Object)
	put("created", t.Created)
	put("model", t.Model)
	put("system_fingerprint", t.SystemFingerprint)
	put("service_tier", t.ServiceTier)
	if t.Choices != nil {
		chs := make([]any, 0, len(*t.Choices))
		for i, c := range *t.Choices {
			if c == nil {
				continue
			}
			cm := map[string]any{}
			if len(c.Index) > 0 {
				var v any
				if json.Unmarshal(c.Index, &v) == nil {
					cm["index"] = v
				}
			}
			dm := map[string]any{}
			if c.Delta != nil {
				d := c.Delta
				content := d.Content
				if mod != nil {
					if v, changed := mod[i]; changed {
						content = v
					}
				}
				if d.Role != "" {
					dm["role"] = d.Role
				}
				if content != "" {
					dm["content"] = content
				}
				if d.ReasoningContent != "" {
					dm["reasoning_content"] = d.ReasoningContent
				}
				if d.Refusal != "" {
					dm["refusal"] = d.Refusal
				}
			}
			cm["delta"] = dm
			chs = append(chs, cm)
		}
		obj["choices"] = chs
	}
	return obj
}
