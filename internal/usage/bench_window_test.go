package usage

import (
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkSnapshotWindow20k 2 万桶（40 账号 × 25 模型 × 20 小时）下 SnapshotWindow(24h)
// 的聚合耗时：读侧走预聚合 summary，不逐桶重扫；含目录字节统计。
func BenchmarkSnapshotWindow20k(b *testing.B) {
	const (
		accounts = 40
		models   = 25
		hours    = 20
	)
	r := New(filepath.Join(b.TempDir(), "usage.json"))
	now := time.Now()
	base := now.Truncate(time.Hour)
	for h := 0; h < hours; h++ {
		at := base.Add(-time.Duration(h) * time.Hour)
		for a := 0; a < accounts; a++ {
			for m := 0; m < models; m++ {
				r.Add(at, "cn", "u"+itoa(a), "model-"+itoa(m), Delta{
					PromptTokens: 120, CompletionTokens: 80, HasPromptTokens: true, HasCompletion: true,
					TotalTokens: 200, HasTotal: true, HasCredit: true, Credit: 0.01, ModelRate: "1",
					LatencyMs: 800, HasLatency: true, TokensPerSecond: 40, HasTPS: true,
				}, true)
			}
		}
	}
	if got := len(r.buckets); got != accounts*models*hours {
		b.Fatalf("测试前提：桶数=%d want %d", got, accounts*models*hours)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		snap := r.SnapshotWindow(Window{Hours: 24}, nil, nil)
		if snap.Totals.Requests == 0 {
			b.Fatal("empty snapshot")
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
