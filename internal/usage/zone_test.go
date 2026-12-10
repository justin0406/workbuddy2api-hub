package usage

import (
	"testing"
	"time"
)

// 同一个物理时刻，不论调用方给的是哪个时区，都必须落进同一个小时桶。
//
// 变异判据：把 Add 里的 `now = now.Local()` 删掉，本用例立刻红——CST 固定区
// （UTC+8）与本地时区的小时键前缀不同，会生成两个不同的 bucket。
//
// 背景：读侧（Rollup / 查询）一律用 time.ParseInLocation(..., time.Local) 还原小时键，
// 写侧若信入参自带时区，跨日边界上就会「昨天的桶里出现今天的量」。
func TestAddNormalizesZoneBeforeBucketing(t *testing.T) {
	orig := time.Local
	// 把本地时区临时钉成 UTC，构造「调用方给 CST 时间戳、进程跑在 UTC」的错位场景。
	time.Local = time.UTC
	defer func() { time.Local = orig }()

	cst := time.FixedZone("CST", 8*3600)
	at := time.Date(2026, 12, 10, 23, 30, 0, 0, cst) // CST 23:30 == UTC 15:30

	r := New("")
	r.Add(at, "cn", "u1", "m1", Delta{TotalTokens: 10, HasTotal: true}, true)

	// 期望的小时键按**本地时区**(UTC) 归一后的那一刻来算。
	want := "h:" + at.Local().Format(hourLayout)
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
