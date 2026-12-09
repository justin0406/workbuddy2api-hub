package server

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// holdRestorer 假身份还原器：扣留语义与 upstream.IdentityRestorer 一致（每个分片
// 末尾 hold 字节留在 carry 里，等下一片再判；Flush 一次性交还），但**不做任何替换**。
// 不替换是为了让断言可以要求「下游收到的文本与上游原文逐字节相等」，顺序与丢字
// 都会直接暴露出来。
//
// 为什么需要假实例：upstream 的规则表在包内私有，且当前表里没有可还原的规则
// （NewIdentityRestorer 直接返回 nil），不注入就测不到扣留/flush 的时序。
type holdRestorer struct {
	hold  int
	carry string
}

func (h *holdRestorer) Write(delta string) string {
	buf := h.carry + delta
	h.carry = ""
	if len(buf) <= h.hold {
		h.carry = buf
		return ""
	}
	cut := len(buf) - h.hold
	// 与真还原器一致：切点回退到 rune 起点，不把半个 UTF-8 字符下发出去。
	for cut > 0 && !utf8.RuneStart(buf[cut]) {
		cut--
	}
	if cut == 0 {
		h.carry = buf
		return ""
	}
	h.carry = buf[cut:]
	return buf[:cut]
}

func (h *holdRestorer) Flush() string {
	out := h.carry
	h.carry = ""
	return out
}

// newHoldReader 构造一个正文/思考两路都装了解扣留还原器的 reader。
func newHoldReader(hold int) *continueReader {
	return &continueReader{
		id:            "chatcmpl-x",
		acct:          &auth.Auth{UID: "u1", Nickname: "n1"},
		body:          []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`),
		restoreText:   &holdRestorer{hold: hold},
		restoreReason: &holdRestorer{hold: hold},
	}
}

// collectDownstream 按下游视角把 r.out 里的 SSE 帧按序拼回正文与思考文本。
func collectDownstream(t *testing.T, raw string) (content, reasoning string) {
	t.Helper()
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(payload), &obj) != nil {
			continue
		}
		chs, _ := obj["choices"].([]any)
		for _, c := range chs {
			cm, _ := c.(map[string]any)
			d, _ := cm["delta"].(map[string]any)
			if s, ok := d["content"].(string); ok {
				content += s
			}
			if s, ok := d["reasoning_content"].(string); ok {
				reasoning += s
			}
		}
	}
	return content, reasoning
}

func contentFrame(s string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": s}}},
	})
	return string(b)
}

func contentFinishFrame(s, fr string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": s}, "finish_reason": fr}},
	})
	return string(b)
}

func reasoningFrame(s string) string {
	b, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"reasoning_content": s}}},
	})
	return string(b)
}

// 缺陷 1：同帧带 content + finish_reason 时正文倒序。
// 扣留非空时来一帧同时带正文与终态：这一帧的正文必须先于还原器尾部下发，
// 下游收到的完整文本必须与上游原文逐字节相等且顺序正确。
func TestContinueRestoreOrderContentWithFinish(t *testing.T) {
	part1 := "第一段正文，先把尾巴扣在还原器里。"
	part2 := "第二段正文与终态同帧到达，后面还有字。"
	upstreamText := part1 + part2

	r := newHoldReader(8)
	r.frame(contentFrame(part1))
	// 前置条件：此刻 carry 非空（第一帧末尾 8 字节被扣留）。
	if hr, ok := r.restoreText.(*holdRestorer); !ok || hr.carry == "" {
		t.Fatalf("前置条件不成立：还原器应扣留了第一帧的尾部")
	}
	r.frame(contentFinishFrame(part2, "stop"))
	r.finishStream(true)

	got, _ := collectDownstream(t, string(r.out))
	if got != upstreamText {
		t.Fatalf("下游正文与上游原文不一致（顺序或丢字）\n got=%q\nwant=%q", got, upstreamText)
	}
}

// 同一判据也适用于思考通道。
func TestContinueRestoreOrderReasoningWithFinish(t *testing.T) {
	part1 := "先想一段，尾巴扣住。"
	part2 := "再想一段并同时收尾。"
	r := newHoldReader(6)
	r.frame(reasoningFrame(part1))
	r.frame(`{"choices":[{"index":0,"delta":{"reasoning_content":"` + part2 + `"},"finish_reason":"stop"}]}`)
	r.finishStream(true)

	_, gotReason := collectDownstream(t, string(r.out))
	if gotReason != part1+part2 {
		t.Fatalf("下游思考与上游原文不一致\n got=%q\nwant=%q", gotReason, part1+part2)
	}
}

// 缺陷 2a：上游 obj["error"] 帧路径漏 flush —— 扣留的尾部必须先落地。
func TestContinueRestoreFlushOnErrorFrame(t *testing.T) {
	text := "出错之前已经写出来的正文，不能丢尾巴。"
	r := newHoldReader(8)
	r.frame(contentFrame(text))
	r.frame(`{"error":{"message":"boom","code":1234}}`)

	got, _ := collectDownstream(t, string(r.out))
	if got != text {
		t.Fatalf("error 帧路径丢了扣留的尾部\n got=%q\nwant=%q", got, text)
	}
}

// 缺陷 2b：upstream.StreamErrorFrame（流内失败帧）路径漏 flush。
func TestContinueRestoreFlushOnStreamErrorFrame(t *testing.T) {
	text := "被安全策略拦之前已经写出来的正文。"
	r := newHoldReader(8)
	r.frame(contentFrame(text))
	r.frame(`{"code":1201,"msg":"blocked by policy"}`)
	if !r.errSeen {
		t.Fatalf("前置条件不成立：应识别为流内失败帧")
	}

	got, _ := collectDownstream(t, string(r.out))
	if got != text {
		t.Fatalf("流内失败帧路径丢了扣留的尾部\n got=%q\nwant=%q", got, text)
	}
}

// 缺陷 2c：finishStream() 正常收尾路径漏 flush。
func TestContinueRestoreFlushOnFinishStream(t *testing.T) {
	text := "正常收尾时也必须把扣留的尾部吐出去。"
	r := newHoldReader(8)
	r.frame(contentFrame(text))
	r.finishStream(true)

	got, _ := collectDownstream(t, string(r.out))
	if got != text {
		t.Fatalf("finishStream 收尾丢了扣留的尾部\n got=%q\nwant=%q", got, text)
	}
}

// 缺陷 3：flush 时不得把 tail 再写进 r.text / r.reason（那些字节已随原始分片累计过）。
// 流式 + 续写组合：续写请求的 assistant 前缀不得重复。
func TestContinueRestoreFlushDoesNotDoubleCount(t *testing.T) {
	part1 := "已经写出来的正文，尾巴扣在还原器里。"
	part2 := "再写一段然后收尾。"
	upstreamText := part1 + part2

	r := newHoldReader(8)
	r.frame(contentFrame(part1))
	r.frame(contentFinishFrame(part2, "length"))
	r.finishStream(true)

	if got := r.text.String(); got != upstreamText {
		t.Fatalf("r.text 累计与上游原文不一致（重复计入或丢字）\n got=%q\nwant=%q", got, upstreamText)
	}
	if got := r.reason.String(); got != "" {
		t.Fatalf("r.reason 不该有内容，got=%q", got)
	}

	// 续写请求体里的 assistant 前缀必须正好是已收到的正文，不重复。
	body, err := r.continuationBody()
	if err != nil {
		t.Fatalf("构造续写请求体失败: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("续写请求体不是合法 JSON: %v", err)
	}
	msgs, _ := obj["messages"].([]any)
	var asst string
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if role, _ := mm["role"].(string); role == "assistant" {
			asst, _ = mm["content"].(string)
		}
	}
	if asst != upstreamText {
		t.Fatalf("续写前缀重复或丢字\n got=%q\nwant=%q", asst, upstreamText)
	}
}

// 缺陷 3 的判据侧：只有 carry（尚未下发）但已收到的正文，starvedByThinking 判据仍要正确。
func TestContinueRestoreStarvedByThinkingWithCarryOnly(t *testing.T) {
	text := "全部被扣留的正文"
	r := newHoldReader(len(text) + 8) // 整段都在 carry 里，下游一个字节都没收到
	r.frame(contentFrame(text))

	if got, _ := collectDownstream(t, string(r.out)); got != "" {
		t.Fatalf("前置条件不成立：这一帧应全部扣留，got=%q", got)
	}
	if r.text.Len() != len(text) {
		t.Fatalf("r.text 应累计收到的全部字节，got=%d want=%d", r.text.Len(), len(text))
	}
	r.segCompletion, r.segThink = 100, 90
	if !r.starvedByThinking() {
		t.Fatalf("只有 carry 时 starvedByThinking 应为 true（正文已收到）")
	}

	// 收尾后长度不得因为 flush 而变长。
	r.finishStream(true)
	if r.text.Len() != len(text) {
		t.Fatalf("flush 后 r.text 长度被重复计入，got=%d want=%d", r.text.Len(), len(text))
	}

	// 对照：完全没收到正文时判据必须为 false。
	empty := newHoldReader(8)
	empty.segCompletion, empty.segThink = 100, 90
	if empty.starvedByThinking() {
		t.Fatalf("零正文时 starvedByThinking 必须为 false")
	}
}
