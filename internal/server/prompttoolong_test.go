package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

func TestShrinkMaxTokensForRetry(t *testing.T) {
	cases := []struct {
		name string
		in   string
		cap  int
		want bool // true = 压了；false = 原样
		got  int  // 压完后的 max_tokens（want=false 时忽略）
	}{
		{"客户端给了更大的值", `{"max_tokens":64000}`, 8192, true, 8192},
		{"客户端没给（目录补额度的情形）", `{"messages":[]}`, 8192, true, 8192},
		{"客户端给了更小的值", `{"max_tokens":4096}`, 8192, false, 0},
		{"正好等于 cap", `{"max_tokens":8192}`, 8192, false, 0},
		{"max_tokens 是字符串", `{"max_tokens":"64000"}`, 8192, true, 8192},
		{"不是 JSON", `not-json`, 8192, false, 0},
		{"JSON 数组不是对象", `[1,2]`, 8192, false, 0},
		{"cap 非法", `{"max_tokens":64000}`, 0, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, ok := shrinkMaxTokensForRetry([]byte(c.in), c.cap)
			if ok != c.want {
				t.Fatalf("压了吗=%v want %v（out=%s）", ok, c.want, out)
			}
			if !c.want {
				return
			}
			var obj map[string]any
			if err := json.Unmarshal(out, &obj); err != nil {
				t.Fatalf("结果不是合法 JSON：%v", err)
			}
			if n, _ := jsonInt(obj["max_tokens"]); n != int64(c.got) {
				t.Fatalf("max_tokens=%v want %d", obj["max_tokens"], c.got)
			}
		})
	}
}

// TestChatRetriesOnceOnPromptTooLong 11115 同号降额重试一次：首发带大输出上限被拒，
// 重发必须压到 8192 并打回同一个号；第二次仍 11115 才透传原文。
func TestChatRetriesOnceOnPromptTooLong(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, string(raw))
		auths = append(auths, r.Header.Get("Authorization"))
		n := len(bodies)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"code":"11115","msg":"prompt is too long: 978502 tokens > 262144 maximum"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := testPoolWith(&auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999})
	h := NewHandler(Config{
		Pool:     p,
		Upstream: &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL},
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","max_tokens":64000,"messages":[{"role":"user","content":"hi"}]}`)))

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("上游调用 %d 次，want 2（1 首发 + 1 降额重发）；bodies=%v", len(bodies), bodies)
	}
	if !strings.Contains(bodies[0], "64000") {
		t.Fatalf("首发应保留客户端原额度：%s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"max_tokens":8192`) {
		t.Fatalf("重发应压到 8192：%s", bodies[1])
	}
	if auths[0] != auths[1] {
		t.Fatalf("重发换号了：%v（11115 与账号无关，换号只会白打健康号）", auths)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("降额后应成功，got %d：%s", rec.Code, rec.Body.String())
	}
}
