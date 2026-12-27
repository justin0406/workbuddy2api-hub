package upstream

import "testing"

func TestClassifySessionDeadTightened(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   ErrKind
	}{
		{"401 code 12153 正常判 session_dead", 401, `{"code":12153,"msg":"Offline user session not found"}`, ErrSessionDead},
		{"401 裸文本含 12153", 401, `unauthorized: 12153 offline`, ErrSessionDead},
		{"401 + 12153 混排 rate limit 仍归 session_dead", 401, `{"code":12153,"msg":"Offline user session not found, rate limit"}`, ErrSessionDead},
		{"200 业务信封嵌套 error.code 12153", 200, `{"error":{"code":12153,"message":"session invalid"}}`, ErrSessionDead},
		{"200 code 字符串 12153", 200, `{"code":"12153","msg":"offline"}`, ErrSessionDead},
		{"完整 Offline 文案跨状态码识别", 400, `{"msg":"Offline user session not found"}`, ErrSessionDead},
		{"消息内嵌 12153: 前缀", 400, `12153: refresh token is invalid`, ErrSessionDead},
		{"格式化 code=12153 串", 400, `code=12153 msg=session dead`, ErrSessionDead},
		{"SSE error.code=12153 经 Classify 也识别", 200, `{"error":{"code":12153,"message":"offline"}}`, ErrSessionDead},
		// 防误伤：非 401、无结构化 code 的 5 位数字不得判死。
		{"500 文案碰巧含 12153 数字不判死", 500, `{"code":10000,"msg":"upstream timeout at stage 12153 retry"}`, ErrServer},
		{"400 requestId 含 12153 不判死", 400, `{"requestId":"req-12153-abc","code":1,"msg":"bad param"}`, ErrClient},
		{"429 文案含 12153 不抢限流", 429, `{"code":1,"msg":"tokens used 12153 this minute"}`, ErrSoftRate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.status, tc.body); got != tc.want {
				t.Fatalf("Classify(%d, %s) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

func TestFrameKindSessionDeadByErrorCode(t *testing.T) {
	// error.code 带 12153 而 message 不含数字/完整短语时，也必须识别为会话失效。
	if got := FrameKind(`{"error":{"code":12153,"message":"session invalid"}}`); got != ErrSessionDead {
		t.Fatalf("FrameKind error.code=12153 = %v, want ErrSessionDead", got)
	}
	if got := FrameKind(`{"error":{"code":12153,"message":"session invalid","type":"invalid_request_error"}}`); got != ErrSessionDead {
		t.Fatalf("FrameKind = %v, want ErrSessionDead", got)
	}
}
