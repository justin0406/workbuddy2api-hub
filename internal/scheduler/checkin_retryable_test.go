package scheduler

import (
	"errors"
	"net/http"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestCheckinRetryable 补签判据：计费类瞬时错误与 429 软限流都要排补签；
// 业务拒绝与安全风控拦截（当日熔断）不排。
func TestCheckinRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"429 软限流（准点齐发实案）", &upstream.Error{Kind: upstream.ErrSoftRate, Status: http.StatusTooManyRequests}, true},
		{"5xx 瞬时", &upstream.Error{Kind: upstream.ErrServer, Status: http.StatusInternalServerError}, true},
		{"网络层错误（非 *Error）", errors.New("dial tcp: connection refused"), true},
		{"业务拒绝（企业号不支持，客户端错误）", &upstream.Error{Kind: upstream.ErrClient, Status: http.StatusBadRequest}, false},
		{"模型无权限（11158，不重试）", &upstream.Error{Kind: upstream.ErrModelBlocked, Status: http.StatusForbidden}, false},
		{"安全风控拦截（当日熔断）", errCheckinSecurityBlocked, false},
		{"安全风控拦截包在 429 里也不重试", &upstream.Error{Kind: upstream.ErrSoftRate, Status: http.StatusTooManyRequests, Msg: "blocked for security reasons"}, false},
	}
	for _, c := range cases {
		if got := checkinRetryable(c.err); got != c.want {
			t.Errorf("%s: checkinRetryable=%v want %v", c.name, got, c.want)
		}
	}
}
