package upstream

import "testing"

// 11-128 判据必须窄：这个 code 同时被内容审核复用，重发同一份只会再被拦一次。
// 三类必须区分开——建议重发（真渠道校验）、内容审核（同 code）、其它 4xx。
func TestIsAdvisoryBlock(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"字符串 code + request illegal",
			`{"code":"11-128","msg":"Illegal API invocation from an unapproved channel"}`, true},
		{"数字 code + request illegal",
			`{"code":11128,"msg":"request illegal"}`, true},
		{"中文 displayMsg 重新发送",
			`{"code":11128,"displayMsg":"请求被拦截，请重新发送"}`, true},
		{"繁体文案", `{"code":11128,"displayMsg":"請求被攔截，請重新傳送"}`, true},
		{"英文 send it again",
			`{"code":11128,"msg":"The request was intercepted, please send it again"}`, true},
		// 内容审核复用同一组 code：必须靠文案区分，否则会把「换 body 才有用」的拦截
		// 当成「重发同一份就行」，白白多打两次上游。
		{"内容审核 11128", `{"code":11128,"msg":"blocked by security policy"}`, false},
		{"内容审核 11-128", `{"code":"11-128","msg":"content blocked by security policy"}`, false},
		// 其它请求级 400 不带这两个 code。
		{"11115 请求级", `{"code":11115,"msg":"invalid request"}`, false},
		{"11101 请求级", `{"code":11101,"msg":"request illegal"}`, false},
		{"空体", ``, false},
	} {
		if got := IsAdvisoryBlock(tc.body); got != tc.want {
			t.Errorf("%s: IsAdvisoryBlock = %v, want %v（body=%s）", tc.name, got, tc.want, tc.body)
		}
	}
}
