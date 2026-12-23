package server

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 序列化失败不得写出 `null`：必须回 500 + 错误体（客户端不会把 null 当成功结果）。
func TestWriteJSONMarshalError(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, map[string]any{"bad": math.Inf(1)})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("序列化失败应回 500，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if body == "null" || !strings.Contains(body, "serialization failed") {
		t.Fatalf("响应体应是错误体而非 null，实际 %q", body)
	}
}

// 正常路径不受影响。
func TestWriteJSONOK(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusCreated, map[string]any{"ok": true})
	if rec.Code != http.StatusCreated || rec.Body.String() != `{"ok":true}` {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}
}
