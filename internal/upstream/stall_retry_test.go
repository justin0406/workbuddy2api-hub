// 首包后卡死的可恢复形态：正文没开始之前断流，要能被调用方识别并重开，
// 而不是把半截 200 流甩给客户端。
package upstream

import (
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// errAfter 先吐前缀，再返回读错误（模拟上游空闲超时/链路断）。
type errAfter struct {
	prefix string
	err    error
	done   bool
}

func (r *errAfter) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	return copy(p, r.prefix), nil
}

func (r *errAfter) Close() error { return nil }

func TestStreamHintReturnsStallBeforeContent(t *testing.T) {
	const role = `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n"
	rec := httptest.NewRecorder()
	// 只写出 role 帧（不算正文），随后读错误。
	err := StreamHint(rec, &errAfter{prefix: role, err: io.ErrUnexpectedEOF},
		nil, WithStallRetry())
	var stall *HeadStallError
	if !errors.As(err, &stall) {
		t.Fatalf("正文前断流应返回 HeadStallError，got %v", err)
	}
	// role 帧还在首帧否决窗口里（没等到正文，故不会 flush）：stall 时客户端
	// 可能一个字节都没收到，此时重开同样安全——两段都不会产出重复正文。
	if strings.Contains(rec.Body.String(), `"role":"assistant"`) {
		t.Fatalf("正文前攒下的 role 帧不该在 stall 时 flush，got %q", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatal("stall 形态不该写 [DONE]：调用方要重开，收尾由它决定")
	}
}

func TestStreamHintDoesNotStallAfterContent(t *testing.T) {
	const content = `data: {"choices":[{"index":0,"delta":{"content":"你"}}]}` + "\n\n"
	rec := httptest.NewRecorder()
	err := StreamHint(rec, &errAfter{prefix: content, err: io.ErrUnexpectedEOF},
		nil, WithStallRetry())
	var stall *HeadStallError
	if errors.As(err, &stall) {
		t.Fatal("正文已写出后不该报 stall：重开会重复输出")
	}
	if err == nil {
		t.Fatal("断流仍应返回错误供调用方记录")
	}
}

// 只有注释行、零有效帧：带 WithStallRetry 时交给调用方重开。
func TestStreamHintStallOnCommentOnlyStream(t *testing.T) {
	rec := httptest.NewRecorder()
	err := StreamHint(rec, strings.NewReader(": heartbeat\n\n"), nil, WithStallRetry())
	var stall *HeadStallError
	if !errors.As(err, &stall) {
		t.Fatalf("零有效帧应返回 HeadStallError，got %v", err)
	}
	if !IsEmptyStreamError(err) {
		t.Fatal("stall 应保留「空流」语义（errors.Is 可判），末端才能记 502 upstream_parse")
	}
}

// 不开 WithStallRetry：保持旧收尾（error 帧 + [DONE]），客户端不会干等。
func TestStreamHintCommentOnlyKeepsFallbackWithoutOption(t *testing.T) {
	rec := httptest.NewRecorder()
	err := StreamHint(rec, strings.NewReader(": heartbeat\n\n"), nil)
	var stall *HeadStallError
	if errors.As(err, &stall) {
		t.Fatal("未开 WithStallRetry 不该返回 stall")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "empty upstream stream") || !strings.Contains(body, "[DONE]") {
		t.Fatalf("应写兜底 error 帧 + [DONE]，got %q", body)
	}
}

// WriteEmptyStreamFallback 与内部收尾逐字节一致：调用方自己补收尾时不能长出第二种形状。
func TestWriteEmptyStreamFallbackShape(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteEmptyStreamFallback(rec)
	want := "data: " + emptyStreamErrorFrame + "\n\ndata: [DONE]\n\n"
	if got := rec.Body.String(); got != want {
		t.Fatalf("兜底收尾形状变了：got %q want %q", got, want)
	}
}
