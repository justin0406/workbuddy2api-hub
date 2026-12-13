// ratelimit_shape_test.go 429 的 retryable 归一化 + 流内 error 帧的具名事件。
//
// 守四件事：
//  1. 瞬时 429（限流/排队/全池繁忙）→ retryable:true；
//  2. 额度/窗口类 429 → retryable:false（等重置才有意义，重试只是空转）；
//  3. 调用方显式给的 retryable 不被覆盖（积分/窗口自己更清楚）；
//  4. 非 429 不带这个字段——500/503 的重试语义由客户端按幂等性判。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodeErrBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body 不是 JSON：%v（%s）", err, rec.Body)
	}
	errObj, _ := out["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("缺 error 对象：%s", rec.Body)
	}
	return errObj
}

func TestRateLimitRetryableShape(t *testing.T) {
	// want 取值：true / false / "absent"（不追加字段，交给 429 本身的重试语义）。
	cases := []struct {
		name string
		emit func(w http.ResponseWriter)
		want string
	}{
		{"上游瞬时限流", func(w http.ResponseWriter) {
			writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "slow down")
		}, "true"},
		{"渠道排队", func(w http.ResponseWriter) {
			writeOpenAIErrorHint(w, http.StatusTooManyRequests, "upstream_busy", "queued", "position 2502")
		}, "true"},
		{"全池无可用号", func(w http.ResponseWriter) {
			writeOpenAIError(w, http.StatusTooManyRequests, "all_accounts_unavailable", "no account")
		}, "true"},
		{"按 key 每日额度", func(w http.ResponseWriter) {
			writeOpenAIError(w, http.StatusTooManyRequests, "key_quota_exceeded", "quota used up")
		}, "false"},
		{"本地窗口停车", func(w http.ResponseWriter) {
			writeOpenAIErrorHint(w, http.StatusTooManyRequests, "local_quota_exhausted", "window closed", "等窗口")
		}, "false"},
		{"积分耗尽", func(w http.ResponseWriter) {
			writeOpenAIQuotaError(w, "insufficient credits", "")
		}, "false"},
		{"模型配额（上游数字业务码，可换模型续跑）", func(w http.ResponseWriter) {
			writeModelQuotaError(w, 6004, "model rate limited", "")
		}, "absent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c.emit(rec)
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("code=%d want 429", rec.Code)
			}
			e := decodeErrBody(t, rec)
			raw, present := e["retryable"]
			if c.want == "absent" {
				if present {
					t.Fatalf("这类 429 不该带 retryable，got %v（code=%v type=%v）", raw, e["code"], e["type"])
				}
				return
			}
			got, ok := raw.(bool)
			if !ok {
				t.Fatalf("429 必须带 retryable：%v", e)
			}
			if want := c.want == "true"; got != want {
				t.Fatalf("retryable=%v want %v（code=%v type=%v）", got, want, e["code"], e["type"])
			}
		})
	}
}

// 显式值优先：积分路径自己算出的 retryable:false 不能被归一化翻成 true。
func TestRateLimitRetryableExplicitWins(t *testing.T) {
	rec := httptest.NewRecorder()
	writeOpenAIQuotaErrorExtra(rec, "credits", "", map[string]any{"retryable": true})
	if got := decodeErrBody(t, rec)["retryable"]; got != true {
		t.Fatalf("显式 retryable 被覆盖：%v", got)
	}
}

// 非 429 不带这个字段：500/503 能不能重试取决于请求是否幂等，网关不替客户端下结论。
func TestNonRateLimitHasNoRetryable(t *testing.T) {
	rec := httptest.NewRecorder()
	writeOpenAIError(rec, http.StatusServiceUnavailable, "no_account_available", "no account")
	if _, exists := decodeErrBody(t, rec)["retryable"]; exists {
		t.Fatal("503 不该带 retryable")
	}
}

// 流内错误帧：具名 event: error 必须出现在 data 之前，且仍以 [DONE] 收尾。
// OpenAI 系客户端按 data 解析（忽略 event 行），按事件名分流的客户端靠这一行识别失败。
func TestStreamErrorFrameIsNamed(t *testing.T) {
	rec := httptest.NewRecorder()
	c := &sseCommitWriter{ResponseWriter: rec, committed: true}
	writeOpenAIError(c, http.StatusTooManyRequests, "upstream_busy", "排队中")

	body := rec.Body.String()
	if !strings.HasPrefix(body, "event: error\ndata: ") {
		t.Fatalf("错误帧应以具名事件开头，得到 %q", body)
	}
	if !strings.Contains(body, `"retryable":true`) {
		t.Fatalf("流内 429 帧也要带 retryable：%s", body)
	}
	if !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("错误帧仍须以 [DONE] 收尾：%q", body)
	}
	// data 行本身仍是合法 JSON（客户端按 data 解析的路径不受影响）。
	dataLine := strings.SplitN(strings.TrimPrefix(body, "event: error\n"), "\n\n", 2)[0]
	var payload map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(dataLine, "data: ")), &payload); err != nil {
		t.Fatalf("data 行不是合法 JSON：%v", err)
	}
	if _, ok := payload["error"]; !ok {
		t.Fatalf("data 行缺 error：%v", payload)
	}
}
