package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

// WB-24：readBody 设置独立 60s 读体 deadline，读完清零（不把期限留给后续请求）。
func TestReadBodySetsAndClearsIndependentDeadline(t *testing.T) {
	h := NewHandler(Config{MaxPayloadBytes: 64 << 10})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
	w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	start := time.Now()
	if _, berr := h.readBody(w, req); berr != nil {
		t.Fatalf("readBody: %v", berr)
	}
	if len(w.deadlines) != 2 {
		t.Fatalf("应设置 1 次读体 deadline 并清零 1 次，got %v", w.deadlines)
	}
	if d := w.deadlines[0].Sub(start); d < readBodyDeadline-2*time.Second || d > readBodyDeadline+2*time.Second {
		t.Fatalf("读体 deadline 应约为 %v，got %v", readBodyDeadline, d)
	}
	if !w.deadlines[1].IsZero() {
		t.Fatalf("读完应清零读体 deadline，got %v", w.deadlines[1])
	}
	// readBodyDeadline 取 60s（不依赖全局 ReadTimeout 300s）。
	if readBodyDeadline != 60*time.Second {
		t.Fatalf("readBodyDeadline=%v want 60s", readBodyDeadline)
	}
}

// 不支持 SetReadDeadline 的 ResponseWriter 不得影响既有读体行为。
func TestReadBodyIgnoresUnsupportedDeadline(t *testing.T) {
	h := NewHandler(Config{MaxPayloadBytes: 64 << 10})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	rec := httptest.NewRecorder() // 未实现 SetReadDeadline → ErrNotSupported
	got, berr := h.readBody(rec, req)
	if berr != nil || string(got) != `{"model":"m"}` {
		t.Fatalf("got=%q berr=%v", got, berr)
	}
	_ = http.StatusOK
}
