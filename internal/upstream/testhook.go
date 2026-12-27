package upstream

import "time"

// SetBillingRetryDelayForTest 临时调整计费类瞬时错误（签到/余额等）的重试间隔基数，
// 返回恢复函数。仅供跨包测试（如 scheduler 的补签/错误恢复用例）把 2s→4s 的真实
// 等待压到毫秒级；生产路径不调用，默认值仍由 report.go 的 billingRetryDelay 决定。
func SetBillingRetryDelayForTest(d time.Duration) (restore func()) {
	old := billingRetryDelay
	billingRetryDelay = d
	return func() { billingRetryDelay = old }
}
