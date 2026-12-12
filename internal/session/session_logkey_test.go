// session_logkey_test.go 请求台账的会话归集键（session.LogKey）。
//
// 守三件事：同一场对话稳定、不同对话不同、不可逆（输入是客户端自选的任意串，
// 原样落盘等于把用户标识写进归档）。
package session

import (
	"strings"
	"testing"
)

func TestLogKeyStableAndDistinct(t *testing.T) {
	a := LogKey("conv-123")
	if a != LogKey("conv-123") {
		t.Fatal("同一会话键两次派生必须相同，否则台账收不成时间线")
	}
	if a == LogKey("conv-124") {
		t.Fatal("不同会话必须得到不同归集键")
	}
	if LogKey("  conv-123  ") != a {
		t.Fatal("首尾空白应被裁掉（与 ExtractKeyWithHeader 同口径）")
	}
	if got := LogKey(""); got != "" {
		t.Fatalf("空会话键应返回空串（omitempty 省略），得到 %q", got)
	}
}

func TestLogKeyIsOpaque(t *testing.T) {
	const raw = "user@example.com"
	key := LogKey(raw)
	if strings.Contains(key, raw) {
		t.Fatalf("归集键不能回显原值：%q", key)
	}
	if !strings.HasPrefix(key, "s-") {
		t.Fatalf("归集键应带 s- 前缀便于人眼识别，得到 %q", key)
	}
	// sha256 前 16 字节 = 32 hex 字符 + 2 字符前缀。
	if len(key) != 34 {
		t.Fatalf("归集键长度=%d want 34（s- + 32 hex）：%q", len(key), key)
	}
}
