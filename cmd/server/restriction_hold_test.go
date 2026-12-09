package main

import (
	"slices"
	"testing"
)

// TestRestrictionHoldRequiresRestart upstream.restriction_hold_seconds 是装配期字段：
// main.go 只在启动时把它换算成 time.Duration 塞进 server.Config.RestrictionHold，
// 而 Handler 持的是值拷贝（internal/server/handler.go `cfg Config`），请求路径每次
// 命中风控都读 h.cfg.RestrictionHold——没有任何热改入口。
//
// 为什么需要：不列进 restartRequiredFields 的表现是，面板改完全池暂停时长后提示
// 「已保存并立即生效」，实际仍按旧时长暂停，用户拿不到任何信号。与
// pool.quota_scan_enabled / session_sticky.history_depth 同形。
func TestRestrictionHoldRequiresRestart(t *testing.T) {
	current, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	// 缺省 1800 秒；改成 60 秒必须被报告为待重启。
	next, err := ParseConfig([]byte(`{"upstream":{"restriction_hold_seconds":60}}`))
	if err != nil {
		t.Fatal(err)
	}
	fields := restartRequiredFields(current, next)
	if !slices.Contains(fields, "upstream.restriction_hold_seconds") {
		t.Fatalf("改了 restriction_hold_seconds 必须出现在重启清单里，实际 %v", fields)
	}
}

// TestRestrictionHoldUnchangedNoRestart 值没变就不该报——重启清单只列「确实变化且
// 无法热生效」的字段，否则每次保存都刷一串待重启项，用户就再也不看它了。
func TestRestrictionHoldUnchangedNoRestart(t *testing.T) {
	current, err := ParseConfig([]byte(`{"upstream":{"restriction_hold_seconds":1800}}`))
	if err != nil {
		t.Fatal(err)
	}
	next, err := ParseConfig([]byte(`{"upstream":{"restriction_hold_seconds":1800}}`))
	if err != nil {
		t.Fatal(err)
	}
	if fields := restartRequiredFields(current, next); slices.Contains(fields, "upstream.restriction_hold_seconds") {
		t.Fatalf("值未变化不该报重启，实际 %v", fields)
	}
}
