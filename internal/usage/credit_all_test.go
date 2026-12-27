package usage

import (
	"reflect"
	"testing"
	"time"
)

// TestCreditByModelAllMatchesSnapshot 轻量聚合与全历史 Snapshot 的 CreditByModel 必须逐行一致
// （含折叠后的日桶、多倍率行、别名归并口径）。
func TestCreditByModelAllMatchesSnapshot(t *testing.T) {
	r := New("")
	now := time.Now()
	r.Add(now, "cn", "u1", "glm-5.2", Delta{Credit: 1.5, HasCredit: true, TotalTokens: 150, HasTotal: true, ModelRate: "0.05", PromptTokens: 100, HasPromptTokens: true}, true)
	r.Add(now, "cn", "u2", "glm-5.2", Delta{Credit: 0.5, HasCredit: true, TotalTokens: 50, HasTotal: true, ModelRate: "0.05", PromptTokens: 30, HasPromptTokens: true}, true)
	r.Add(now, "global", "u1", "glm-5.2", Delta{Credit: 2, HasCredit: true, TotalTokens: 200, HasTotal: true, ModelRate: "0.5"}, true)
	// 超出小时保留期的桶 → Rollup 折叠进日桶后仍应在全历史聚合里。
	old := now.AddDate(0, 0, -100)
	r.Add(old, "cn", "u1", "glm-5.2", Delta{Credit: 3, HasCredit: true, TotalTokens: 300, HasTotal: true, ModelRate: "0.05"}, true)
	r.Rollup(now)

	got := r.CreditByModelAll()
	want := r.Snapshot(0, nil).CreditByModel
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CreditByModelAll 与 Snapshot(0,nil).CreditByModel 不一致:\ngot  %+v\nwant %+v", got, want)
	}
	if len(got) == 0 {
		t.Fatal("应有按模型积分行")
	}
	// nil recorder 安全返回 nil。
	var nilRec *Recorder
	if rows := nilRec.CreditByModelAll(); rows != nil {
		t.Fatalf("nil recorder 应返回 nil，得到 %+v", rows)
	}
}
