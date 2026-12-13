// 媒体派发的保留线保护（handler 侧）：选到号之后、打上游之前，用该号在该模型上
// 观测到的峰值成本预检一次。余额 150 / 保留 100 的号接一单 128 分的视频会落到 22，
// 之后 chat 被硬线整号摘掉；这里要求「不进上游、直接 429 reserve_protected」。
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// 出图：峰值样本 128 > 余额 150 - 保留 100，必须在派发前拦下来。
func TestImagesReserveProtectionSkipsDispatch(t *testing.T) {
	f := &imageFake{status: 200, body: imageOK}
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.SetReserveCredits(100)
	p.SetCredits("g1", 150, 5000)
	p.NoteMediaSpend("g1", "hunyuan-image-alpha", 128)

	h := NewHandler(Config{Pool: p, Upstream: f.client()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"global:hunyuan-image-alpha","prompt":"一只猫"}`)))

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("越保留线应回 429，got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "reserve_protected") {
		t.Fatalf("错误码应是 reserve_protected，got %s", rec.Body.String())
	}
	if len(f.paths) != 0 {
		t.Fatalf("被拦的账号不该打上游，实际请求了 %v", f.paths)
	}
}

// 同一条链路，余额够时不拦：150 - 5.71 = 144.29 > 100。
func TestImagesReserveProtectionAllowsAffordableCall(t *testing.T) {
	f := &imageFake{status: 200, body: imageOK}
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.SetReserveCredits(100)
	p.SetCredits("g1", 150, 5000)
	p.NoteMediaSpend("g1", "hunyuan-image-alpha", 5.71)

	h := NewHandler(Config{Pool: p, Upstream: f.client()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"global:hunyuan-image-alpha","prompt":"一只猫"}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("够付应放行，got %d body=%s", rec.Code, rec.Body.String())
	}
	if len(f.paths) != 1 {
		t.Fatalf("应打一次上游，实际 %v", f.paths)
	}
	// 成功之后峰值被记账，供下一次预检使用。
	if got := p.MediaPeak("g1", "hunyuan-image-alpha"); got < 5.71 {
		t.Fatalf("成功派发后应记峰值，got %v", got)
	}
}

// 视频提交同样先预检：不预检的话一单 128 分就能把保留线打穿。
func TestVideosReserveProtectionSkipsDispatch(t *testing.T) {
	f := &videoFake{}
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.ai"})
	p.SetReserveCredits(100)
	p.SetCredits("g1", 150, 5000)
	p.NoteMediaSpend("g1", "kling-v2", 128)

	h := NewHandler(Config{Pool: p, Upstream: f.client()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/videos/generations",
		strings.NewReader(`{"model":"global:kling-v2","prompt":"海边"}`)))

	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "reserve_protected") {
		t.Fatalf("越保留线应回 429 reserve_protected，got %d %s", rec.Code, rec.Body.String())
	}
	f.mu.Lock()
	n := len(f.calls)
	f.mu.Unlock()
	if n != 0 {
		t.Fatalf("被拦的账号不该打上游，实际 %d 次", n)
	}
}
