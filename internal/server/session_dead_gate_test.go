package server

import (
	"testing"
	"time"
)

func TestSessionDeadGateBurstOpensAndClears(t *testing.T) {
	oldW, oldP := sessionDeadBurstWindow, sessionDeadBurstPause
	sessionDeadBurstWindow, sessionDeadBurstPause = time.Minute, 2*time.Minute
	defer func() { sessionDeadBurstWindow, sessionDeadBurstPause = oldW, oldP }()

	var g sessionDeadGate
	// 单号 12153 不触发；已禁用号复测也不计入。
	if active, _ := g.note("cn", "u1", false); active {
		t.Fatal("single account must not trip circuit")
	}
	if active, _ := g.note("cn", "u2", true); active {
		t.Fatal("previously disabled account must not count")
	}
	if _, paused := g.paused("cn"); paused {
		t.Fatal("circuit should not be open yet")
	}
	// 第二个不同且原未禁用的账号 → 该域熔断，且与 global 域互不影响。
	active, until := g.note("cn", "u2", false)
	if !active || !until.After(time.Now()) {
		t.Fatal("second distinct account should trip circuit")
	}
	if _, paused := g.paused("cn"); !paused {
		t.Fatal("cn should be paused")
	}
	if _, paused := g.paused("global"); paused {
		t.Fatal("global must not be affected by cn circuit")
	}
	// 熔断期内新命中不续期、不改变截止时刻。
	_, until2 := g.note("cn", "u3", false)
	if !until2.Equal(until) {
		t.Fatalf("active circuit deadline must not extend: %v vs %v", until, until2)
	}
	// 任意同域账号成功 → 提前解除。
	if !g.clear("cn", "u1") {
		t.Fatal("clear should release active circuit")
	}
	if _, paused := g.paused("cn"); paused {
		t.Fatal("circuit should be cleared")
	}
}

func TestSessionDeadGateExpiresAndRealmDefault(t *testing.T) {
	oldW, oldP := sessionDeadBurstWindow, sessionDeadBurstPause
	sessionDeadBurstWindow, sessionDeadBurstPause = time.Minute, 10*time.Millisecond
	defer func() { sessionDeadBurstWindow, sessionDeadBurstPause = oldW, oldP }()

	var g sessionDeadGate
	g.note("", "u1", false)
	active, _ := g.note("", "u2", false)
	if !active {
		t.Fatal("empty realm should normalize to cn and trip")
	}
	if _, paused := g.paused("cn"); !paused {
		t.Fatal("empty realm entry should be visible under cn")
	}
	time.Sleep(30 * time.Millisecond)
	if _, paused := g.paused("cn"); paused {
		t.Fatal("expired circuit should auto close on read")
	}
	if sessionDeadRetryAfter(time.Now().Add(2*time.Second)) != 5 {
		t.Fatal("retry-after must clamp to at least 5s")
	}
}
