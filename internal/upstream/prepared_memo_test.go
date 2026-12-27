package upstream

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// WB-17：同账号同 body 的重试命中请求级 memo，prepareBody 只跑一次、gzip 字节复用；
// 换 body 或换账号必然 miss 重算。
func TestPreparedBodyMemoReusesPrepareAndGzip(t *testing.T) {
	var bodies [][]byte
	var encodings []string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, b)
		encodings = append(encodings, r.Header.Get("Content-Encoding"))
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}, nil
	})
	long := strings.Repeat("历史消息内容 ", 200)
	body := []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"` + long + `"}]}`)
	a1 := &auth.Auth{UID: "u1", AccessToken: "at"}
	a2 := &auth.Auth{UID: "u2", AccessToken: "at"}
	memo := &PreparedBodyMemo{}
	meta := ChatMeta{Memo: memo, CacheKeyID: "sess-1", ConversationRequestID: "turn-1"}

	ResetPrepareBodyParseCount()
	for i := 0; i < 2; i++ {
		rc, status, _, err := c.ChatStreamContext(nil, a1, body, "", meta, nil)
		if err != nil || status != 200 {
			t.Fatalf("call %d status=%d err=%v", i, status, err)
		}
		rc.Close()
	}
	if n := PrepareBodyParseCount(); n != 1 {
		t.Fatalf("同账号同 body 重试应复用 memo（prepareBody 1 次），got %d", n)
	}
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("重试出站 body 必须与首发逐字节一致")
	}
	if encodings[0] != "gzip" || encodings[1] != "gzip" {
		t.Fatalf("大 body 应走 gzip 且复用同一压缩结果: %v", encodings)
	}

	// 换 body → miss 重算。
	body2 := []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"another ` + long + `"}]}`)
	rc, status, _, err := c.ChatStreamContext(nil, a1, body2, "", meta, nil)
	if err != nil || status != 200 {
		t.Fatalf("body2 status=%d err=%v", status, err)
	}
	rc.Close()
	if n := PrepareBodyParseCount(); n != 2 {
		t.Fatalf("换 body 应重算 prepareBody，got %d", n)
	}

	// 换账号（同 body）→ miss 重算（cache uid/trace 都按账号派生）。
	rc, status, _, err = c.ChatStreamContext(nil, a2, body2, "", meta, nil)
	if err != nil || status != 200 {
		t.Fatalf("a2 status=%d err=%v", status, err)
	}
	rc.Close()
	if n := PrepareBodyParseCount(); n != 3 {
		t.Fatalf("换账号应重算 prepareBody，got %d", n)
	}
}
