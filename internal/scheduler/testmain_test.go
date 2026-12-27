package scheduler

import (
	"os"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestMain 把 upstream 计费类瞬时错误的内联重试间隔（生产 2s→4s）压到 1ms：
// 补签/错误恢复用例仍走完整的「首次 + 内联重试 + 延后补签」路径，只是不等真实秒数。
func TestMain(m *testing.M) {
	restore := upstream.SetBillingRetryDelayForTest(time.Millisecond)
	code := m.Run()
	restore()
	os.Exit(code)
}
