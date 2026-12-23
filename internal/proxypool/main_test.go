package proxypool

import (
	"os"
	"testing"
)

// 测试用本地 httptest / health.invalid 作健康 URL：给白名单加测试豁免
// （生产不设这个环境变量）。
func TestMain(m *testing.M) {
	os.Setenv("WB2A_PROXY_HEALTH_HOSTS", "health.invalid,remote-only.invalid,127.0.0.1,localhost")
	os.Exit(m.Run())
}
