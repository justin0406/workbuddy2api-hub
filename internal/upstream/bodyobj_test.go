package upstream

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// WB-23：ChatStreamContext 通过 ChatMeta.BodyObj 取用入站预解析对象，出站字节必须
// 与字节路径逐字节一致；memo miss 才取用，memo 命中不触碰 provider。
func TestChatStreamContextPreParsedBodyObj(t *testing.T) {
	var bodies [][]byte
	c := &Client{
		HTTP: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			if r.Header.Get("Content-Encoding") == "gzip" {
				zr, err := gzip.NewReader(bytes.NewReader(raw))
				if err != nil {
					t.Fatalf("gzip: %v", err)
				}
				raw, _ = io.ReadAll(zr)
				zr.Close()
			}
			bodies = append(bodies, raw)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			}, nil
		})},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
	a := &auth.Auth{UID: "u1", AccessToken: "at"}
	body := []byte(`{"model":"cn:glm-5.3","messages":[{"role":"system","content":"client sys"},{"role":"user","content":"hi"}],"max_tokens":100}`)
	metaPlain := ChatMeta{CacheKeyID: "sess-1", ConversationRequestID: "turn-1"}
	rc, status, _, err := c.ChatStreamContext(nil, a, body, "", metaPlain, nil)
	if err != nil || status != 200 {
		t.Fatalf("plain status=%d err=%v", status, err)
	}
	rc.Close()
	var takes atomic.Int32
	prov := &BodyObjProvider{Take: func() map[string]any {
		takes.Add(1)
		var obj map[string]any
		if err := json.Unmarshal(body, &obj); err != nil {
			return nil
		}
		return obj
	}}
	metaObj := ChatMeta{CacheKeyID: "sess-1", ConversationRequestID: "turn-1", BodyObj: prov}
	rc, status, _, err = c.ChatStreamContext(nil, a, body, "", metaObj, nil)
	if err != nil || status != 200 {
		t.Fatalf("obj status=%d err=%v", status, err)
	}
	rc.Close()
	if takes.Load() != 1 {
		t.Fatalf("provider Take 应调用 1 次, got %d", takes.Load())
	}
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("对象路径出站字节与字节路径不一致:\n plain=%s\n   obj=%s", bodies[0], bodies[1])
	}

	// memo 命中：不取用 provider。
	memo := &PreparedBodyMemo{}
	metaMemo := ChatMeta{CacheKeyID: "sess-1", ConversationRequestID: "turn-1", Memo: memo}
	rc, _, _, err = c.ChatStreamContext(nil, a, body, "", metaMemo, nil)
	if err != nil {
		t.Fatalf("warm memo err=%v", err)
	}
	rc.Close()
	takes.Store(0)
	metaMemo.BodyObj = prov
	for i := 0; i < 2; i++ {
		rc, _, _, err = c.ChatStreamContext(nil, a, body, "", metaMemo, nil)
		if err != nil {
			t.Fatalf("memo hit err=%v", err)
		}
		rc.Close()
	}
	if takes.Load() != 0 {
		t.Fatalf("memo 命中时不应调用 BodyObj.Take, got %d", takes.Load())
	}
}

// WB-23：prepareBodyObjConsole 与 prepareBodyOptConsole 出站字节逐字节一致。
func TestPrepareBodyObjMatchesBytes(t *testing.T) {
	bodies := []string{
		`{"model":"cn:glm-5.3","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`,
		`{"model":"kimi-k2","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":10}`,
	}
	for _, b := range bodies {
		body := []byte(b)
		efforts := map[string][]string{"glm-5.3": {"high", "low"}}
		old, req1, eff1 := prepareBodyOptConsole(body, true, false, efforts, nil, nil, "cn", nil, "u1", "conv", true, 0, "r1", "t1", "1.2.3", false, nil)
		var obj map[string]any
		if err := json.Unmarshal(body, &obj); err != nil {
			t.Fatal(err)
		}
		got, req2, eff2 := prepareBodyObjConsole(obj, body, true, false, efforts, nil, nil, "cn", nil, "u1", "conv", true, 0, "r1", "t1", "1.2.3", false, nil)
		if !bytes.Equal(old, got) || req1 != req2 || eff1 != eff2 {
			t.Errorf("body=%s\n old(%q,%q)=%s\n new(%q,%q)=%s", b, req1, eff1, old, req2, eff2, got)
		}
	}
}
