package server

import (
	"encoding/json"
	"testing"
)

// usage 转换的三个「未观测」判据。这是最容易看起来对、实际把假数据下发给客户端的一处：
// 上游给 null 时若原样透传，客户端解析 cached_tokens 直接炸；补 0 则等于把「不知道」
// 伪装成「没命中」，Codex 会据此显示「缓存全失效」。
func TestConvertUsageTreatsNullAsUnobserved(t *testing.T) {
	// 键存在、值为 nil：原实现 `v, ok := d["cached_tokens"]` 会当有效值下发。
	got := convertUsage(map[string]any{
		"prompt_tokens":         float64(10),
		"completion_tokens":     float64(2),
		"prompt_tokens_details": map[string]any{"cached_tokens": nil},
	})
	d, _ := got["input_tokens_details"].(map[string]any)
	if d == nil {
		t.Fatal("input_tokens_details 必须存在（规范字段）")
	}
	if _, has := d["cached_tokens"]; has {
		t.Fatalf("null 不该下发成 cached_tokens: %v", d)
	}
	// 字符串/负数同样按未观测处理。
	for _, bad := range []any{"8960", float64(-1)} {
		g := convertUsage(map[string]any{"prompt_tokens_details": map[string]any{"cached_tokens": bad}})
		if dd := g["input_tokens_details"].(map[string]any); len(dd) != 0 {
			t.Fatalf("%v 应视为未观测，实际 %v", bad, dd)
		}
	}
	// 顶层 token 字段同样过滤 null，但保留原值类型。
	g := convertUsage(map[string]any{"prompt_tokens": nil, "completion_tokens": 7})
	if _, has := g["input_tokens"]; has {
		t.Fatal("null 的 prompt_tokens 不该下发")
	}
	if v, ok := g["output_tokens"].(int); !ok || v != 7 {
		t.Fatalf("output_tokens 应保留 int 类型，实际 %T %v", g["output_tokens"], g["output_tokens"])
	}
}

// 平铺别名优先级：prompt_tokens_details 为 0 时退到别名；别名全无才判未观测。
func TestUsageCachedTokensFallsBackToAliases(t *testing.T) {
	for _, tc := range []struct {
		name string
		u    map[string]any
		want float64
		ok   bool
	}{
		{"details 优先", map[string]any{
			"prompt_tokens_details":   map[string]any{"cached_tokens": float64(50)},
			"prompt_cache_hit_tokens": float64(99),
		}, 50, true},
		{"details 为 0 时退别名", map[string]any{
			"prompt_tokens_details":   map[string]any{"cached_tokens": float64(0)},
			"cache_read_input_tokens": float64(77),
		}, 77, true},
		{"只有平铺 cached_tokens", map[string]any{"cached_tokens": float64(12)}, 12, true},
		{"全无", map[string]any{"prompt_tokens": float64(3)}, 0, false},
	} {
		got, ok := usageCachedTokens(tc.u)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got (%v,%v) want (%v,%v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// reasoning_tokens：规范字段必须有（默认 0），两个来源同值都认，只取正数。
func TestConvertUsageReasoningTokens(t *testing.T) {
	// 缺省：规范字段在，值为 0。
	d := convertUsage(map[string]any{"completion_tokens": float64(5)})["output_tokens_details"].(map[string]any)
	if d["reasoning_tokens"] != float64(0) {
		t.Fatalf("缺省应落 0，实际 %v", d["reasoning_tokens"])
	}
	// completion_tokens_details 优先。
	d = convertUsage(map[string]any{
		"completion_tokens_details":  map[string]any{"reasoning_tokens": float64(30)},
		"completion_thinking_tokens": float64(9),
	})["output_tokens_details"].(map[string]any)
	if d["reasoning_tokens"] != float64(30) {
		t.Fatalf("details 应优先，实际 %v", d["reasoning_tokens"])
	}
	// 退到 completion_thinking_tokens。
	d = convertUsage(map[string]any{"completion_thinking_tokens": float64(9)})["output_tokens_details"].(map[string]any)
	if d["reasoning_tokens"] != float64(9) {
		t.Fatalf("应退到 completion_thinking_tokens，实际 %v", d["reasoning_tokens"])
	}
	// 0 不算有效值（否则会把「没思考」和「没观测」混为一谈），落规范默认 0 即可。
	d = convertUsage(map[string]any{"completion_thinking_tokens": float64(0)})["output_tokens_details"].(map[string]any)
	if d["reasoning_tokens"] != float64(0) {
		t.Fatalf("0 应落默认 0，实际 %v", d["reasoning_tokens"])
	}
	// 非 reasoning 的旁路字段要一并透出（不丢上游信息）。
	d = convertUsage(map[string]any{
		"completion_tokens_details": map[string]any{"reasoning_tokens": float64(3), "audio_tokens": float64(1)},
	})["output_tokens_details"].(map[string]any)
	if d["audio_tokens"] != float64(1) {
		t.Fatalf("旁路字段丢了: %v", d)
	}
}

// 端到端：上游回 null 的 cached_tokens，/v1/responses 的 JSON 里不能出现 null。
func TestResponsesUsageNullNotSerialized(t *testing.T) {
	body := convertUsage(map[string]any{
		"prompt_tokens":         float64(10),
		"completion_tokens":     float64(2),
		"total_tokens":          float64(12),
		"prompt_tokens_details": map[string]any{"cached_tokens": nil},
	})
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	d := back["input_tokens_details"].(map[string]any)
	if v, has := d["cached_tokens"]; has {
		t.Fatalf("序列化后仍有 cached_tokens=%v（raw=%s）", v, raw)
	}
	od := back["output_tokens_details"].(map[string]any)
	if od["reasoning_tokens"] != float64(0) {
		t.Fatalf("reasoning_tokens 默认值缺失: %v", od)
	}
}
