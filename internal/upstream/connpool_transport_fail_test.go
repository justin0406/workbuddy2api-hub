package upstream

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// 本文件锁死「传输层失败后清的是这个账号实际走的那条通道」：
//
// 分池开启（conn_pool_per_credential=true，生产默认）时请求走按凭据派生的
// Transport，清基座等于清错对象 —— 坏连接留在派生池里，下一个请求继续捡到它。
// 之前的实现两处都写死 roundTripCloseIdle(c.chatHTTP().Transport)，该路径下是空操作。

// TestChatStreamTransportErrorClosesCredentialPool 传输失败后只回收该账号的派生池。
func TestChatStreamTransportErrorClosesCredentialPool(t *testing.T) {
	c := New()
	c.ConfigureConnPool(true, 0, 0)
	// 基座换成「一拨号就失败」的 Transport，派生池 Clone 它 → 请求必走传输层失败分支。
	c.connPools.SetBase(&http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dial refused (test)")
		},
	})
	a := &auth.Auth{UID: "u-1", AccessToken: "at", ExpiresAt: 9999999999, Domain: "www.workbuddy.cn"}
	c.connPools.transport(credKey(a))
	c.connPools.transport("other-account")
	if n := c.connPools.size(); n != 2 {
		t.Fatalf("前置条件：应有 2 个派生池，实际 %d", n)
	}

	if _, _, _, err := c.ChatStreamContext(context.Background(), a,
		[]byte(`{"model":"m","messages":[]}`), "", ChatMeta{Model: "m"}, nil); err == nil {
		t.Fatal("传输层失败必须返回错误")
	}
	if e := c.connPools.entries[credKey(a)]; e != nil {
		t.Fatal("失败账号的派生池必须被回收（坏连接不能留给下一个请求）")
	}
	if e := c.connPools.entries["other-account"]; e == nil {
		t.Fatal("别人的池不能被牵连清掉")
	}
}

// countingIdler 记录 CloseIdleConnections 被调了几次。
type countingIdler struct {
	closed atomic.Int32
}

func (c *countingIdler) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("transport down (test)")
}

func (c *countingIdler) CloseIdleConnections() { c.closed.Add(1) }

// TestCloseIdleForFallsBackToBase 未分池时回落清基座（保持改动前行为）。
func TestCloseIdleForFallsBackToBase(t *testing.T) {
	c := New() // 分池默认关闭
	rt := &countingIdler{}
	c.ChatHTTP.Transport = rt
	c.CloseIdleFor(&auth.Auth{UID: "u-1", AccessToken: "at"})
	if n := rt.closed.Load(); n != 1 {
		t.Fatalf("未分池时应清基座一次，实际 %d", n)
	}
	// nil 账号（匿名探活）同样走基座。
	c.CloseIdleFor(nil)
	if n := rt.closed.Load(); n != 2 {
		t.Fatalf("匿名请求应同样清基座，实际累计 %d", n)
	}
}
