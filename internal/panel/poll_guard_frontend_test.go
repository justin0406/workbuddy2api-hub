package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestAppJSPollLoadersHaveGenerationGuards 5s 轮询的 loader 必须有在途/世代守卫：
// 慢响应或后台标签恢复时，旧响应不能覆盖新响应。
func TestAppJSPollLoadersHaveGenerationGuards(t *testing.T) {
	src := readPanelJS(t)
	for _, want := range []string{
		"const gen = ++overviewSeq;",
		"if (gen !== overviewSeq) return;",
		"const gen = ++eventsLoadSeq;",
		"if (gen !== eventsLoadSeq) return;",
		"const gen = ++sysLogSeq;",
		"if (gen !== sysLogSeq) return;",
		"const gen = ++errLoadSeq;",
		"if (gen !== errLoadSeq) return;",
		"const gen = ++mrlLoadSeq;",
		"if (gen !== mrlLoadSeq) return;",
		"if (taskJobsLoading) return;",
		"if (proxyLoading) return;",
		"if (liveLoading) return;",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("前端轮询 loader 缺少守卫片段：%q", want)
		}
	}
}

// TestAppJSPollTablesUseSetHTML 错误汇总表 / 模型限流表必须走 setHTML（内容不变不碰 DOM）。
func TestAppJSPollTablesUseSetHTML(t *testing.T) {
	src := readPanelJS(t)
	blockBetween := func(startAnchor, endAnchor string) string {
		s := strings.Index(src, startAnchor)
		e := strings.Index(src, endAnchor)
		if s < 0 || e < 0 || e <= s {
			t.Fatalf("切片锚点不存在：%q … %q", startAnchor, endAnchor)
		}
		return src[s:e]
	}
	errBlock := blockBetween("function renderErrTable()", "function renderErrorSummary(")
	for _, want := range []string{"setHTML($('errBody')", "setHTML($('errInfoBody')"} {
		if !strings.Contains(errBlock, want) {
			t.Errorf("renderErrTable 应使用 %s", want)
		}
	}
	for _, bad := range []string{"$('errBody').innerHTML", "$('errInfoBody').innerHTML"} {
		if strings.Contains(errBlock, bad) {
			t.Errorf("renderErrTable 仍在绕过 setHTML：%s", bad)
		}
	}
	mrlBlock := blockBetween("function renderMrlRows()", "function renderMrlFoot()")
	if !strings.Contains(mrlBlock, "setHTML(tb,") {
		t.Error("renderMrlRows 应使用 setHTML(tb, ...)")
	}
	if strings.Contains(mrlBlock, "tb.innerHTML") {
		t.Error("renderMrlRows 仍在绕过 setHTML：tb.innerHTML")
	}
}

// TestAppJSOverviewStaleResponseDiscarded 乱序响应：后返回的旧请求不得覆盖新请求。
func TestAppJSOverviewStaleResponseDiscarded(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; stale overview test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf("let overviewSig = ''");
const e = src.indexOf("$('accBody').addEventListener", s);
assert.ok(s >= 0 && e > s, 'overview slice anchors not found');
const dom = new Proxy(function () {}, { get: (t, k) => (k === Symbol.toPrimitive ? () => '' : dom), set: () => true, apply: () => dom });
const pending = [];
const rendered = [];
const ctx = {
  $: () => dom, document: dom, window: dom, localStorage: dom, location: dom,
  String, Number, Math, Date, Object, Array, Set, JSON, RegExp, console, encodeURIComponent,
  api: () => new Promise(resolve => pending.push(resolve)),
  esc: x => String(x == null ? '' : x),
  setHTML: () => {}, toast: () => {},
  renderUpdateStatus: () => {}, renderExpirySnapshot: () => {},
  renderAccounts: list => { rendered.push(list); }, renderModelLocks: () => {},
  startPolling: () => {}, pollAutoRefresh: true, pollIntervalMs: 5000, updateData: null,
};
ctx.setOverviewData = v => { ctx.overviewData = v; };
ctx.setAccountProxyMeta = v => { ctx.accountProxyMeta = v; };
ctx.setPollAutoRefresh = v => { ctx.pollAutoRefresh = v; };
ctx.setPollIntervalMs = v => { ctx.pollIntervalMs = v; };
ctx.setUpdateBusy = v => { ctx.updateBusy = v; };
ctx.setUpdateData = v => { ctx.updateData = v; };
vm.createContext(ctx);
vm.runInContext(src.slice(s, e), ctx);
const base = { total: 1, healthy: 1, cooling: 0, disabled: 0, paused: 0, sticky_sessions: 0,
  in_flight_full: 0, uptime_sec: 10, redis_mode: 'memory', version: 't', model_locks: [] };
(async () => {
  const p1 = ctx.loadOverview(true);
  const p2 = ctx.loadOverview(true);
  assert.strictEqual(pending.length, 2, '两次请求都应发出');
  // 新请求先回、旧请求后回：只允许新结果渲染。
  pending[1](Object.assign({}, base, { accounts: [{ uid: 'new', credits: 9 }] }));
  await p2;
  pending[0](Object.assign({}, base, { accounts: [{ uid: 'old', credits: 1 }] }));
  await p1;
  assert.strictEqual(rendered.length, 1, '旧响应应被丢弃，实际渲染 ' + rendered.length + ' 次');
  assert.strictEqual(rendered[0][0].uid, 'new', '渲染的必须是最新响应');
  console.log('OK');
})().catch(err => { console.error(err); process.exit(1); });`
	f, err := os.CreateTemp(t.TempDir(), "stale-ov-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(node, f.Name(), panelJSBundlePath(t)).CombinedOutput(); err != nil {
		t.Fatalf("stale overview test failed: %v\n%s", err, out)
	}
}
