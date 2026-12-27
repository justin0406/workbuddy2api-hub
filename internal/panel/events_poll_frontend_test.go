package panel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAppJSEventsPollDecoupled 事件页自动轮询与 5s 全局轮询解耦（15s 降频），
// 且内容签名未变时不重建事件表（保持 UI 语义：手动刷新/切页签立即加载）。
func TestAppJSEventsPollDecoupled(t *testing.T) {
	poll, err := os.ReadFile(filepath.Join("js", "polling.js"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(poll), "logTab === 'events' && Date.now() - eventsPollAt < 15000") {
		t.Error("polling.js 未对事件页轮询降频（应 15s）")
	}
	ev, err := os.ReadFile(filepath.Join("js", "events.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"eventsPollAt = Date.now();", "sig === eventsLastSig && eventsRendered"} {
		if !strings.Contains(string(ev), want) {
			t.Errorf("events.js 缺少 %q", want)
		}
	}
}
