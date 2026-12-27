package panel

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestImportCockpitRejectsOversizedBody 总 body 超过 4 MiB+余量必须直接 413，
// 不能先无界读入/落临时文件再在逐文件判限时回 400。
func TestImportCockpitRejectsOversizedBody(t *testing.T) {
	e := newImportPreviewEnv(t)
	huge := bytes.Repeat([]byte("x"), wbTransferInputBytes+(1<<20))
	code, out := e.postFields(t, nil, map[string][]byte{"big.json": huge})
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d want 413（body=%s）", code, out)
	}
	if e.upstreamHits.Load() != 0 {
		t.Fatalf("超限请求不该触发上游调用，实际 %d 次", e.upstreamHits.Load())
	}
}

// TestImportCockpitFollowUpBoundedConcurrency follow-up 改为 3 并发：
// 6 个新号的 follow-up 并发峰值必须恰好是有界并发数 3（不是串行 1，也不是 6）。
func TestImportCockpitFollowUpBoundedConcurrency(t *testing.T) {
	var cur, max int32
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc2(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&cur, 1)
			for {
				m := atomic.LoadInt32(&max)
				if n <= m || atomic.CompareAndSwapInt32(&max, m, n) {
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
			atomic.AddInt32(&cur, -1)
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":404,"msg":"not found"}`)),
			}, nil
		})},
		ChatBaseCN: "https://cn.example", WebBaseCN: "https://cn.example", BillingBaseCN: "https://cn.example",
	}
	dir := t.TempDir()
	p := New(Config{Pool: pool.New(""), Upstream: up, AuthDir: dir})

	rows := make([]map[string]any, 0, 6)
	for i := 0; i < 6; i++ {
		rows = append(rows, map[string]any{
			"uid": "imp" + string(rune('a'+i)), "access_token": "at", "refresh_token": "rt",
			"expires_at": time.Now().Add(time.Hour).UnixMilli(),
		})
	}
	raw, _ := json.Marshal(rows)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "accounts.json")
	_, _ = fw.Write(raw)
	_ = mw.Close()
	req := newLoopbackRequest("POST", "/panel/api/import/cockpit", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		p.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("导入请求超时")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&max); got != int32(importFollowUpConcurrency) {
		t.Fatalf("follow-up 并发峰值 = %d want %d", got, importFollowUpConcurrency)
	}
}
