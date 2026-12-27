package proxypool

import "time"

// SetProbeTimeoutUnitForTest 临时调整探测超时的时间单位（TimeoutSeconds=1 对应的时长），
// 返回恢复函数。仅供测试把超时类用例压到毫秒级；生产路径不调用，默认仍为 1s，
// 即默认探测预算 TimeoutSeconds=30 仍是 30s（hub#63）。
func SetProbeTimeoutUnitForTest(d time.Duration) (restore func()) {
	old := probeTimeoutUnit
	probeTimeoutUnit = d
	return func() { probeTimeoutUnit = old }
}
