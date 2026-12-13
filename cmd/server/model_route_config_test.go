// model_route_config_test.go models.routes（按模型钉域）的解析、校验与热生效。
//
// 守三件事：
//  1. 归一化：匹配名与域都小写去空白、空条目丢弃；
//  2. 写错的条目在保存/启动时就点名（重复匹配名、非法域、全通配、缺 "="）；
//  3. 面板保存后写进 livecfg 快照，下一次裸名请求就用新规则。
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/scheduler"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

func TestNormalizeModelRoutes(t *testing.T) {
	got, err := normalizeModelRoutes([]string{"  Claude-* = GLOBAL ", "", "glm-5.3=cn"})
	if err != nil {
		t.Fatalf("合法条目不该报错：%v", err)
	}
	want := []string{"claude-*=global", "glm-5.3=cn"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}

	// 有序候选：去重保序，单目标仍是单目标。
	got, err = normalizeModelRoutes([]string{"Gemini-3-Pro=CN | global |cn"})
	if err != nil {
		t.Fatalf("多候选不该报错：%v", err)
	}
	if len(got) != 1 || got[0] != "gemini-3-pro=cn|global" {
		t.Fatalf("多候选归一化 got %v want [gemini-3-pro=cn|global]", got)
	}
	if got, err = normalizeModelRoutes([]string{"a=cn"}); err != nil || got[0] != "a=cn" {
		t.Fatalf("单目标应原样保留，got %v err=%v", got, err)
	}

	for _, tc := range []struct{ raw, wantMsg string }{
		{"claude", "不是「匹配名=域」格式"},
		{"=global", "不是「匹配名=域」格式"},
		{"claude-*=mars", "只支持 cn / global"},
		{"*=global", "通配覆盖全部模型"},
		// 候选里有一段落空：静默丢弃会让「配了 3 个」看起来只生效 2 个。
		{"claude-*=cn||global", "只支持 cn / global"},
		{"claude-*=cn,global", "只支持 cn / global"},
		{"claude-*=cn,auto", "只支持 cn / global"},
	} {
		if _, err := normalizeModelRoutes([]string{tc.raw}); err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
			t.Errorf("%q → %v，错误应含 %q", tc.raw, err, tc.wantMsg)
		}
	}

	// 重复匹配名会让「谁生效」变成 map 遍历顺序的偶然，必须拒。
	if _, err := normalizeModelRoutes([]string{"claude-*=cn", "CLAUDE-*=global"}); err == nil ||
		!strings.Contains(err.Error(), "重复") {
		t.Errorf("重复匹配名应报错，得到 %v", err)
	}
}

func TestConfigModelRoutesMap(t *testing.T) {
	cfg := Default()
	cfg.Models.Routes = []string{"Claude-*=Global", "glm-5.3=cn"}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	m := cfg.ModelRoutes()
	if len(m["claude-*"]) != 1 || m["claude-*"][0] != "global" {
		t.Fatalf("claude-* 应为 [global]，ModelRoutes()=%v", m)
	}
	if len(m["glm-5.3"]) != 1 || m["glm-5.3"][0] != "cn" {
		t.Fatalf("glm-5.3 应为 [cn]，ModelRoutes()=%v", m)
	}
	// 空表 → nil（不是空 map）：避免每个裸名请求都做一次无谓的 map 判定。
	empty := Default()
	if err := empty.normalize(); err != nil {
		t.Fatal(err)
	}
	if empty.ModelRoutes() != nil {
		t.Errorf("未配置时应返回 nil，得到 %v", empty.ModelRoutes())
	}
}

func TestSaveConfigModelRoutes(t *testing.T) {
	cfg := Default()
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	live := livecfg.New(livecfg.Snapshot{})
	p := pool.New("")
	defer p.Close()
	up := upstream.New()
	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up})

	if _, err := saveConfig([]byte(`{"models":{"routes":["Claude-*=GLOBAL"]}}`), path, live, p, up, sch, nil, nil, cfg); err != nil {
		t.Fatalf("save: %v", err)
	}
	if got := live.Load().ModelRoutes["claude-*"]; len(got) != 1 || got[0] != "global" {
		t.Fatalf("热快照里应是 claude-*→[global]，得到 %v", live.Load().ModelRoutes)
	}
	// 清空：规则随快照一起消失，裸名回到 models.bare_realm 的档位。
	if _, err := saveConfig([]byte(`{"models":{"routes":[]}}`), path, live, p, up, sch, nil, nil, cfg); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got := live.Load().ModelRoutes; len(got) != 0 {
		t.Fatalf("清空后应无规则，得到 %v", got)
	}
	// 非法域在保存时就拒绝，且错误点名 models.routes。
	if _, err := saveConfig([]byte(`{"models":{"routes":["claude-*=auto"]}}`), path, live, p, up, sch, nil, nil, cfg); err == nil {
		t.Fatal("非法域应保存失败")
	} else if !strings.Contains(err.Error(), "models.routes") {
		t.Fatalf("错误应点名 models.routes，得到 %v", err)
	}
}
