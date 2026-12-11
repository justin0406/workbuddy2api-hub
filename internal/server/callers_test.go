package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// 多调用方身份（M3）。守三条：
//  1. 空表 = 零行为变化（只认全局 key）；
//  2. 具名 key 走自己的限流，全局 key 不受限；
//  3. 热重载换 key 立刻生效、同名窗口不清零。

func newCallerTestHandler(limits []CallerLimit, apiKey string) *Handler {
	h := NewHandler(Config{APIKey: apiKey, Callers: limits})
	return h
}

func callerReq(key string) *http.Request {
	r := httptest.NewRequest("GET", "/v1/models", nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	return r
}

func TestCallersEmptyKeepsGlobalKeyOnly(t *testing.T) {
	h := newCallerTestHandler(nil, "sk-global")
	h.mux = http.NewServeMux() // 只验 withAuth 这一层
	h.mux.HandleFunc("GET /v1/models", h.withAuth(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	ok := httptest.NewRecorder()
	h.mux.ServeHTTP(ok, callerReq("sk-global"))
	if ok.Code != http.StatusOK {
		t.Fatalf("全局 key 应放行，got %d", ok.Code)
	}
	rr := httptest.NewRecorder()
	h.mux.ServeHTTP(rr, callerReq("sk-other"))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("未配置 callers 时别的 key 应 401，got %d", rr.Code)
	}
}

func TestCallersNamedKeyAndGlobalBothPass(t *testing.T) {
	h := newCallerTestHandler([]CallerLimit{
		{Name: "claude-code", Key: "sk-cc", RPM: 2},
	}, "sk-global")
	h.mux = http.NewServeMux()
	h.mux.HandleFunc("GET /v1/models", h.withAuth(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	for _, key := range []string{"sk-cc", "sk-global"} {
		rr := httptest.NewRecorder()
		h.mux.ServeHTTP(rr, callerReq(key))
		if rr.Code != http.StatusOK {
			t.Fatalf("key %q 应放行，got %d", key, rr.Code)
		}
	}
	rr := httptest.NewRecorder()
	h.mux.ServeHTTP(rr, callerReq("sk-unknown"))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("未知 key 应 401，got %d", rr.Code)
	}
}

func TestCallerRPMRejectsAfterLimit(t *testing.T) {
	h := newCallerTestHandler([]CallerLimit{
		{Name: "bot", Key: "sk-bot", RPM: 2},
	}, "sk-global")

	// 全局 key 不受 bot 的限流影响：刷 5 次都该过（证明确实是按身份分开算的）。
	for i := 0; i < 5; i++ {
		if _, err := h.callers.admit("missing"); err != nil {
			t.Fatalf("未知名不该被限流：%v", err)
		}
	}
	for i := 0; i < 2; i++ {
		rel, err := h.callers.admit("bot")
		if err != nil {
			t.Fatalf("第 %d 次不该被拒：%v", i+1, err)
		}
		rel()
	}
	if _, err := h.callers.admit("bot"); err == nil {
		t.Fatal("超过 rpm=2 后第 3 次必须被拒")
	}
	st := h.callers.stats()
	if len(st) != 1 || st[0].Rejected != 1 {
		t.Fatalf("拒绝计数应为 1，got %+v", st)
	}
	if st[0].RPMUsed != 2 {
		t.Fatalf("窗口内放行数应为 2，got %d", st[0].RPMUsed)
	}
}

func TestCallerInFlightRejectsAndReleases(t *testing.T) {
	g := newCallerGates([]CallerLimit{{Name: "c", Key: "k", MaxInFlight: 1}})
	rel, err := g.admit("c")
	if err != nil {
		t.Fatalf("首个请求应放行：%v", err)
	}
	if _, err := g.admit("c"); err == nil {
		t.Fatal("在途已满时第二个必须被拒")
	}
	rel()
	rel() // 幂等：多调一次不能把在途数减成 -1
	rel2, err := g.admit("c")
	if err != nil {
		t.Fatalf("释放后应重新放行：%v", err)
	}
	rel2()
	if got := g.stats()[0].InFlight; got != 0 {
		t.Fatalf("在途应归零，got %d", got)
	}
}

func TestCallersHotReloadKeepsWindow(t *testing.T) {
	g := newCallerGates([]CallerLimit{{Name: "c", Key: "k1", RPM: 2}})
	for i := 0; i < 2; i++ {
		if _, err := g.admit("c"); err != nil {
			t.Fatalf("第 %d 次不该被拒：%v", i+1, err)
		}
	}
	// 换 key、放宽 rpm：窗口应保留（否则每次面板保存都等于给所有人放一次行）。
	g.replace([]CallerLimit{{Name: "c", Key: "k2", RPM: 5}})
	if g.stats()[0].RPMUsed != 2 {
		t.Fatalf("热重载不该丢弃滑窗，got %d", g.stats()[0].RPMUsed)
	}
	if name, ok := g.identify(callerReq("k1")); ok {
		t.Fatalf("旧 key 应失效，却认成了 %q", name)
	}
	if name, ok := g.identify(callerReq("k2")); !ok || name != "c" {
		t.Fatalf("新 key 应生效，got (%q,%v)", name, ok)
	}
}

func TestCallersConcurrentAdmitIsSafe(t *testing.T) {
	g := newCallerGates([]CallerLimit{{Name: "c", Key: "k", RPM: 100, MaxInFlight: 100}})
	var wg sync.WaitGroup
	allowed := int64(0)
	var mu sync.Mutex
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := g.admit("c")
			if err != nil {
				return
			}
			mu.Lock()
			allowed++
			mu.Unlock()
			rel()
		}()
	}
	wg.Wait()
	if allowed != 100 {
		t.Fatalf("rpm=100 时并发 200 次应恰好放行 100，got %d", allowed)
	}
	if got := g.stats()[0].InFlight; got != 0 {
		t.Fatalf("全部释放后在途应归零，got %d", got)
	}
}

func TestCallersStatusExposes(t *testing.T) {
	h := NewHandler(Config{
		APIKey:  "sk-g",
		Callers: []CallerLimit{{Name: "a", Key: "k", RPM: 3}},
		Pool:    testPoolWith(),
	})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/status", nil)
	req.Header.Set("Authorization", "Bearer sk-g") // /status 要鉴权，与生产同口径
	h.mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("/status 应 200，got %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), `"callers"`) ||
		!strings.Contains(rr.Body.String(), `"name":"a"`) {
		t.Fatalf("/status 未暴露 callers：%s", rr.Body.String()[:200])
	}
	if !strings.Contains(rr.Body.String(), `"rpm":3`) {
		t.Fatal("/status 应带 rpm 上限，运维要能对上配置")
	}
}
