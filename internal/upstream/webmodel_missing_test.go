package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 网页腿的「模型不存在」判据。与 IsWebConversationLimit 同纪律：按业务码判，
// 不在文本里找子串——requestId / URL 里的数字会把额度问题误判成模型下线，
// 那样每天的打卡就会去试一个不存在的模型链，两侧都白跑。
func TestIsWebModelMissingByCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"400 + code 11102", 400, `{"code":11102,"msg":"model [hy3] service info not found"}`, true},
		{"200 envelope code 11102", 200, `{"code":11102,"msg":"model not found"}`, true},
		{"400 + code 14401", 400, `{"code":14401,"msg":"model missing"}`, true},
		{"400 + code 0 but msg says service info not found", 400, `{"code":0,"msg":"model service info not found"}`, true},
		{"10105 活跃上限不是模型问题", 429, `{"code":10105,"msg":"maximum number of active conversations"}`, false},
		{"6004 额度不是模型问题", 429, `{"code":6004,"msg":"quota exhausted"}`, false},
		{"requestId 里含 11102", 500, `{"code":10001,"msg":"boom","requestId":"r-11102-x"}`, false},
		{"非 JSON 文本里含 service info not found", 502, `bad gateway: service info not found`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
			_, err := c.CreateWebConversation(context.Background(), webTestAuth(), "Hi", "m")
			if err == nil {
				t.Fatal("want error")
			}
			if got := IsWebModelMissing(err); got != tc.want {
				t.Fatalf("IsWebModelMissing(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
	if IsWebModelMissing(nil) {
		t.Fatal("nil error is not a model-missing error")
	}
	// 非 webCodeError 的普通错误不得被判成模型不存在（否则任何网络抖动都会触发回退）。
	if IsWebModelMissing(context.DeadlineExceeded) {
		t.Fatal("deadline exceeded is not model-missing")
	}
}

// 回退链的每一档都必须是免费/0 倍率档：这条用例是给未来改清单的人看的——
// 国际版上 deepseek-v4.1-flash 是 $0.050，其余两档 free；只要有人往链里塞了
// 付费模型，打卡就会静默扣费，而这类问题在日志里完全看不出来。
func TestWebDailyModelsAreFreeTier(t *testing.T) {
	got := WebDailyModels()
	want := []string{"deepseek-v4.1-flash", "deepseek-v4-flash", "glm-5.3-flash"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("回退链变了：%v", got)
	}
	// 返回值必须是拷贝：调用方就地改不能污染包级清单。
	got[0] = "mutated"
	if WebDailyModels()[0] != "deepseek-v4.1-flash" {
		t.Fatal("WebDailyModels 必须返回拷贝，否则调用方能改坏全局链")
	}
}

// 建会话时 model 必须真的透传：此前恒为空 → 落硬编码 webDailyModel。回退链要能生效，
// 这个透传是前提（否则每档都变成同一个模型，链形同虚设）。
func TestCreateWebConversationSendsRequestedModel(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		bodies = append(bodies, string(buf))
		_, _ = w.Write([]byte(`{"code":0,"data":{"id":"conv-1"}}`))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), ChatBaseCN: srv.URL}
	if _, err := c.CreateWebConversation(context.Background(), webTestAuth(), "Hi", "glm-5.3-flash"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodies[0], `"model":"glm-5.3-flash"`) {
		t.Fatalf("请求体没带调用方指定的模型: %s", bodies[0])
	}
}
