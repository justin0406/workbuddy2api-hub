package upstream

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

func TestIsCheckinSecurityBlocked(t *testing.T) {
	pos := []*Error{
		{Kind: ErrServer, Status: 503, Msg: `{"code":10000,"msg":"This check-in was blocked for security reasons"}`},
		{Kind: ErrServer, Status: 500, Msg: `code=10000 msg=This check-in was blocked for security reasons`},
		{Kind: ErrClient, Status: 403, Msg: `签到失败：安全原因被平台拦截`},
		{Kind: ErrServer, Status: 500, Msg: `签到触发风控拦截`},
	}
	for i, e := range pos {
		if !IsCheckinSecurityBlocked(e) {
			t.Fatalf("正例 %d 未命中: %s", i, e.Msg)
		}
		if IsTransientBilling(e) {
			t.Fatalf("正例 %d 命中风控后不应判为瞬时计费错误", i)
		}
	}
	neg := []error{
		nil,
		&Error{Kind: ErrServer, Status: 500, Msg: `{"code":10001,"msg":"签到失败，请稍后重试"}`},
		&Error{Kind: ErrServer, Status: 500, Msg: `API request failed with status code: 500`},
		errors.New("dial tcp timeout"),
	}
	for i, e := range neg {
		if IsCheckinSecurityBlocked(e) {
			t.Fatalf("反例 %d 误命中", i)
		}
	}
}

func TestDailyCheckinSecurityBlockedNoInlineRetry(t *testing.T) {
	var calls int32
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/daily-checkin") {
			return jsonResp(200, `{"code":0,"data":{}}`), nil
		}
		atomic.AddInt32(&calls, 1)
		// 不缩短 billingRetryDelay：若误走瞬时重试本测试会因等待秒级退避且 calls>1 失败。
		return jsonResp(503, `{"code":10000,"msg":"This check-in was blocked for security reasons"}`), nil
	})
	err := c.DailyCheckin(&auth.Auth{AccessToken: "at"})
	if err == nil {
		t.Fatal("风控拦截应返回错误")
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("风控安全拦截不应内联重试，实际调用 %d 次（期望 1）", n)
	}
}
