package upstream

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// 截断的历史 tool_calls（arguments 是非空但解析不了的半截 JSON）：上游对这类
// 历史会 400/11133。清理时要把截断的调用连同配对 tool 结果成对剔除；同一批里
// 正常的调用保留；全被剔且 assistant 没有正文时整条消息删掉，有正文则只删
// tool_calls。空 arguments（无参工具）与合法 JSON 一律原样保留。
func TestCleanupTruncatedHistoricalToolCalls(t *testing.T) {
	call := func(id, args string) map[string]any {
		return map[string]any{"id": id, "type": "function",
			"function": map[string]any{"name": "Bash", "arguments": args}}
	}
	tool := func(id, out string) map[string]any {
		return map[string]any{"role": "tool", "tool_call_id": id, "content": out}
	}
	assistant := func(content any, calls ...any) map[string]any {
		m := map[string]any{"role": "assistant", "content": content}
		if len(calls) > 0 {
			m["tool_calls"] = calls
		}
		return m
	}
	user := func(text string) map[string]any {
		return map[string]any{"role": "user", "content": text}
	}

	cases := []struct {
		name   string
		in     []any
		want   []any
		change bool
	}{
		{
			name: "混合：只剔截断调用及其结果，正常调用保留",
			in: []any{
				user("go"),
				assistant("", call("c1", `{"ok":true}`), call("c2", `{"path":"a`)),
				tool("c1", "ok1"), tool("c2", "ok2"),
				user("continue"),
			},
			want: []any{
				user("go"),
				assistant("", call("c1", `{"ok":true}`)),
				tool("c1", "ok1"),
				user("continue"),
			},
			change: true,
		},
		{
			name: "全部截断且 assistant 无正文：整条 assistant 与配对结果一并删",
			in: []any{
				user("go"),
				assistant("", call("c1", `{"path":"a`)),
				tool("c1", "ok1"),
				user("continue"),
			},
			want: []any{
				user("go"),
				user("continue"),
			},
			change: true,
		},
		{
			name: "全部截断但有正文：保留 assistant 正文，只删 tool_calls 与结果",
			in: []any{
				user("go"),
				assistant("先说明一下", call("c1", `{"path":"a`)),
				tool("c1", "ok1"),
				user("continue"),
			},
			want: []any{
				user("go"),
				assistant("先说明一下"),
				user("continue"),
			},
			change: true,
		},
		{
			name: "正文只有空白（含 text part）：视为无正文，整条删",
			in: []any{
				user("go"),
				assistant("   ", call("c1", `{"path":"a`)),
				tool("c1", "ok1"),
			},
			want:   []any{user("go")},
			change: true,
		},
		{
			name: "正文数组只有空 text part：整条删",
			in: []any{
				user("go"),
				assistant([]any{map[string]any{"type": "text", "text": " "}}, call("c1", `{"path":"a`)),
				tool("c1", "ok1"),
			},
			want:   []any{user("go")},
			change: true,
		},
		{
			name: "正文数组含非 text part（图片等）：算有正文，保留消息",
			in: []any{
				user("go"),
				assistant([]any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA"}}}, call("c1", `{"path":"a`)),
				tool("c1", "ok1"),
			},
			want: []any{
				user("go"),
				assistant([]any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA"}}}),
			},
			change: true,
		},
		{
			name: "空 arguments / 空白 / 合法 JSON：原样保留零改动",
			in: []any{
				user("go"),
				assistant("", call("c1", ""), call("c2", "  "), call("c3", `{"ok":true}`), call("c4", `[]`)),
				tool("c1", "1"), tool("c2", "2"), tool("c3", "3"), tool("c4", "4"),
			},
			want: []any{
				user("go"),
				assistant("", call("c1", ""), call("c2", "  "), call("c3", `{"ok":true}`), call("c4", `[]`)),
				tool("c1", "1"), tool("c2", "2"), tool("c3", "3"), tool("c4", "4"),
			},
			change: false,
		},
	}

	for _, tc := range cases {
		got, changed := cleanupOrphanToolCalls(tc.in)
		if changed != tc.change {
			t.Errorf("%s: changed=%v, want %v", tc.name, changed, tc.change)
		}
		if !reflect.DeepEqual(normalize(got), normalize(tc.want)) {
			gb, _ := json.Marshal(got)
			wb, _ := json.Marshal(tc.want)
			t.Errorf("%s:\n got %s\nwant %s", tc.name, gb, wb)
		}
	}
}

// 走完整出站管线（prepareBodyOpt）也确认：截断调用与其结果不会出现在发往上游的 body 里。
func TestPrepareBodyDropsTruncatedHistoricalToolCalls(t *testing.T) {
	body := `{"model":"m","messages":[` +
		`{"role":"user","content":"go"},` +
		`{"role":"assistant","content":"","tool_calls":[` +
		`{"id":"c1","type":"function","function":{"name":"Bash","arguments":"{}"}},` +
		`{"id":"c2","type":"function","function":{"name":"Bash","arguments":"{\"path\":\"a"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"ok"},` +
		`{"role":"tool","tool_call_id":"c2","content":"broken"}]}`
	out := PrepareBodyOpt([]byte(body), false)
	var obj struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("出站不是合法 JSON: %v\n%s", err, out)
	}
	var ids []string
	for _, m := range obj.Messages {
		if tcs, ok := m["tool_calls"].([]any); ok {
			for _, tci := range tcs {
				if id, _ := tci.(map[string]any)["id"].(string); id != "" {
					ids = append(ids, id)
				}
			}
		}
		if m["role"] == "tool" {
			if id, _ := m["tool_call_id"].(string); id != "" {
				ids = append(ids, "tool:"+id)
			}
		}
	}
	if got := strings.Join(ids, ","); got != "c1,tool:c1" {
		t.Fatalf("截断调用 c2 与其结果应被剔除，实际 ids=%s body=%s", got, out)
	}
}
