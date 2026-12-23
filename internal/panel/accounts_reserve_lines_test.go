package panel

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
)

// TestAccountsReserveLines 保留积分标签要区分「停新会话」与「彻底停牌」，
// 悬浮说明要点出两道生效阈值。
//
// 为什么：reserve_blocked 原本只出一个「保留积分」标签，可它按软线判——账号可能
// 已经接不了新会话、却还能把在途的粘性续轮跑完。运维看到同一个标签，要么以为号
// 还能用（继续派新活，全落 503），要么以为号废了（把还能收尾的会话掐掉）。服务端
// 已把 reserve_hard_blocked 与两道生效阈值放进 /status，前端这里必须用起来。
func TestAccountsReserveLines(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; accounts reserve label test skipped")
	}
	script := `const fs = require('fs'), vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const s = src.indexOf('function renderAccounts(list) {');
const e = src.indexOf('// renderModelLocks');
if (s < 0 || e < 0) throw new Error('renderAccounts block not found');

const stubs = {
  document: { activeElement: null },
  lastAccountsList: [], accRealmFilter: 'all',
  accGroupFilter: '', lastVisibleAccounts: [], syncGroupFilter: () => {}, syncStateFilter: () => {}, ACC_STATES: [], accStateFilter: '',
  esc: x => String(x == null ? '' : x),
  remarkName: (uid, name) => name,
  rateLimitRowsHtml: () => '',
  disabledKind: () => null, disabledAge: () => '',
  ago: () => '刚刚', dur: () => '12m',
  formatTokenCount: () => '0', formatLatency: () => '-', formatRate: () => '-',
  accountProxyHTML: () => '',
  els: {},
};
const el = k => (stubs.els[k] = stubs.els[k] || { textContent: '', value: '', innerHTML: '', querySelectorAll: () => [] });
Object.assign(stubs, { $: el, setHTML: (node, html) => { node.innerHTML = html; } });
vm.createContext(stubs);
vm.runInContext('let lastAccountsList = []; let accRealmFilter = "all";\n' + src.slice(s, e) +
  '\nthis.render = renderAccounts;', stubs);

const acct = (uid, extra) => Object.assign({
  uid, nickname: uid, realm: 'cn', credits: 100, credits_total: 200,
  success_count: 1, err_total: 0, in_flight: 0,
}, extra || {});

function labels(html) {
  return [...html.matchAll(/<span class="tag warn">([^<]*)<\/span>/g)].map(m => m[1]);
}
// 第一个 td.cred 的 title 属性：悬浮说明。
function credTip(html) {
  const m = html.match(/<td class="cred" title="([^"]*)"/);
  return m ? m[1] : '';
}

const out = {};
stubs.render([acct('soft', { reserve_blocked: true, reserve_credits: 100, reserve_credits_soft: 1000 })]);
out.soft = { labels: labels(el('accBody').innerHTML), tip: credTip(el('accBody').innerHTML) };
stubs.render([acct('hard', { reserve_blocked: true, reserve_hard_blocked: true, reserve_credits: 100, reserve_credits_soft: 1000 })]);
out.hard = { labels: labels(el('accBody').innerHTML), tip: credTip(el('accBody').innerHTML) };
stubs.render([acct('none', {})]);
out.none = { labels: labels(el('accBody').innerHTML), tip: credTip(el('accBody').innerHTML) };
process.stdout.write(JSON.stringify(out));`

	f, err := os.CreateTemp(t.TempDir(), "reservelines-*.cjs")
	if err != nil {
		t.Fatalf("temp file: %v", err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatalf("write script: %v", err)
	}
	f.Close()

	raw, err := exec.Command(node, f.Name(), panelJSBundlePath(t)).CombinedOutput()
	if err != nil {
		t.Fatalf("node failed: %v\n%s", err, raw)
	}
	var got struct {
		Soft struct {
			Labels []string `json:"labels"`
			Tip    string   `json:"tip"`
		} `json:"soft"`
		Hard struct {
			Labels []string `json:"labels"`
			Tip    string   `json:"tip"`
		} `json:"hard"`
		None struct {
			Labels []string `json:"labels"`
			Tip    string   `json:"tip"`
		} `json:"none"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("bad json: %v\n%s", err, raw)
	}

	one := func(name string, labels []string) string {
		t.Helper()
		if len(labels) != 1 {
			t.Fatalf("%s: 应有 1 个 warn 标签，实得 %v", name, labels)
		}
		return labels[0]
	}
	if l := one("软线", got.Soft.Labels); l != "保留积分 · 停新会话" {
		t.Errorf("软线标签应为「保留积分 · 停新会话」，got %q", l)
	}
	if l := one("硬线", got.Hard.Labels); l != "保留积分 · 停牌" {
		t.Errorf("硬线标签应为「保留积分 · 停牌」，got %q", l)
	}
	if len(got.None.Labels) != 0 {
		t.Errorf("未打线不该有标签，got %v", got.None.Labels)
	}
	for name, tip := range map[string]string{"软线": got.Soft.Tip, "硬线": got.Hard.Tip} {
		if !contains(tip, "硬线 100") || !contains(tip, "软线 1000") {
			t.Errorf("%s悬浮说明应含两道生效阈值，got %q", name, tip)
		}
	}
	if contains(got.None.Tip, "保留积分：硬线") {
		t.Errorf("未配置阈值不该画线，got %q", got.None.Tip)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
