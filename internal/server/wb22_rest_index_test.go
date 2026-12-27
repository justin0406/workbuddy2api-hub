package server

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
)

// WB-22：responsesWriter / messagesWriter 的双下标 rest 缓冲在任意切分写入下必须
// 逐帧产出与整段写入一致的事件流，且长流后底层数组会回收（不会无限前移）。
func TestResponsesWriterRestDoubleIndexSplitWrites(t *testing.T) {
	streamFrames := strings.Join([]string{
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"content":"你"}}]}` + "\n\n",
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"content":"好"}}]}` + "\n\n",
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	rec := httptest.NewRecorder()
	rw := &responsesWriter{ResponseWriter: rec, stream: true}
	rw.Header().Set("Content-Type", "text/event-stream")
	// 3 字节一片写：强制 \n\n 跨写边界、多次 compaction。
	for i := 0; i < len(streamFrames); i += 3 {
		end := i + 3
		if end > len(streamFrames) {
			end = len(streamFrames)
		}
		if _, err := rw.Write([]byte(streamFrames[i:end])); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	rw.finish()
	out := rec.Body.String()
	if !strings.Contains(out, "response.completed") || !strings.Contains(out, `"text":"你好"`) && !strings.Contains(out, `你好`) {
		t.Fatalf("事件流异常: %s", out)
	}
	if rw.restOff > len(rw.rest) {
		t.Fatalf("restOff=%d > len=%d", rw.restOff, len(rw.rest))
	}
}

func TestMessagesWriterRestDoubleIndexSplitWrites(t *testing.T) {
	streamFrames := strings.Join([]string{
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"content":"你"}}]}` + "\n\n",
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{"content":"好"}}]}` + "\n\n",
		`data: {"id":"c1","model":"glm-5.2","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	rec := httptest.NewRecorder()
	mw := &messagesWriter{ResponseWriter: rec, stream: true}
	mw.Header().Set("Content-Type", "text/event-stream")
	for i := 0; i < len(streamFrames); i += 3 {
		end := i + 3
		if end > len(streamFrames) {
			end = len(streamFrames)
		}
		if _, err := mw.Write([]byte(streamFrames[i:end])); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	mw.finish()
	out := rec.Body.String()
	if !strings.Contains(out, "message_stop") {
		t.Fatalf("事件流异常: %s", out)
	}
	if bytes.Contains([]byte(out), []byte("data: {")) && strings.Contains(out, "response.") {
		t.Fatalf("归错协议: %s", out)
	}
}

// 直接验证双下标缓冲在大量帧后不泄漏已消费前缀：全部消费后 rest 清空且 restOff=0。
func TestResponsesWriterRestCompactsAfterFullConsume(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := &responsesWriter{ResponseWriter: rec, stream: true}
	rw.Header().Set("Content-Type", "text/event-stream")
	frame := "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n"
	for i := 0; i < 200; i++ {
		if _, err := rw.Write([]byte(frame)); err != nil {
			t.Fatalf("write: %v", err)
		}
		if len(rw.rest) > 2*len(frame) || cap(rw.rest) > 8*len(frame) {
			t.Fatalf("第 %d 帧后 rest 未回收: len=%d cap=%d", i, len(rw.rest), cap(rw.rest))
		}
	}
	if len(rw.rest) != 0 || rw.restOff != 0 {
		t.Fatalf("全部消费后应清空: len=%d off=%d", len(rw.rest), rw.restOff)
	}
}
