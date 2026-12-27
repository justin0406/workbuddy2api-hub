package panel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// writeJSON：不可序列化的值不能再回 200 空 body，必须 500 + 错误 JSON。
func TestWriteJSONMarshalFailureReturns500(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, map[string]any{"bad": make(chan int)})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("marshal 失败应回 500，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type 应为 application/json，实际 %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"ok":false`) || !strings.Contains(body, "error") {
		t.Fatalf("应返回错误 JSON，实际 %q", body)
	}
}

// 正常值行为不变。
func TestWriteJSONSuccess(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusCreated, map[string]any{"ok": true})
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("正常路径变化: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// decodeJSONBody：限长生效（超限报错）；strict 变体拒绝未知字段与多值 body。
func TestDecodeJSONBodyLimits(t *testing.T) {
	type req struct {
		Name string `json:"name"`
	}
	// 正常
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"name":"a"}`))
	var dst req
	if err := decodeJSONBody(rec, r, 64, &dst); err != nil || dst.Name != "a" {
		t.Fatalf("正常解码失败: %v %+v", err, dst)
	}
	// 超限（>64 字节）
	rec = httptest.NewRecorder()
	big := `{"name":"` + strings.Repeat("x", 200) + `"}`
	r = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(big))
	dst = req{}
	if err := decodeJSONBody(rec, r, 64, &dst); err == nil {
		t.Fatal("超过上限应报错")
	}
	// 空 body / nil body 返回 io.EOF
	r = httptest.NewRequest(http.MethodPost, "/x", nil)
	r.Body = nil
	if err := decodeJSONBody(httptest.NewRecorder(), r, 64, &dst); err != io.EOF {
		t.Fatalf("nil body 应返回 io.EOF，实际 %v", err)
	}
	// strict：未知字段报错
	var sreq struct {
		A string `json:"a"`
	}
	r = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":"1","b":2}`))
	if err := decodeJSONBodyStrict(httptest.NewRecorder(), r, 1<<10, &sreq); err == nil {
		t.Fatal("strict 应拒绝未知字段")
	}
	// strict：多值 body 报 errTrailingJSON
	r = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":"1"}{"a":"2"}`))
	if err := decodeJSONBodyStrict(httptest.NewRecorder(), r, 1<<10, &sreq); err != errTrailingJSON {
		t.Fatalf("strict 多值应返回 errTrailingJSON，实际 %v", err)
	}
	// readBodyLimit 截断读取
	r = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(strings.Repeat("ab", 100)))
	raw, err := readBodyLimit(r, 30)
	if err != nil || len(raw) != 30 {
		t.Fatalf("readBodyLimit 应截到 30 字节: n=%d err=%v", len(raw), err)
	}
}
