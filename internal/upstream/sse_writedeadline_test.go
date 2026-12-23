package upstream

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// frameGen 持续产出合法 SSE 帧（测试用）：逼服务端一直写，直到 socket 缓冲写满。
type frameGen struct {
	buf []byte
	n   int
}

func (g *frameGen) Read(p []byte) (int, error) {
	for len(g.buf) == 0 {
		if g.n <= 0 {
			return 0, fmt.Errorf("frame generator exhausted")
		}
		g.n--
		g.buf = []byte("data: {\"choices\":[{\"delta\":{\"content\":\"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\"}}]}\n\n")
	}
	n := copy(p, g.buf)
	g.buf = g.buf[n:]
	return n, nil
}

// 慢客户端（连上但不读）必须让 SSE 写按超时中断，而不是永久占住 handler goroutine、
// 上游连接与账号在途名额。逐帧 SetWriteDeadline 就是为此而设（不设全局 WriteTimeout，
// 合法长流不受影响）。
func TestStreamWriteDeadlineAbortsSlowClient(t *testing.T) {
	old := sseWriteTimeout
	sseWriteTimeout = 200 * time.Millisecond
	defer func() { sseWriteTimeout = old }()

	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done <- Stream(w, &frameGen{n: 5_000_000})
	}))
	defer srv.Close()

	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// 只连不读：服务端 socket 缓冲写满后 write/flush 阻塞 → 写超时 → Stream 返回错误。
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("慢客户端下 Stream 应因写超时返回错误（否则 goroutine 永久泄漏）")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("写超时未生效：Stream 仍在阻塞写")
	}
}

// 正常客户端不受影响：写超时是逐帧重置的，不会误杀长流。
func TestStreamWriteDeadlineDoesNotAffectFastClient(t *testing.T) {
	old := sseWriteTimeout
	sseWriteTimeout = 5 * time.Second
	defer func() { sseWriteTimeout = old }()
	rec := httptest.NewRecorder()
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	if err := Stream(rec, strings.NewReader(body)); err != nil {
		t.Fatalf("正常流不该报错: %v", err)
	}
	if !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("流尾缺 [DONE]: %q", rec.Body.String())
	}
}
