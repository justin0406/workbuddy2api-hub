package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// deadlineRW 记录 ResponseController 穿透适配层后调用到的 SetWriteDeadline。
type deadlineRW struct {
	http.ResponseWriter
	set chan time.Time
}

func (d *deadlineRW) SetWriteDeadline(t time.Time) error {
	select {
	case d.set <- t:
	default:
	}
	return nil
}

// responsesWriter / messagesWriter 必须实现 Unwrap，让 TouchWriteDeadline 等
// ResponseController 调用穿透到连接层（否则对这两个协议静默 no-op，只能靠 emit
// 自己补设，新增写路径忘补就丢慢客户端保护）。
func TestProtocolWritersUnwrapForWriteDeadline(t *testing.T) {
	for name, rw := range map[string]http.ResponseWriter{
		"responses": &responsesWriter{ResponseWriter: &deadlineRW{ResponseWriter: httptest.NewRecorder(), set: make(chan time.Time, 1)}},
		"messages":  &messagesWriter{ResponseWriter: &deadlineRW{ResponseWriter: httptest.NewRecorder(), set: make(chan time.Time, 1)}},
	} {
		base := rw.(interface{ Unwrap() http.ResponseWriter }).Unwrap().(*deadlineRW)
		upstream.TouchWriteDeadline(rw)
		select {
		case dl := <-base.set:
			if dl.IsZero() {
				t.Errorf("%s: SetWriteDeadline 收到零值", name)
			}
		default:
			t.Errorf("%s: TouchWriteDeadline 未穿透到连接层（缺 Unwrap）", name)
		}
	}
}
