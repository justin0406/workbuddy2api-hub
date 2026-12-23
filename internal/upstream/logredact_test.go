package upstream

import (
	"strings"
	"testing"
)

// 缺省不得把原文写进日志：只留长度 + 不可逆摘要。
func TestBodyForLogRedactsByDefault(t *testing.T) {
	t.Setenv(debugUpstreamBodyEnv, "")
	raw := []byte(`{"code":6004,"msg":"用户原文：这是一段不该进日志的对话内容","requestId":"rid"}`)
	got := bodyForLog(raw, 512)
	if strings.Contains(got, "不该进日志") || strings.Contains(got, "6004") {
		t.Fatalf("缺省不得泄漏原文: %s", got)
	}
	if !strings.HasPrefix(got, "len=") || !strings.Contains(got, "sha256[:8]=") {
		t.Fatalf("应是长度 + 摘要: %s", got)
	}
	// 同一内容摘要稳定、不同内容摘要不同（可据此判断「两次失败是不是同一份」）。
	if bodyForLog(raw, 512) != got {
		t.Fatal("同一内容摘要应稳定")
	}
	if bodyForLog([]byte(`{"code":6005}`), 512) == got {
		t.Fatal("不同内容摘要应不同")
	}
	// 只摘要前 32 字节：超长 body 的尾部差异不改变摘要（长度仍不同）。
	long := append([]byte(`{"code":6004,"msg":"用户原文：这是一段不该进日志的对话内容","requestId":"rid"}`), []byte(strings.Repeat("x", 5000))...)
	if !strings.HasPrefix(bodyForLog(long, 512), "len=") {
		t.Fatal("长度必须照打")
	}
}

// 显式打开调试开关才写原文（截断到 max）。
func TestBodyForLogDebugSwitch(t *testing.T) {
	t.Setenv(debugUpstreamBodyEnv, "1")
	raw := []byte(strings.Repeat("a", 100))
	got := bodyForLog(raw, 10)
	if got != strings.Repeat("a", 10) {
		t.Fatalf("调试开关应给截断原文, got %q", got)
	}
	if s := textForLog("模型输出正文", 160); s != "模型输出正文" {
		t.Fatalf("textForLog 调试开关应给原文, got %q", s)
	}
}
