package main

import "testing"

// TestInsecureKeyWarning 空 api_key（完全不鉴权）与样例占位符 test_key 叠加
// 非回环监听时的启动告警；强 key 或只听回环不告警。
func TestInsecureKeyWarning(t *testing.T) {
	cases := []struct {
		listen, apiKey string
		want           bool
	}{
		{":7863", "", true},                    // 缺省监听绑所有网卡 + 不鉴权
		{":7863", "test_key", true},            // 照抄样例占位符
		{"0.0.0.0:7863", "", true},             // 显式全网卡
		{"192.168.1.5:7863", "test_key", true}, // 具体内网地址
		{"127.0.0.1:7863", "", false},          // 只听回环
		{"[::1]:7863", "", false},              // IPv6 回环
		{"localhost:7863", "", false},          // localhost
		{":7863", "strong-key-xyz", false},     // 有有效 key
	}
	for _, c := range cases {
		got := insecureKeyWarning(c.listen, c.apiKey)
		if (got != "") != c.want {
			t.Errorf("insecureKeyWarning(%q, %q) = %q, want 告警=%v", c.listen, redact(c.apiKey), got, c.want)
		}
	}
}

func redact(key string) string {
	if key == "" {
		return "<empty>"
	}
	return "<set>"
}

// TestInsecureKeyFatal 弱凭据 + 非回环监听必须拒绝启动（fail-closed）；
// 强 key、只听回环、逃生开关三种情况放行。
func TestInsecureKeyFatal(t *testing.T) {
	cases := []struct {
		listen, apiKey string
		wantErr        bool
	}{
		{":7863", "", true},
		{":7863", "test_key", true},
		{"0.0.0.0:7863", "", true},
		{"192.168.1.5:7863", "test_key", true},
		{"myhost.local:7863", "", true},    // 具名地址：保守按暴露处理
		{"127.0.0.1:7863", "", false},      // 只听回环：本地开发保持宽松
		{"[::1]:7863", "test_key", false},  // IPv6 回环
		{"localhost:7863", "", false},      // localhost
		{":7863", "strong-key-xyz", false}, // 有有效 key
	}
	for _, c := range cases {
		err := insecureKeyFatal(c.listen, c.apiKey)
		if (err != nil) != c.wantErr {
			t.Errorf("insecureKeyFatal(%q, %q) = %v, want 拒绝=%v", c.listen, redact(c.apiKey), err, c.wantErr)
		}
	}
	// 逃生开关：退回旧行为。
	t.Setenv("WB2A_ALLOW_INSECURE", "1")
	if err := insecureKeyFatal(":7863", ""); err != nil {
		t.Errorf("逃生开关打开后不应拒绝启动: %v", err)
	}
}
