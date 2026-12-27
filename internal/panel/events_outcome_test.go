package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 请求事件表成败以 outcome 为准（issue #440）：SSE 提前 200 后逻辑失败的行
// （status=200/ok=false/outcome=stream_error|http_error）不得显示为成功，也不得混入
// 「成功」筛选；无 outcome 的旧行沿用 status/ok 判定。
func TestAppJSEventTableOutcomeDeterminesSuccess(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; event outcome test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function renderEventTable() {');
const e = src.indexOf('function eventEffortPill(');
assert.ok(s >= 0 && e > s, 'renderEventTable block not found');
const els = {
  eventTableBody: { innerHTML: '' }, eventBadge: { textContent: '' },
  eventFilterModel: { value: '' }, eventFilterAccount: { value: '' }, eventFilterStatus: { value: '' },
};
const ctx = {
  $: id => els[id] || null,
  setHTML: (node, html) => { node.innerHTML = html; },
  esc: x => String(x == null ? '' : x),
  remarkLabel: x => x,
  formatEventNum: n => String(n),
  outcomeLabel: o => ({ success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' })[o] || '',
  deriveEventExecutor: () => 'X',
  eventEffortPill: () => '',
  rawEventsData: [
    { time: '2026-12-26T10:00:00Z', model: 'm', account: 'a', status: 200, ok: true, outcome: 'success' },
    { time: '2026-12-26T10:01:00Z', model: 'm', account: 'a', status: 200, ok: false, outcome: 'stream_error' },
    { time: '2026-12-26T10:02:00Z', model: 'm', account: 'a', status: 200, ok: false, outcome: 'http_error' },
    { time: '2026-12-26T10:03:00Z', model: 'm', account: 'a', status: 503, ok: false, outcome: 'http_error' },
    { time: '2026-12-26T10:04:00Z', model: 'm', account: 'a', status: 200, ok: true },
  ],
  eventRows: [],
  reqFilter: { q: '' },
  reqMatch: () => true,
};
vm.createContext(ctx);
vm.runInContext(src.slice(s, e) + '\nthis.renderEventTable = renderEventTable;', ctx);

els.eventFilterStatus.value = 'success';
ctx.renderEventTable();
assert.equal(ctx.eventRows.length, 2, '成功筛选只应纳入 outcome=success 与无 outcome 的旧成功行');
els.eventFilterStatus.value = 'error';
ctx.renderEventTable();
assert.equal(ctx.eventRows.length, 3, '错误筛选应纳入三个非成功行');
els.eventFilterStatus.value = '';
ctx.renderEventTable();
assert.equal(ctx.eventRows.length, 5);
assert.ok(els.eventTableBody.innerHTML.includes('流错误'), 'stream_error 应显示流错误');
assert.ok(els.eventTableBody.innerHTML.includes('HTTP 错误'), 'http_error 应显示 HTTP 错误');
assert.equal((els.eventTableBody.innerHTML.match(/tag-success/g) || []).length, 2, '只有 success/旧成功行显示成功');
console.log('OK');`
	f, err := os.CreateTemp(t.TempDir(), "evoutcome-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), panelJSBundlePath(t)).CombinedOutput()
	if err != nil {
		t.Fatalf("event outcome test failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("event outcome test=%s want OK", out)
	}
}
