package upstream

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// flushRecorder 极简 ResponseWriter：记录是否发生过 Flush（不存 body，测试只关心
// 「已经写出的帧有没有被推给客户端」）。
type flushRecorder struct {
	hdr     http.Header
	mu      sync.Mutex
	buf     strings.Builder
	flushed chan struct{}
	once    sync.Once
}

func newFlushRecorder() *flushRecorder {
	return &flushRecorder{hdr: http.Header{}, flushed: make(chan struct{})}
}

func (r *flushRecorder) Header() http.Header { return r.hdr }
func (r *flushRecorder) WriteHeader(int)     {}
func (r *flushRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}
func (r *flushRecorder) Flush() { r.once.Do(func() { close(r.flushed) }) }

// 上游缓冲里已有 >8KB 但仍是「无换行的半行」时，上一帧写完后必须 flush：
// 此前 n >= 8192 的分支直接跳过，长行帧（大 tool_call 参数分片）会让客户端等到
// 下一帧到达才看到上一帧。
func TestStreamFlushesBufferedLongPartialLine(t *testing.T) {
	first := "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"
	longPartial := "data: {\"id\":\"chatcmpl-1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" +
		strings.Repeat("a", 10<<10)
	pr, pw := io.Pipe()
	w := newFlushRecorder()
	done := make(chan error, 1)
	go func() { done <- StreamHint(w, pr, nil) }()
	if _, err := io.WriteString(pw, first+longPartial); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.flushed:
	case <-time.After(2 * time.Second):
		t.Fatal("缓冲里只有 >8KB 无换行的半帧时，已写出的首帧仍应 flush 给客户端")
	}
	_ = pw.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("关闭管道后 StreamHint 未退出")
	}
}
