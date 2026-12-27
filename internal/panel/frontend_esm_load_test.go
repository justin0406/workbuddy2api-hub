package panel

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestAppJSRealESMLoad 用 Node 原生 ES modules 加载真实 app.js + js/*.js 模块图
// （不经过测试合并器），抓显式 import/export 迁移后的三类错误：
//   - 漏 import / 名字拼错（ReferenceError）；
//   - 循环依赖在求值期踩 TDZ；
//   - 对 import 进来的绑定赋值（ESM 只读视图，精确报错
//     "Assignment to constant variable" —— 跨模块共享可变状态必须走 setter）。
//
// 每个 hash 让 core 的首屏路由在全部模块求值完成后跑一遍；合并源码 smoke 与
// 真实模块图是两套口径，都要守。无 node 环境跳过（与其余前端用例一致）。
func TestAppJSRealESMLoad(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; real ESM load test skipped")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type":"module"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	appSrc, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.js"), appSrc, 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("js")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "js"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".js" {
			continue
		}
		b, err := os.ReadFile(filepath.Join("js", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "js", e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// loader.mjs：在 import app.js 之前铺好 DOM/浏览器桩（全局只读属性用 defineProperty）。
	loader := `const realSetTimeout = globalThis.setTimeout, realSetInterval = globalThis.setInterval, realClearInterval = globalThis.clearInterval;
const inert = new Proxy(function () {}, {
  get(t, k) { if (k === Symbol.toPrimitive) return () => ''; if (k === 'then') return undefined; return inert; },
  set() { return true; }, apply() { return inert; }, construct() { return inert; }, has() { return true; },
});
const store = {};
const def = (k, v) => Object.defineProperty(globalThis, k, { value: v, configurable: true, writable: true });
def('localStorage', { getItem: k => (k in store ? store[k] : null), setItem: (k, v) => { store[k] = String(v); }, removeItem: k => { delete store[k]; } });
def('location', { hash: process.env.SMOKE_HASH || '#taskscenter', reload() {} });
def('history', { replaceState() {}, pushState() {} });
def('navigator', { clipboard: { writeText: () => Promise.resolve() } });
def('document', {
  querySelectorAll: () => [], querySelector: () => inert, getElementById: () => inert,
  addEventListener() {}, documentElement: inert, head: inert, body: inert,
  createElement: () => inert, cookie: '', visibilityState: 'visible', hidden: false,
});
def('window', globalThis);
def('addEventListener', () => {});
def('removeEventListener', () => {});
def('matchMedia', () => ({ matches: false, addEventListener() {} }));
def('fetch', () => new Promise(() => {}));
def('confirm', () => false);
def('alert', () => {});
def('setInterval', (fn, ms) => { const id = realSetInterval(fn, ms); if (id && id.unref) id.unref(); return id; });
def('clearInterval', id => realClearInterval(id));
def('setTimeout', (fn, ms) => { const id = realSetTimeout(fn, ms); if (id && id.unref) id.unref(); return id; });
process.on('unhandledRejection', e => { console.log('UNHANDLED', e && e.stack ? e.stack : e); });
await import(new URL('./app.js', import.meta.url));
realSetTimeout(() => { console.log('ESM LOAD OK'); process.exit(0); }, 80);
`
	loaderPath := filepath.Join(dir, "loader.mjs")
	if err := os.WriteFile(loaderPath, []byte(loader), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"#accounts", "#taskscenter", "#usage", "#models", "#config", "#logs", "#packages", "#balhist", "#modelrules", "#modellimits", "#proxies", "#quotascan", "#agents"} {
		cmd := exec.Command(node, loaderPath)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "SMOKE_HASH="+hash)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("真实 ESM 模块图加载 %s 失败: %v\n%s", hash, err, out.String())
		}
		if !bytes.Contains(out.Bytes(), []byte("ESM LOAD OK")) || bytes.Contains(out.Bytes(), []byte("UNHANDLED")) {
			t.Fatalf("真实 ESM 模块图加载 %s 未通过:\n%s", hash, out.String())
		}
	}
}
