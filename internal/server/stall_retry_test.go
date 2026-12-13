// 首包后卡死（正文还没开始、上游就断了/空闲超时）：同号重开一次，把这一段接着写完。
//
// 为什么不能直接换号：这一段客户端还没看到正文，重开对它就是「多等了一会儿」；
// 而同号的前缀缓存命中率 97–99%（换号 0–12%），一次抖动不该付换号的缓存代价。
// 为什么必须补收尾：重开仍卡死时若一个字节都不写，客户端会拿着 200 干等超时。
package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// stallBody 先吐 role 帧，再返回读错误（模拟上游在正文前卡死）。
type stallBody struct {
	steps []byte
	err   error
	delay time.Duration // 首帧前先等这么久，让首帧心跳写出注释帧（headOpen 关闭）
	done  bool
}

func (b *stallBody) Read(p []byte) (int, error) {
	if b.done {
		return 0, b.err
	}
	b.done = true
	if b.delay > 0 {
		time.Sleep(b.delay)
	}
	return copy(p, b.steps), nil
}

func (b *stallBody) Close() error { return nil }

// stallThenOK 第一次回「role 帧 + 断流」，第二次回正常正文，并记录调用次数。
func stallThenOK(t *testing.T) (*upstream.Client, *int, *sync.Mutex) {
	t.Helper()
	calls := 0
	var mu sync.Mutex
	const role = `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n"
	cl := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			var body io.ReadCloser
			if n == 1 {
				body = &stallBody{steps: []byte(role), err: io.ErrUnexpectedEOF, delay: 40 * time.Millisecond}
			} else {
				body = io.NopCloser(strings.NewReader(sseOK))
			}
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       body,
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	return cl, &calls, &mu
}

func TestChatStreamStallBeforeContentReopensSameAccount(t *testing.T) {
	cl, calls, mu := stallThenOK(t)
	p := testPoolWith(&auth.Auth{UID: "only", AccessToken: "at-only", ExpiresAt: 9999999999})
	p.SetCredits("only", 1000, 0)
	h := NewHandler(Config{Pool: p, Upstream: cl, HeadKeepalive: 5 * time.Millisecond})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))

	mu.Lock()
	n := *calls
	mu.Unlock()
	if n != 2 {
		t.Fatalf("应同号重开一次（共 2 次上游调用），实际 %d 次", n)
	}
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "你好") {
		t.Fatalf("重开后的正文应写给客户端：%q", body)
	}
	// 纯 role 帧（不含 content）只该出现一次：重开那一段自带 role，不会再单独补一帧。
	if strings.Count(body, `"delta":{"role":"assistant"}`) > 1 {
		t.Fatalf("纯 role 帧不该重复：%q", body)
	}
}

// 两次都卡死：不能再沉默——必须给客户端收尾（error 帧 + [DONE]），并把观测记成 502。
func TestChatStreamStallTwiceWritesFallback(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	const role = `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n"
	cl := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       &stallBody{steps: []byte(role), err: io.ErrUnexpectedEOF, delay: 40 * time.Millisecond},
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	p := testPoolWith(&auth.Auth{UID: "only", AccessToken: "at-only", ExpiresAt: 9999999999})
	p.SetCredits("only", 1000, 0)
	h := NewHandler(Config{Pool: p, Upstream: cl, HeadKeepalive: 5 * time.Millisecond})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))

	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 2 {
		t.Fatalf("只重开一次（共 2 次上游调用），实际 %d 次", n)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "empty upstream stream") || !strings.Contains(body, "[DONE]") {
		t.Fatalf("两次卡死必须给客户端收尾（error 帧 + [DONE]），got %q", body)
	}
}
