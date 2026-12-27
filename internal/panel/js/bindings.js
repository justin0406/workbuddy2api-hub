/* bindings.js — 模型限流映射的 DOM 事件绑定（独立成模块避免与渲染逻辑混杂）
 *
 * 拆自 internal/panel/app.js。模块之间用显式 import/export 协作（依赖来自 `./模块.js`）；
 * 共享状态是各模块导出的 `export let`，入口 app.js 按顺序 import 各模块完成加载。
 */
import { $, api, toast } from './core.js';
import { applyMrlSuggestion, applyMrlView, deleteMrlLimit, loadModelLimits, mrlExpanded, mrlExport, mrlKey, mrlManualOnly, mrlQ, mrlRealm, mrlRowOf, mrlRows, mrlShowAll, mrlTightOnly, openMrlDlg, previewMrlLimit, renderMrlDraftPreview, renderMrlRows, resetMrlPolicy, saveMrlLimit, setMrlManualOnly, setMrlQ, setMrlRealm, setMrlTightOnly, syncMrlChainHint, syncMrlDlgLinked } from './modellimits.js';
/* ── 事件绑定 ─────────────────────────────────────────────────────── */
$('btnMrlRefresh').addEventListener('click', () => loadModelLimits(false));
$('btnMrlNew').addEventListener('click', () => openMrlDlg(null));
$('btnMrlExportJson').addEventListener('click', () => mrlExport('bundle'));
$('btnMrlExportMd').addEventListener('click', () => mrlExport('markdown'));
$('btnMrlReset').addEventListener('click', resetMrlPolicy);
$('btnMrlCancel').addEventListener('click', () => $('mrlVeil').classList.remove('on'));
$('btnMrlSave').addEventListener('click', saveMrlLimit);
$('btnMrlDelete').addEventListener('click', deleteMrlLimit);
$('btnMrlPreview').addEventListener('click', previewMrlLimit);

$('mrlMode').addEventListener('click', async e => {
  const btn = e.target.closest('button[data-mode]');
  if (!btn) return;
  const observe = btn.dataset.mode === 'observe';
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'mode', observe: observe }) });
  } catch (err) {
    toast('切换全局模式失败：' + err.message, 'err');
    return;
  }
  toast(observe ? '已切到「仅观察」：本地不拦、不改道' : '已切到「生效」：手动限流开始工作', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
});

/* 填成固定值：把当前比例算成一个 token 数；之后不再跟随上游变化。 */
$('mrlDlgTok90').addEventListener('click', () => {
  const realm = $('mrlDlgRealm').value;
  const model = $('mrlDlgModel').value;
  const row = mrlRowOf(realm, model);
  let base = realm === 'global' ? 100000000 : 200000000;
  let savedPct = 0;
  if (row && row.quota && row.quota.inferred && Number(row.quota.token_per_account) > 0) {
    base = Number(row.quota.token_per_account);
    savedPct = Number(row.quota.token_quota_pct || 0);
    if (savedPct > 0) base = Math.round(base * 100 / savedPct);
  }
  const typed = Math.max(0, Math.round(Number($('mrlDlgTok').value || 0)));
  if (typed > 0) base = typed;
  const pct = Math.round(Number($('mrlDlgTokPct').value || 0));
  if (pct <= 0 || pct > 100) {
    toast('先在右侧填 1-100 的比例', 'err');
    return;
  }
  $('mrlDlgTok').value = String(Math.round(base * pct / 100));
  $('mrlDlgTokPct').value = '0';
  renderMrlDraftPreview();
});

['mrlDlgOnHit', 'mrlDlgChainMode', 'mrlDlgSource'].forEach(id => {
  const el = $(id);
  if (!el) return;
  const refresh = () => {
    syncMrlDlgLinked();
    renderMrlDraftPreview();
  };
  el.addEventListener('change', refresh);
  el.addEventListener('input', refresh);
});
['mrlDlgRealm', 'mrlDlgModel', 'mrlDlgOrder', 'mrlDlgWindow',
  'mrlDlgTok', 'mrlDlgTokPct', 'mrlDlgCreditAcc', 'mrlDlgCreditPool', 'mrlDlgNote',
  'mrlDlgChain', 'mrlDlgAccOverrides'].forEach(id => {
  const el = $(id);
  if (el) {
    el.addEventListener('input', () => {
      if (id === 'mrlDlgChain') syncMrlChainHint();
      renderMrlDraftPreview();
    });
    el.addEventListener('change', renderMrlDraftPreview);
  }
});

$('mrlEventBody').addEventListener('click', e => {
  const btn = e.target.closest('button[data-mrl-suggest]');
  if (btn) applyMrlSuggestion(btn);
});

$('mrlPreset').addEventListener('change', async e => {
  const id = String(e.target.value || '');
  if (!id) return;
  const opt = e.target.options[e.target.selectedIndex];
  const label = opt ? String(opt.textContent || id) : id;
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'preset', id: id }) });
  } catch (err) {
    toast('切换预设失败：' + err.message, 'err');
    return;
  }
  toast('已切到预设「' + label + '」', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
});

$('mrlOrder').addEventListener('change', async e => {
  const order = String(e.target.value || 'account_first');
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'order', realm: '', model: '', limit_order: order }) });
  } catch (err) {
    toast('切换模型限流后的顺序失败：' + err.message, 'err');
    return;
  }
  toast(order === 'model_first' ? '默认已改为先换模型' : '默认已改为先换号', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
});

$('mrlRealm').addEventListener('change', e => {
  setMrlRealm(String(e.target.value || 'all'));
  renderMrlRows();
});

$('mrlQ').addEventListener('input', e => {
  setMrlQ(String(e.target.value || ''));
  renderMrlRows();
});

$('mrlTight').addEventListener('change', e => {
  setMrlTightOnly(!!e.target.checked);
  $('mrlTightLbl').classList.toggle('on', mrlTightOnly);
  renderMrlRows();
});

$('mrlManual').addEventListener('change', e => {
  setMrlManualOnly(!!e.target.checked);
  $('mrlManualLbl').classList.toggle('on', mrlManualOnly);
  renderMrlRows();
});

/* 表格里的点击：先认按钮（设限 / 展开全部），再认整行（展开明细）。 */
$('mrlBody').addEventListener('click', e => {
  const act = e.target.closest('button[data-act]');
  if (act) {
    const tr = act.closest('tr[data-key]');
    if (!tr) return;
    const row = mrlRows.find(r => mrlKey(r) === tr.dataset.key);
    if (row) openMrlDlg(row);
    return;
  }
  const accBtn = e.target.closest('button[data-acc]');
  if (accBtn) {
    const det = accBtn.closest('tr.ml-det');
    if (!det) return;
    const key = det.dataset.det;
    if (accBtn.dataset.acc === 'more') mrlShowAll.add(key); else mrlShowAll.delete(key);
    renderMrlRows();
    return;
  }
  const tr = e.target.closest('tr[data-key]');
  if (!tr) return;
  const key = tr.dataset.key;
  if (mrlExpanded.has(key)) { mrlExpanded.delete(key); mrlShowAll.delete(key); } else { mrlExpanded.add(key); }
  renderMrlRows();
});