package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
)

// TestAppJSThemeThreeStateCycle 主题按钮必须是真的三态（跟随系统 → 浅色 → 深色 →
// 跟随系统），且只在「跟随系统」时响应系统换色（issue #389：按钮文案写三态、
// 实际两态翻转，点过之后再也回不到 auto；系统换色页面也不跟）。
func TestAppJSThemeThreeStateCycle(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; theme cycle test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* ── 主题');
const end = src.indexOf('/* ── 手机抽屉导航');
if (start < 0 || end < 0) throw new Error('theme block not found');
const slice = src.slice(start, end);

function make(initial, systemLight) {
  const listeners = [];
  const mq = { matches: systemLight, addEventListener: (ev, fn) => listeners.push(fn) };
  const els = { btnTheme: { title: '' }, icoTheme: { innerHTML: '' } };
  const ctx = {
    matchMedia: () => mq,
    document: { documentElement: { dataset: {} } },
    $: id => els[id] || null,
    localStorage: { setItem: (k, v) => { ctx.stored = v; } },
    theme: initial, LS_THEME: 'wb2api.theme', stored: null,
  };
  vm.createContext(ctx);
  vm.runInContext(slice, ctx);
  return { ctx, mq, els, listeners };
}

const auto = make('auto', false);          // 首访：跟随系统（深色）
const first = auto.ctx.document.documentElement.dataset.theme;
const autoTitle = auto.els.btnTheme.title;

auto.els.btnTheme.onclick();               // 系统 → 浅色
const l1 = auto.ctx.theme, d1 = auto.ctx.document.documentElement.dataset.theme,
      s1 = auto.ctx.stored, t1 = auto.els.btnTheme.title;

auto.els.btnTheme.onclick();               // 浅色 → 深色
const l2 = auto.ctx.theme, d2 = auto.ctx.document.documentElement.dataset.theme, s2 = auto.ctx.stored;

auto.els.btnTheme.onclick();               // 深色 → 回到跟随系统
const l3 = auto.ctx.theme, d3 = auto.ctx.document.documentElement.dataset.theme, s3 = auto.ctx.stored;

auto.mq.matches = true;                    // 系统换成浅色（当前是 auto，必须跟）
auto.listeners.forEach(fn => fn());
const followed = auto.ctx.document.documentElement.dataset.theme;

auto.els.btnTheme.onclick();               // 现在显式浅色
const d4 = auto.ctx.document.documentElement.dataset.theme;
auto.mq.matches = false;                   // 系统再换回深色（显式选择不该被抢）
auto.listeners.forEach(fn => fn());
const explicitKept = auto.ctx.document.documentElement.dataset.theme;

process.stdout.write(JSON.stringify({
  firstDark: first === 'dark',
  autoTitled: autoTitle.startsWith('跟随系统'),
  toLight: l1 === 'light' && d1 === 'light' && s1 === 'light' && t1.includes('深色'),
  toDark: l2 === 'dark' && d2 === 'dark' && s2 === 'dark',
  backToAuto: l3 === 'auto' && d3 === 'dark' && s3 === 'auto',
  systemFollowed: followed === 'light',
  explicitKept: d4 === 'light' && explicitKept === 'light',
}));`
	f, err := os.CreateTemp(t.TempDir(), "theme-cycle-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, f.Name(), panelJSBundlePath(t)).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	var got struct {
		FirstDark      bool `json:"firstDark"`
		AutoTitled     bool `json:"autoTitled"`
		ToLight        bool `json:"toLight"`
		ToDark         bool `json:"toDark"`
		BackToAuto     bool `json:"backToAuto"`
		SystemFollowed bool `json:"systemFollowed"`
		ExplicitKept   bool `json:"explicitKept"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
	if !got.FirstDark || !got.AutoTitled || !got.ToLight || !got.ToDark || !got.BackToAuto {
		t.Fatalf("三态循环不完整（跟随系统 → 浅色 → 深色 → 跟随系统）：%+v", got)
	}
	if !got.SystemFollowed {
		t.Fatal("auto 态下系统换色必须跟着变")
	}
	if !got.ExplicitKept {
		t.Fatal("显式浅/深色下系统换色不该抢走用户的选择")
	}
}
