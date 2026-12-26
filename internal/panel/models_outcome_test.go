package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// mdAvailabilityOf 最近请求判定以 outcome 为准：SSE 提前提交 200 后逻辑失败
// （status=200/ok=false/outcome=stream_error|http_error）的模型不能再显示「可用」；
// 无 outcome 的旧归档回退状态码（同上游 52d33ab）。
func TestAppJSModelAvailabilityOutcomeFirst(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; model availability test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm'), assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function mdAvailabilityOf(m, locks, recent) {');
const e = src.indexOf('function mdAvailabilityTag(');
assert.ok(s >= 0 && e > s, 'mdAvailabilityOf block not found');
const ctx = {};
vm.createContext(ctx);
vm.runInContext(src.slice(s, e) + '\nthis.mdAvailabilityOf = mdAvailabilityOf;', ctx);
const m = { id: 'global:glm-5' };
const at = k => ctx.mdAvailabilityOf(m, [], [{ realm: 'global', model: 'glm-5', time: '2026-12-26T10:00:00Z', ...k }]).key;
assert.equal(at({ status: 200, ok: false, outcome: 'stream_error' }), 'failed');
assert.equal(at({ status: 200, ok: false, outcome: 'http_error' }), 'failed');
assert.equal(at({ status: 200, ok: true, outcome: 'success' }), 'ok');
assert.equal(at({ status: 200, ok: true }), 'ok');
assert.equal(at({ status: 429 }), 'rate');
console.log('OK');`
	f, err := os.CreateTemp(t.TempDir(), "mdoutcome-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), panelJSBundlePath(t)).CombinedOutput()
	if err != nil {
		t.Fatalf("model outcome test failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("model outcome test=%s want OK", out)
	}
}
