package usage

import (
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// 同一个物理时刻，不论调用方给的是哪个时区，都必须落进同一个小时桶。
//
// 变异判据：把 Add 里的 `now = now.In(cst.Loc)` 删掉，本用例立刻红——入参若带
// UTC 时区，会生成 UTC 小时键而不是 CST（+8）小时键。
//
// 背景：读侧（Rollup / 查询）一律用 time.ParseInLocation(..., cst.Loc) 还原小时键，
// 写侧若信入参自带时区，跨日边界上就会「昨天的桶里出现今天的量」。
// 时区统一为 CST 固定区（与调度/任务历史/日志切日同口径），不再受宿主 time.Local 影响。
func TestAddNormalizesZoneBeforeBucketing(t *testing.T) {
	orig := time.Local
	// 把宿主本地时区临时钉成 UTC：即使进程跑在 UTC 主机上，分桶也必须落 CST。
	time.Local = time.UTC
	defer func() { time.Local = orig }()

	at := time.Date(2026, 12, 10, 23, 30, 0, 0, time.UTC) // UTC 23:30 == CST 次日 07:30

	r := New("")
	r.Add(at, "cn", "u1", "m1", Delta{TotalTokens: 10, HasTotal: true}, true)

	// 期望的小时键按 CST 归一后的那一刻来算（与宿主 time.Local=UTC 无关）。
	want := "h:" + at.In(cst.Loc).Format(hourLayout)
	if want != "h:2026-12-11T07" {
		t.Fatalf("测试前提有误：want=%q", want)
	}
	found := false
	for k := range r.buckets {
		if len(k) > len(want) && k[:len(want)] == want {
			found = true
		}
	}
	if !found {
		keys := make([]string, 0, len(r.buckets))
		for k := range r.buckets {
			keys = append(keys, k)
		}
		t.Fatalf("应落进 %q，实际桶键 = %v", want, keys)
	}
}
