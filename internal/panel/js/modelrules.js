/* modelrules.js — 模型规则（黑/白名单）：规则、分配、目录、批量选择
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
// >>> modelrules-app
/* ── 模型规则（黑/白名单） ────────────────────────────────────────────
   背景：贵模型只给少数账号用，其余账号只用便宜常用的——一个账号把额度打穿，
   整个池子连便宜模型都跟着不可用。逐条点 model_toggle 太慢（账号 × 模型几十上百
   个组合），所以做成「规则」：一批模型的黑/白名单，挂到账号上即刻生效。
   判定在后端 internal/pool/modelrules.go，与手动单点开关取并集，都优先于自动冷却。 */
/* wb-state */ globalThis.mrRules = [];        // [{id,name,mode,models,note,accounts}]
/* wb-state */ globalThis.mrAssign = {};       // uid -> [ruleId]
/* wb-state */ globalThis.mrCatalog = null;    // [{key,label}] 模型目录，key 带 cn:/global: 前缀
/* wb-state */ globalThis.mrEditing = null;    // 正在编辑的规则对象；null = 新建
/* wb-state */ globalThis.mrAccUid = '';       // 正在配置规则的账号
/* wb-state */ globalThis.mrPick = new Set();  // 编辑弹窗里已勾选的模型 id（带前缀）
/* wb-state */ globalThis.mrApplyRule = null;   // 「应用」弹窗正在处理的规则
/* wb-state */ globalThis.mrApplyPick = new Set(); // 应用弹窗里勾选的 uid（勾上 = 要挂这条规则）

/* 模型目录：一次拿全，**保留 cn:/global: 前缀**——两边的同名模型是两套上游、
   两拨账号，剥掉前缀就分不清「禁的是哪一个」了。失败不抛给调用方：
   规则列表仍可用（只是勾选面板为空），并给一条可见提示。 */
async function mrLoadCatalog() {
  if (mrCatalog) return mrCatalog;
  const seen = new Map();
  try {
    const d = await api('models');
    for (const m of (d.models || [])) {
      const id = String(m.id || '').trim();
      if (!id || seen.has(id)) continue;
      seen.set(id, { key: id, label: m.name || id });
    }
  } catch (e) {
    toast('模型目录读取失败：' + e.message, 'err');
  }
  mrCatalog = [...seen.values()].sort((a, b) => a.key.localeCompare(b.key));
  return mrCatalog;
}
globalThis.mrLoadCatalog = mrLoadCatalog; /* wb-export */

async function loadModelRules() {
  const box = $('mrRuleList');
  // 账号列取自 overview（与「账号池」页同一份快照）；深链直接进本页时先补一次。
  if (!overviewData) { try { await loadOverview(true); } catch (e) { /* 失败就空着，下面渲染空态 */ } }
  if (!mrRules.length) box.innerHTML = '<div class="empty"><div class="big">读取中…</div></div>';
  try {
    const d = await api('model_rules');
    mrRules = d.rules || [];
    mrAssign = d.assignments || {};
  } catch (e) {
    box.innerHTML = '<div class="empty"><div class="big">读取失败</div>' + esc(e.message) + '</div>';
    return;
  }
  renderRuleList();
  renderRuleAccounts();
  mrLoadCatalog();
}
globalThis.loadModelRules = loadModelRules; /* wb-export */

function renderRuleList() {
  const box = $('mrRuleList');
  $('mrRuleNote').textContent = mrRules.length ? mrRules.length + ' 条' : '';
  if (!mrRules.length) {
    box.innerHTML = '<div class="empty"><div class="big">还没有规则</div>新建一条，勾一批模型，再挂到账号上</div>';
    return;
  }
  box.innerHTML = mrRules.map(r => {
    const deny = r.mode !== 'allow';
    const chips = r.models.slice(0, 10).map(m => '<span class="chip">' + esc(m) + '</span>').join('');
    const more = r.models.length > 10 ? '<span class="chip mute">+' + (r.models.length - 10) + '</span>' : '';
    // 带 cn:/global: 前缀的模型只对该域账号生效（跨域账号挂上等于没挂，见
    // pool.recomputeRulesLocked），卡片上标出来，避免「明明挂了白名单却没生效」。
    const realms = Array.from(new Set(r.models.map(m => {
      const i = String(m).indexOf(':');
      return i > 0 ? String(m).slice(0, i) : '';
    })));
    const scoped = realms.every(Boolean) && realms.length > 0;
    const realmTag = scoped
      ? '<span class="note" title="带 ' + esc(realms.join('/')) + ': 前缀的模型只对该域账号生效，跨域账号挂上等于没挂">仅 ' + esc(realms.join('/')) + ' 域</span>'
      : '';
    return '<div class="rule" data-id="' + esc(r.id) + '">' +
      '<div class="rule-hd">' +
        '<span class="tag ' + (deny ? 'bad' : 'ok') + '">' + (deny ? '黑名单' : '白名单') + '</span>' +
        '<b class="rule-nm">' + esc(r.name) + '</b>' +
        '<span class="note">' + r.models.length + ' 个模型 · ' + (r.accounts || 0) + ' 个账号' +
          (r.min_credits > 0 ? ' · 积分&lt;' + r.min_credits + ' 才生效' : '') + '</span>' + realmTag +
        '<span class="grow"></span>' +
        '<button class="xs" data-act="apply">应用</button>' +
        '<button class="xs" data-act="edit">编辑</button>' +
        '<button class="xs" data-act="del">删除</button>' +
      '</div>' +
      '<div class="chips rule-models">' + chips + more + '</div>' +
      (r.note ? '<div class="hint rule-note">' + esc(r.note) + '</div>' : '') +
    '</div>';
  }).join('');
}
globalThis.renderRuleList = renderRuleList; /* wb-export */

function renderRuleAccounts() {
  const tb = $('mrAccBody');
  const list = ((overviewData && overviewData.accounts) || []).slice().sort((a, b) => String(a.uid).localeCompare(String(b.uid)));
  const byId = new Map(mrRules.map(r => [r.id, r]));
  $('mrAccNote').textContent = list.length ? list.length + ' 个账号' : '';
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="4"><div class="empty"><div class="big">账号池是空的</div>先到「账号池」添加账号</div></td></tr>';
    return;
  }
  tb.innerHTML = list.map(s => {
    const ids = mrAssign[s.uid] || [];
    const chips = ids.map(id => {
      const r = byId.get(id);
      if (!r) return '';
      return '<span class="tag ' + (r.mode === 'allow' ? 'ok' : 'bad') + '">' + esc(r.name) + '</span>';
    }).filter(Boolean).join(' ');
    const short = String(s.uid).length > 16 ? String(s.uid).slice(0, 16) + '…' : String(s.uid);
    const nm = remarkName(s.uid, s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>');
    // 积分余额（issue #291）：规则大多与余额挂钩，省得来回切「账号池」。口径与
    // 账号池同源（pool.Status.credits）：disabled 时是可用量 0，冻结快照在 credits_raw，
    // 故 title 里一并给出，避免「明明还有额度却显示 0」的误读。
    const cred = s.credits == null ? '—' : String(s.credits);
    const credTip = s.credits == null ? '余额未知' :
      '可用 ' + cred + (s.credits_total > 0 ? ' / 总额 ' + s.credits_total : '') +
      (s.disabled && s.credits_raw > 0 ? '\n已禁用：可用 0，冻结快照 ' + s.credits_raw : '');
    return '<tr>' +
      '<td class="who"><div class="nm">' + nm + (s.realm === 'global' ? ' <span class="realm-tag">国际版</span>' : '') + '</div>' +
        '<div class="id">' + esc(short) + '</div></td>' +
      '<td class="num" style="cursor:help" title="' + esc(credTip) + '">' + esc(cred) + '</td>' +
      '<td>' + (chips || '<span class="mr-dash">-</span>') + '</td>' +
      '<td class="num"><button class="xs" data-uid="' + esc(s.uid) + '">配置</button></td>' +
    '</tr>';
  }).join('');
}
globalThis.renderRuleAccounts = renderRuleAccounts; /* wb-export */

/* 规则编辑弹窗。rule 为空 = 新建；models 预勾选。 */
async function openRuleDlg(rule) {
  mrEditing = rule || null;
  mrPick = new Set(rule ? rule.models : []);
  $('ruleTitle').textContent = rule ? '编辑规则 · ' + rule.name : '新建规则';
  $('ruleName').value = rule ? rule.name : '';
  $('ruleMode').value = rule ? (rule.mode === 'allow' ? 'allow' : 'deny') : 'deny';
  $('ruleCredits').value = rule && rule.min_credits > 0 ? String(rule.min_credits) : '';
  $('ruleQ').value = '';
  $('ruleVeil').classList.add('on');
  $('rulePick').innerHTML = '<div class="empty"><div class="big">读取模型目录…</div></div>';
  await mrLoadCatalog();
  renderRulePick();
}
globalThis.openRuleDlg = openRuleDlg; /* wb-export */

function renderRulePick() {
  const q = ($('ruleQ').value || '').trim().toLowerCase();
  const cat = mrCatalog || [];
  const list = q ? cat.filter(m => m.key.toLowerCase().includes(q) || String(m.label).toLowerCase().includes(q)) : cat;
  const box = $('rulePick');
  if (!list.length) {
    box.innerHTML = '<div class="empty"><div class="big">没有匹配的模型</div>' + (cat.length ? '换个关键词' : '模型目录是空的，可能上游不可达') + '</div>';
    updateRuleCount();
    return;
  }
  box.innerHTML = list.map(m => {
    const on = mrPick.has(m.key);
    return '<label class="pick' + (on ? ' on' : '') + '" data-key="' + esc(m.key) + '">' +
      '<input type="checkbox"' + (on ? ' checked' : '') + '>' +
      '<span class="pk-nm">' + esc(m.key) + '</span>' +
    '</label>';
  }).join('');
  const scope = $('pickScopeNote');
  if (scope) scope.textContent = q ? '全选/反选只作用于筛出的 ' + list.length + ' 个' : '';
  updateRuleCount();
}
globalThis.renderRulePick = renderRulePick; /* wb-export */

function updateRuleCount() {
  const n = mrPick.size;
  $('ruleCount').textContent = n ? '已选 ' + n + ' 个模型' : '还没勾任何模型';
}
globalThis.updateRuleCount = updateRuleCount; /* wb-export */

function closeRuleDlg() { $('ruleVeil').classList.remove('on'); }
globalThis.closeRuleDlg = closeRuleDlg; /* wb-export */

async function saveRule() {
  const name = ($('ruleName').value || '').trim();
  if (!name) { toast('先给规则起个名字', 'err'); $('ruleName').focus(); return; }
  if (!mrPick.size) { toast('至少勾一个模型', 'err'); return; }
  const mode = $('ruleMode').value;
  const minCredits = Math.max(0, Math.floor(Number($('ruleCredits').value) || 0));
  if (mode === 'allow' && minCredits > 0) {
    toast('白名单不能用积分线', 'err');
    $('ruleCredits').focus();
    return;
  }
  const body = {
    id: mrEditing ? mrEditing.id : '',
    name,
    mode,
    min_credits: minCredits,
    models: [...mrPick],
  };
  try {
    await api('model_rules', { method: 'POST', body: JSON.stringify(body) });
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  closeRuleDlg();
  toast('已保存规则「' + name + '」', 'ok');
  loadModelRules();
}
globalThis.saveRule = saveRule; /* wb-export */

/* 按规则批量挂账号（规则卡片上的「应用」）。
   勾选集合就是「这条规则要挂到哪些账号」：勾上 = 挂、取消 = 摘，
   保存时只把「变了的那部分账号」发给后端（一个请求搞定，不用逐个账号弹窗）。 */
function openAccPickDlg(rule) {
  mrApplyRule = rule;
  const picked = new Set();
  Object.keys(mrAssign || {}).forEach(uid => {
    if ((mrAssign[uid] || []).includes(rule.id)) picked.add(uid);
  });
  mrApplyPick = picked;
  $('accPickTitle').textContent = '应用规则 · ' + rule.name;
  $('accPickQ').value = '';
  $('accPickVeil').classList.add('on');
  renderAccPick();
}
globalThis.openAccPickDlg = openAccPickDlg; /* wb-export */

function accPickRows() {
  const q = ($('accPickQ').value || '').trim().toLowerCase();
  const list = ((overviewData && overviewData.accounts) || []).slice();
  list.sort((a, b) => String(a.nickname || a.uid).localeCompare(String(b.nickname || b.uid)));
  if (!q) return list;
  return list.filter(s => String(s.uid).toLowerCase().includes(q) ||
    String(s.nickname || '').toLowerCase().includes(q) ||
    String((typeof remarkOf === 'function' && remarkOf(s.uid)) || '').toLowerCase().includes(q));
}
globalThis.accPickRows = accPickRows; /* wb-export */

function renderAccPick() {
  const box = $('accPickList');
  const rows = accPickRows();
  if (!rows.length) {
    box.innerHTML = '<div class="empty"><div class="big">没有匹配的账号</div></div>';
    updateAccPickCount();
    return;
  }
  box.innerHTML = rows.map(s => {
    const on = mrApplyPick.has(s.uid);
    const nm = remarkName(s.uid, s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>');
    const realm = s.realm === 'global' ? ' <span class="realm-tag">国际版</span>' : '';
    return '<label class="pick' + (on ? ' on' : '') + '" data-uid="' + esc(s.uid) + '">' +
      '<input type="checkbox"' + (on ? ' checked' : '') + '>' +
      '<span class="pk-nm">' + nm + realm + '</span>' +
      '<span class="pk-rm">' + esc(String(s.uid).slice(0, 8)) + '</span>' +
    '</label>';
  }).join('');
  updateAccPickCount();
}
globalThis.renderAccPick = renderAccPick; /* wb-export */

function updateAccPickCount() {
  const n = mrApplyPick.size;
  $('accPickCount').textContent = n ? '已勾 ' + n + ' 个账号' : '还没勾任何账号';
}
globalThis.updateAccPickCount = updateAccPickCount; /* wb-export */

function bulkAccPick(mode) {
  accPickRows().forEach(s => {
    const on = mode === 'all' ? true : mode === 'none' ? false : !mrApplyPick.has(s.uid);
    if (on) mrApplyPick.add(s.uid); else mrApplyPick.delete(s.uid);
    const el = $('accPickList').querySelector('.pick[data-uid="' + s.uid + '"]');
    if (!el) return;
    el.classList.toggle('on', on);
    const cb = el.querySelector('input');
    if (cb) cb.checked = on;
  });
  updateAccPickCount();
}
globalThis.bulkAccPick = bulkAccPick; /* wb-export */

async function saveAccPick() {
  const rule = mrApplyRule;
  if (!rule) return;
  const all = ((overviewData && overviewData.accounts) || []);
  const add = [], del = [];
  all.forEach(s => {
    const had = (mrAssign[s.uid] || []).includes(rule.id);
    const want = mrApplyPick.has(s.uid);
    if (want && !had) add.push(s.uid);
    if (!want && had) del.push(s.uid);
  });
  if (!add.length && !del.length) { $('accPickVeil').classList.remove('on'); return; }
  try {
    if (add.length) {
      await api('model_rules/apply', { method: 'POST', body: JSON.stringify({ id: rule.id, uids: add, assigned: true }) });
    }
    if (del.length) {
      await api('model_rules/apply', { method: 'POST', body: JSON.stringify({ id: rule.id, uids: del, assigned: false }) });
    }
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  $('accPickVeil').classList.remove('on');
  toast('已应用「' + rule.name + '」：新增 ' + add.length + ' 个、移除 ' + del.length + ' 个账号', 'ok');
  loadModelRules();
}
globalThis.saveAccPick = saveAccPick; /* wb-export */

/* 账号挂规则 */
function openAccRuleDlg(uid) {
  mrAccUid = uid;
  const s = ((overviewData && overviewData.accounts) || []).find(x => x.uid === uid) || {};
  $('accRuleTitle').textContent = '配置规则 · ' + remarkText(uid, s.nickname || String(uid).slice(0, 16));
  $('accRuleVeil').classList.add('on');
  renderAccRulePick();
}
globalThis.openAccRuleDlg = openAccRuleDlg; /* wb-export */

function renderAccRulePick() {
  const ids = new Set(mrAssign[mrAccUid] || []);
  const box = $('accRuleList');
  if (!mrRules.length) {
    box.innerHTML = '<div class="empty"><div class="big">还没有规则</div>先到左栏新建一条</div>';
    return;
  }
  box.innerHTML = mrRules.map(r => {
    const on = ids.has(r.id);
    return '<label class="pick' + (on ? ' on' : '') + '" data-id="' + esc(r.id) + '">' +
      '<input type="checkbox"' + (on ? ' checked' : '') + '>' +
      '<span class="pk-nm">' + esc(r.name) + '</span>' +
      '<span class="pk-rm">' + (r.mode === 'allow' ? '白名单' : '黑名单') + ' · ' + r.models.length + ' 模型</span>' +
    '</label>';
  }).join('');
}
globalThis.renderAccRulePick = renderAccRulePick; /* wb-export */

async function saveAccRule() {
  const ids = [...$('accRuleList').querySelectorAll('.pick.on')].map(el => el.dataset.id);
  try {
    await api('accounts/' + encodeURIComponent(mrAccUid) + '/model_rules', {
      method: 'POST', body: JSON.stringify({ ids }),
    });
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  $('accRuleVeil').classList.remove('on');
  toast('已更新该账号的规则', 'ok');
  loadModelRules();
}
globalThis.saveAccRule = saveAccRule; /* wb-export */

$('btnRuleNew').onclick = () => openRuleDlg(null);
$('btnRuleCancel').onclick = closeRuleDlg;
$('btnRuleSave').onclick = saveRule;
$('ruleQ').oninput = renderRulePick;
$('btnAccPickCancel').onclick = () => $('accPickVeil').classList.remove('on');
$('btnAccPickSave').onclick = saveAccPick;
$('accPickQ').oninput = renderAccPick;
$('accPickList').addEventListener('change', e => {
  const label = e.target.closest('.pick');
  if (!label) return;
  const uid = label.dataset.uid;
  if (e.target.checked) mrApplyPick.add(uid); else mrApplyPick.delete(uid);
  label.classList.toggle('on', e.target.checked);
  updateAccPickCount();
});
Array.from(document.querySelectorAll('.rbar button[data-accpick]')).forEach(btn => {
  btn.onclick = () => bulkAccPick(btn.dataset.accpick);
});
$('btnAccRuleCancel').onclick = () => $('accRuleVeil').classList.remove('on');
$('btnAccRuleSave').onclick = saveAccRule;

$('rulePick').addEventListener('change', e => {
  const label = e.target.closest('.pick');
  if (!label) return;
  const key = label.dataset.key;
  if (e.target.checked) mrPick.add(key); else mrPick.delete(key);
  label.classList.toggle('on', e.target.checked);
  updateRuleCount();
});

/* 全选 / 取消选择 / 反选：只作用于「当前看得见的模型」（搜索过滤后就是过滤结果），
   免得用户筛完再点全选却把没显示的也一起选中。 */
function bulkPick(mode) {
  const labels = Array.from(document.querySelectorAll('#rulePick .pick'));
  labels.forEach(label => {
    const key = label.dataset.key;
    const on = mode === 'all' ? true : mode === 'none' ? false : !mrPick.has(key);
    if (on) mrPick.add(key); else mrPick.delete(key);
    label.classList.toggle('on', on);
    const cb = label.querySelector('input');
    if (cb) cb.checked = on;
  });
  updateRuleCount();
}
globalThis.bulkPick = bulkPick; /* wb-export */
Array.from(document.querySelectorAll('.pick-bar button[data-pick]')).forEach(btn => {
  btn.onclick = () => bulkPick(btn.dataset.pick);
});

$('accRuleList').addEventListener('change', e => {
  const label = e.target.closest('.pick');
  if (label) label.classList.toggle('on', e.target.checked);
});

$('mrRuleList').addEventListener('click', async e => {
  const btn = e.target.closest('button[data-act]');
  if (!btn) return;
  const card = btn.closest('.rule');
  const rule = mrRules.find(r => r.id === card.dataset.id);
  if (!rule) return;
  if (btn.dataset.act === 'apply') { openAccPickDlg(rule); return; }
  if (btn.dataset.act === 'edit') { openRuleDlg(rule); return; }
  if (btn.dataset.act === 'del') {
    if (!confirm('删除规则「' + rule.name + '」？挂了它的账号会立刻恢复按原逻辑选号。')) return;
    try {
      await api('model_rules/delete', { method: 'POST', body: JSON.stringify({ id: rule.id }) });
    } catch (err) {
      toast('删除失败：' + err.message, 'err');
      return;
    }
    toast('已删除规则「' + rule.name + '」', 'ok');
    loadModelRules();
  }
});

$('mrAccBody').addEventListener('click', e => {
  const btn = e.target.closest('button[data-uid]');
  if (btn) openAccRuleDlg(btn.dataset.uid);
});