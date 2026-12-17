// credit_expiry_test.go 积分到期主动提醒（吸收上游 PR #361 / 6acb9fa）。
package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
)

func creditExpiryNow() time.Time {
	n := cst.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), 9, 30, 0, 0, cst.Loc)
}

func creditExpiryDay(now time.Time, add int) string {
	return cst.Day(now.Add(time.Duration(add) * 24 * time.Hour))
}

func creditExpiryPool(t *testing.T, uid string, buckets map[string]int64) *pool.Pool {
	t.Helper()
	pl := pool.New("")
	pl.Add(&auth.Auth{UID: uid, AccessToken: "at-" + uid, RefreshToken: "rt-" + uid,
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix()})
	list := make([]pool.ExpiryBucket, 0, len(buckets))
	for date, remain := range buckets {
		list = append(list, pool.ExpiryBucket{Date: date, Remain: remain})
	}
	pl.SetCreditsSnapshot(uid, pool.CreditsSnapshot{Remain: 100, Total: 100, ExpiryBuckets: list})
	return pl
}

func TestCreditExpiryReminderWindowAndSameDayDedupe(t *testing.T) {
	now := creditExpiryNow()
	pl := creditExpiryPool(t, "u1", map[string]int64{
		creditExpiryDay(now, 2): 50,
		creditExpiryDay(now, 5): 30,
	})
	var got []string
	s := schedFor(Config{Pool: pl, Notifier: func(m string) { got = append(got, m) }})

	if n := s.checkCreditExpiryReminders(now); n != 1 {
		t.Fatalf("首轮提醒批次=%d，应只提醒窗口内的 1 个", n)
	}
	if len(got) != 1 || !strings.Contains(got[0], "还剩 2 天") || !strings.Contains(got[0], "50 积分") {
		t.Fatalf("通知内容不对：%v", got)
	}
	if n := s.checkCreditExpiryReminders(now.Add(2 * time.Hour)); n != 0 || len(got) != 1 {
		t.Fatalf("同一天第二次提醒批次=%d 通知条数=%d，应为 0/1", n, len(got))
	}
}

func TestCreditExpiryReminderCapsAtThreePerBatch(t *testing.T) {
	now := creditExpiryNow()
	pl := creditExpiryPool(t, "u1", map[string]int64{creditExpiryDay(now, 2): 10})
	var sent int
	s := schedFor(Config{Pool: pl, Notifier: func(string) { sent++ }})
	for d := -1; d <= 2; d++ {
		s.checkCreditExpiryReminders(now.Add(time.Duration(d) * 24 * time.Hour))
	}
	if sent != 3 {
		t.Fatalf("通知条数=%d，同一批次最多 3 次，应为 3", sent)
	}
}

func TestCreditExpiryReminderWaitsUntilNine(t *testing.T) {
	now := creditExpiryNow()
	pl := creditExpiryPool(t, "u1", map[string]int64{creditExpiryDay(now, 1): 10})
	var sent int
	s := schedFor(Config{Pool: pl, Notifier: func(string) { sent++ }})

	early := time.Date(now.Year(), now.Month(), now.Day(), 8, 59, 0, 0, cst.Loc)
	if n := s.checkCreditExpiryReminders(early); n != 0 || sent != 0 {
		t.Fatalf("09:00 前提醒批次=%d 通知条数=%d，应为 0/0", n, sent)
	}
	if n := s.checkCreditExpiryReminders(now); n != 1 || sent != 1 {
		t.Fatalf("09:00 后提醒批次=%d 通知条数=%d，应为 1/1", n, sent)
	}
}

func TestCreditExpiryReminderPersistsAcrossRestart(t *testing.T) {
	now := creditExpiryNow()
	file := filepath.Join(t.TempDir(), "credit-reminders.json")
	pl := creditExpiryPool(t, "u1", map[string]int64{creditExpiryDay(now, 1): 10})

	s := schedFor(Config{Pool: pl, CreditReminderFile: file})
	if n := s.checkCreditExpiryReminders(now); n != 1 {
		t.Fatalf("首轮提醒批次=%d，应为 1", n)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("记账未落盘：%v", err)
	}

	s2 := schedFor(Config{Pool: pl, CreditReminderFile: file})
	if n := s2.checkCreditExpiryReminders(now.Add(time.Hour)); n != 0 {
		t.Fatalf("重启后同一天提醒批次=%d，应为 0（记账应已落盘）", n)
	}
}
