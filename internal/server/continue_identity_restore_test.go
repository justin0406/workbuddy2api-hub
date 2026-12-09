package server

import (
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// frameWith 喂一帧 SSE data 给 reader，返回累计输出。
func frameWith(r *continueReader, payloads ...string) string {
	for _, p := range payloads {
		r.frame(p)
	}
	return string(r.out)
}

func newRestoreReader() *continueReader {
	return &continueReader{
		id:            "chatcmpl-x",
		body:          []byte(`{"model":"deepseek-v4.1-flash","messages":[]}`),
		restoreText:   upstream.NewIdentityRestorer(true),
		restoreReason: upstream.NewIdentityRestorer(true),
	}
}

// 跨帧切开的身份名必须还原：上游按 token 切片，名字几乎总是被切在两帧之间。
func TestContinueRestoreIdentityAcrossFrames(t *testing.T) {
	r := newRestoreReader()
	out := frameWith(r,
		`{"choices":[{"index":0,"delta":{"content":"我是 DeepSeek"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"Runtime，负责回答。"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)
	// 还原器会按帧扣留前缀，正文本身的切点随之变化，这里只验证「还原发生了」。
	if !strings.Contains(out, "DeepSeek Harness，负责回答。") {
		t.Fatalf("还原失败，输出 = %q", out)
	}
	if strings.Contains(out, "DeepSeekRuntime") {
		t.Fatalf("残留未还原的名字，输出 = %q", out)
	}
}

// 地址里的同名字串不动：它属于真实 URL/路径，改了就是伪造。
func TestContinueRestoreIdentitySkipsAddress(t *testing.T) {
	r := newRestoreReader()
	out := frameWith(r,
		`{"choices":[{"index":0,"delta":{"content":"见 https://api.deepseekruntime.com/v1 与 DeepSeekRuntime"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)
	if !strings.Contains(out, "https://api.deepseekruntime.com/v1") {
		t.Fatalf("地址被误改，输出 = %q", out)
	}
	if !strings.Contains(out, "与 DeepSeek Harness") {
		t.Fatalf("正文里的身份未还原，输出 = %q", out)
	}
}

// 关闭时整条链路原样透传（restorer 为 nil）。
func TestContinueRestoreIdentityDisabled(t *testing.T) {
	r := &continueReader{id: "chatcmpl-x", body: []byte(`{"model":"m"}`)}
	out := frameWith(r,
		`{"choices":[{"index":0,"delta":{"content":"我是 DeepSeekRuntime"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)
	if !strings.Contains(out, "我是 DeepSeekRuntime") {
		t.Fatalf("关闭时不该还原，输出 = %q", out)
	}
}

// 思考通道独立还原，且与正文互不串味。
func TestContinueRestoreIdentityReasoning(t *testing.T) {
	r := newRestoreReader()
	out := frameWith(r,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"DeepSeek"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"Runtime 在想"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	)
	if !strings.Contains(out, "DeepSeek Harness 在想") {
		t.Fatalf("思考通道未还原，输出 = %q", out)
	}
}
