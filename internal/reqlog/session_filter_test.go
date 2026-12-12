// session_filter_test.go Filter.Session 的匹配语义（子串、大小写不敏感，与
// Account/Model 等字段同一口径）。
package reqlog

import "testing"

func TestFilterSessionMatch(t *testing.T) {
	events := []Event{
		{RequestID: "r1", Session: "s-aaaa1111"},
		{RequestID: "r2", Session: "s-aaaa1111"},
		{RequestID: "r3", Session: "s-bbbb2222"},
		{RequestID: "r4"}, // 无会话（客户端既没带头也没派生键）
	}
	hit := func(session string) []string {
		f := Filter{Session: session}
		var out []string
		for _, e := range events {
			if f.match(e) {
				out = append(out, e.RequestID)
			}
		}
		return out
	}
	if got := hit("s-aaaa1111"); len(got) != 2 {
		t.Fatalf("按会话捞应命中 2 条，得到 %v", got)
	}
	if got := hit("AAAA"); len(got) != 2 {
		t.Fatalf("大小写不敏感的子串匹配应命中 2 条，得到 %v", got)
	}
	if got := hit("s-cccc"); len(got) != 0 {
		t.Fatalf("不存在的会话不该命中，得到 %v", got)
	}
	// 空筛选 = 不过滤：无会话的事件也要留在列表里（否则面板默认视图会漏行）。
	if got := hit(""); len(got) != 4 {
		t.Fatalf("空 Session 条件应放行全部，得到 %v", got)
	}
}
