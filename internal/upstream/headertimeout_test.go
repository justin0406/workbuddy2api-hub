package upstream

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// TestHeaderTimeoutFor 锁死按模型的首字节超时查表语义。
//
// 这是「慢模型 600s、快模型 240s」唯一生效点：Transport 的 ResponseHeaderTimeout
// 已被置 0，请求级 AfterFunc 全部走这里取值。所以键归一化（大小写、realm 前缀）
// 一旦漏掉，配置就会静默不生效——用户看不到报错，只看到「配了也没用」。
func TestHeaderTimeoutFor(t *testing.T) {
	c := &Client{}
	c.HeaderTimeout = 300 * time.Second
	c.SetModelHeaderTimeouts(map[string]time.Duration{
		"glm-5.3":                300 * time.Second,
		"deepseek-v4.1-flash":    600 * time.Second,
		"cn:glm-5.3-flash":       240 * time.Second,
		"global:Doubao-Seed-2.1": 480 * time.Second,
		"ignored-zero":           0,
		"ignored-negative":       -5 * time.Second,
	})

	cases := []struct {
		model string
		want  time.Duration
	}{
		{"glm-5.3", 300 * time.Second},
		{"GLM-5.3", 300 * time.Second},                // 大小写不敏感
		{"cn:glm-5.3", 300 * time.Second},             // realm 前缀被剥掉
		{"cn:glm-5.3-flash", 240 * time.Second},       // 精确到域的键
		{"global:doubao-seed-2.1", 480 * time.Second}, // 域 + 大小写同时归一
		{"unknown-model", 300 * time.Second},          // 未命中回落 header_timeout
		{"ignored-zero", 300 * time.Second},           // <=0 的配置项被丢弃，走回落
	}
	for _, tc := range cases {
		if got := c.HeaderTimeoutFor(tc.model); got != tc.want {
			t.Errorf("HeaderTimeoutFor(%q)=%v want %v", tc.model, got, tc.want)
		}
	}
}

// TestHeaderTimeoutForFallback 全局 HeaderTimeout 未设时必须有正兜底。
//
// 请求路径用 time.AfterFunc，传 0 会立刻触发——那会把每个请求都判成首字节超时。
func TestHeaderTimeoutForFallback(t *testing.T) {
	c := &Client{} // HeaderTimeout 零值，表为空
	if got := c.HeaderTimeoutFor("anything"); got <= 0 {
		t.Fatalf("兜底必须为正, got %v", got)
	}
}

// TestNormalizeModelKey 单独验证归一化规则（两个面板都依赖同一套键写法）。
func TestNormalizeModelKey(t *testing.T) {
	cases := map[string]string{
		"GLM-5.3-Flash":      "glm-5.3-flash",
		"  cn:glm-5.3  ":     "glm-5.3",
		"global:DeepSeek-V4": "deepseek-v4",
		"":                   "",
	}
	for in, want := range cases {
		if got := normalizeModelKey(in); got != want {
			t.Errorf("normalizeModelKey(%q)=%q want %q", in, got, want)
		}
	}
}

// TestChatMetaModelDrivesHeaderTimeout chatMeta.Model 是请求级定时器唯一取值来源：
// handler 每轮都要刷新它（6004 降级 / 本地限流降级会换模型），否则慢模型的表项
// 永远命中不到，用户看到「配了也没用」。
func TestChatMetaModelDrivesHeaderTimeout(t *testing.T) {
	c := &Client{HeaderTimeout: 120 * time.Second}
	c.SetModelHeaderTimeouts(map[string]time.Duration{"deepseek-v4-flash": 600 * time.Second})
	meta := ChatMeta{Model: "deepseek-v4-flash"}
	if got := c.HeaderTimeoutFor(meta.Model); got != 600*time.Second {
		t.Fatalf("chatMeta.Model 应命中 600s，got %v", got)
	}
	meta.Model = "cn:deepseek-v4-flash"
	if got := c.HeaderTimeoutFor(meta.Model); got != 600*time.Second {
		t.Fatalf("带域前缀的 chatMeta.Model 也应命中 600s，got %v", got)
	}
	meta.Model = "other"
	if got := c.HeaderTimeoutFor(meta.Model); got != 120*time.Second {
		t.Fatalf("未命中应回落 120s，got %v", got)
	}
}

// TestChatStreamHeaderTimerFires 首字节超时真的会掐断请求。
//
// 假上游一直挂到请求 ctx 取消：只有请求级定时器（AfterFunc → cancel）能把它结束，
// 若把定时器摘掉这个用例会一直等到测试框架超时。
func TestChatStreamHeaderTimerFires(t *testing.T) {
	c := New()
	c.HeaderTimeout = 30 * time.Millisecond
	// 假上游最多挂 2s 就自己认输：摘掉定时器的变异会得到 fake 错误（2s）而不是
	// 让用例永久阻塞——CI 上挂死比红更难查。
	c.ChatHTTP.Transport = rtFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(2 * time.Second):
			return nil, errors.New("fake upstream: request never canceled")
		}
	})
	start := time.Now()
	_, _, _, err := c.ChatStreamContext(context.Background(),
		&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999},
		[]byte(`{"model":"m","messages":[]}`), "", ChatMeta{Model: "m"}, nil)
	if err == nil {
		t.Fatal("超过首字节上限必须返回错误")
	}
	if !strings.Contains(err.Error(), "header timeout") {
		t.Fatalf("错误应来自请求级首字节定时器，得到 %v（定时器可能没起）", err)
	}
	if el := time.Since(start); el > 1500*time.Millisecond {
		t.Fatalf("首字节超时应在 ~30ms 内生效，实际 %v", el)
	}
}

// TestChatStreamPerModelHeaderTimeout 慢模型按表放宽、快模型按表收紧。
func TestChatStreamPerModelHeaderTimeout(t *testing.T) {
	c := New()
	c.HeaderTimeout = 20 * time.Millisecond
	c.SetModelHeaderTimeouts(map[string]time.Duration{"slow-model": 500 * time.Millisecond})
	c.ChatHTTP.Transport = rtFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(2 * time.Second):
			return nil, errors.New("fake upstream: request never canceled")
		}
	})
	start := time.Now()
	_, _, _, err := c.ChatStreamContext(context.Background(),
		&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999},
		[]byte(`{"model":"slow-model","messages":[]}`), "", ChatMeta{Model: "slow-model"}, nil)
	el := time.Since(start)
	if err == nil {
		t.Fatal("必须报错")
	}
	if el < 400*time.Millisecond {
		t.Fatalf("慢模型应放宽到 ~500ms，实际 %v（表没命中）", el)
	}
}
