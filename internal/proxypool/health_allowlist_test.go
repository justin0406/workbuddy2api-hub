package proxypool

import "testing"

// 健康检查 URL 只放行上游自己的域：探测是经代理节点发出的，任意地址等于
// 「用任意出口打任意目标」（内网地址、云元数据端点都够得着）。
func TestHealthURLHostAllowlist(t *testing.T) {
	t.Setenv("WB2A_PROXY_HEALTH_HOSTS", "") // 不带测试豁免，按生产白名单判
	ok := []string{
		"https://www.workbuddy.cn/",
		"https://www.codebuddy.ai/",
		"https://www.workbuddy.ai/",
		"http://api.workbuddy.cn/health",
	}
	for _, u := range ok {
		s := DefaultSettings()
		s.URL = u
		if err := s.validate(); err != nil {
			t.Errorf("%s 应通过: %v", u, err)
		}
	}
	bad := []string{
		"http://127.0.0.1:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/",
		"https://evil.example.com/",
		"https://workbuddy.cn.evil.com/",
	}
	for _, u := range bad {
		s := DefaultSettings()
		s.URL = u
		if err := s.validate(); err == nil {
			t.Errorf("%s 应被白名单拦下", u)
		}
	}
}

// 从磁盘读回的既有设置：域名不在白名单只打 WARN，不拒绝（不因收紧而启动失败）。
func TestHealthURLLoadedOnlyWarns(t *testing.T) {
	t.Setenv("WB2A_PROXY_HEALTH_HOSTS", "")
	s := DefaultSettings()
	s.URL = "http://10.0.0.5:8080/"
	if err := s.validateLoaded(); err != nil {
		t.Fatalf("读回路径不应拒绝既有配置: %v", err)
	}
	if err := s.validate(); err == nil {
		t.Fatal("新写入仍应被白名单拦下")
	}
}
