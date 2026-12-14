package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestAppJSAccGroupFilterEmptyPoolGuard 分组筛选与鉴权状态筛选是同款回退逻辑：
// 选中值不在新列表里就退回「全部分组」，但 5s 轮询的空快照（d.accounts || []）
// 不能算「组消失」——否则用户选的分组会被一次空 payload 静默清掉（分组没有持久化，
// 清了就得重选）。syncStateFilter 早有 `lastAccountsList.length &&` 守卫，
// syncGroupFilter 漏了（吸收上游 #381）。
func TestAppJSAccGroupFilterEmptyPoolGuard(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; acc group filter guard test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('/* syncGroupFilter 按当前账号列表');
const end = src.indexOf('function renderAccounts(');
if (start < 0 || end < 0) throw new Error('syncGroupFilter block not found');
function make(list, filter) {
  const sel = { value: '', innerHTML: '' };
  const ctx = {
    Array, String, Set,
    esc: s => String(s),
    setHTML: (el, html) => { el.innerHTML = html; },
    lastAccountsList: list,
    accGroupFilter: filter,
    $: id => (id === 'accGroupFilter' ? sel : null),
  };
  vm.createContext(ctx);
  vm.runInContext(src.slice(start, end) + '\nthis.syncGroupFilter=syncGroupFilter;', ctx);
  ctx.syncGroupFilter();
  return { ctx, sel };
}
// 1) 正常：分组还在 → 选中值保持，下拉带组内计数与选中态。
const r = make([{ group: 'A' }, { group: 'A' }, { group: 'B' }], 'A');
// 2) 真消失：非空池里已经没有 A → 退回「全部分组」。
const s = make([{ group: 'B' }], 'A');
// 3) 空快照：轮询偶发空 payload → 不能把选中值当陈旧值清掉。
const e = make([], 'A');
process.stdout.write(JSON.stringify({
  keepFilter: r.ctx.accGroupFilter === 'A',
  keepOpts: r.sel.innerHTML.includes('A (2)') && r.sel.innerHTML.includes('B (1)'),
  keepValue: r.sel.value === 'A',
  staleReset: s.ctx.accGroupFilter === '',
  staleValue: s.sel.value === '',
  staleOpts: s.sel.innerHTML.includes('B (1)') && !s.sel.innerHTML.includes('A (2)'),
  emptyKept: e.ctx.accGroupFilter === 'A',
  emptyOptsOnly: e.sel.innerHTML === '<option value="">全部分组</option>',
  wired: src.includes('lastAccountsList.length && accGroupFilter'),
}));`
	f, err := os.CreateTemp(t.TempDir(), "acc-group-guard-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, f.Name(), filepath.Join("app.js")).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
		KeepFilter    bool `json:"keepFilter"`
		KeepOpts      bool `json:"keepOpts"`
		KeepValue     bool `json:"keepValue"`
		StaleReset    bool `json:"staleReset"`
		StaleValue    bool `json:"staleValue"`
		StaleOpts     bool `json:"staleOpts"`
		EmptyKept     bool `json:"emptyKept"`
		EmptyOptsOnly bool `json:"emptyOptsOnly"`
		Wired         bool `json:"wired"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
	if !got.Wired {
		t.Fatal("syncGroupFilter 缺空池守卫（lastAccountsList.length &&）")
	}
	if !got.KeepFilter || !got.KeepOpts || !got.KeepValue {
		t.Fatalf("分组仍在时不该动选中值：%+v", got)
	}
	if !got.StaleReset || !got.StaleValue || !got.StaleOpts {
		t.Fatalf("分组真的消失时必须退回全部分组：%+v", got)
	}
	if !got.EmptyKept || !got.EmptyOptsOnly {
		t.Fatalf("空快照不能清掉选中分组：%+v", got)
	}
}
