package pool

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

func TestCheckinBlockedPersistenceRoundtrip(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	until := time.Now().Add(5 * time.Hour).Truncate(time.Second)

	p := New(fp)
	p.Add(&auth.Auth{UID: "u1", Domain: "www.workbuddy.cn"})
	p.NoteCheckinBlocked("u1", until, "测试风控锁定")
	p.Close()

	p2 := New(fp)
	defer p2.Close()
	got, reason := p2.CheckinBlockedUntil("u1")
	if got.IsZero() || !got.Equal(until) || reason != "测试风控锁定" {
		t.Fatalf("重启后风控锁定丢失: got=(%v, %q) want=(%v, %q)", got, reason, until, "测试风控锁定")
	}

	// 过期锁不生效。
	p2.NoteCheckinBlocked("u1", time.Now().Add(-time.Minute), "旧锁")
	if u, _ := p2.CheckinBlockedUntil("u1"); !u.IsZero() {
		t.Fatal("已过期锁定不应返回生效值")
	}
	p2.ClearCheckinBlocked("u1")
	if u, _ := p2.CheckinBlockedUntil("u1"); !u.IsZero() {
		t.Fatal("清除后不应再有锁定")
	}
}
