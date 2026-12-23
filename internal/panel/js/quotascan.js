/* quotascan.js — 主动额度扫描：队列、批量扫描、释放限制
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
// <<< modellimits-app

/* ── 主动额度扫描 ─────────────────────────────────────────────────── */
// 视图只读快照 + 一个手动触发按钮。扫描本身在后台跑，前端轮询即可看进度：
// 手动触发回 202 后立刻返回，running=true 期间每 3 秒刷一次，结束就停。
/* wb-state */ globalThis.qsTimer = null;
/* wb-state */ globalThis.qsRows = [];

// 状态取自后端 last_result（Result* 常量），不是前端猜的：
// 注意 last_kind 是上游原始 code/原因摘要，成功时是空串——读它会恒显「未知」（issue #342）。
//   ok=可用 / quota=额度满 / busy=上游繁忙(不算满) / transient=网络抖动 / denied=凭据失效
const QS_KINDS = {
  ok: ['<span class="tag ok">可用</span>', ''],
  quota: ['<span class="tag bad">额度满</span>', '等重置窗口'],
  busy: ['<span class="tag">上游繁忙</span>', '不算额度满'],
  transient: ['<span class="tag">抖动</span>', '下次重试'],
  denied: ['<span class="tag bad">凭据失效</span>', '该号需重新登录'],
};
globalThis.QS_KINDS = QS_KINDS; /* wb-export */

function qsState(row) {
  if (!row.last_try) return ['<span class="tag">未扫过</span>', ''];
  return QS_KINDS[row.last_result] || ['<span class="tag">未知</span>', ''];
}
globalThis.qsState = qsState; /* wb-export */

function renderQuotaScan(d) {
  qsRows = d.rows || [];
  const en = !!d.enabled;
  const note = $('qsNote');
  if (note) {
    if (!en) note.textContent = '未启用（配置 pool.quota_scan_enabled）';
    else if (d.running) note.textContent = '扫描中…';
    else if (d.last_run) note.textContent = '上次手动扫描：' + ago(d.last_run) + '，发出 ' + (d.last_sent || 0) + ' 条';
    else note.textContent = '周期 ' + (d.interval || 0) + ' 分钟 / 每轮 ' + (d.batch || 0) + ' 条';
  }
  const btn = $('btnQuotaScan');
  if (btn) {
    btn.disabled = !en || !!d.running;
    btn.textContent = d.running ? '扫描中…' : '立即扫描一次';
  }
  const st = $('qsStats');
  if (st) {
    const total = qsRows.length;
    const ok = qsRows.filter(r => r.last_result === 'ok').length;
    const blocked = qsRows.filter(r => r.last_result === 'quota').length;
    st.innerHTML =
      '<div class="st"><span class="k">配额线</span><b>' + total + '</b></div>' +
      '<div class="st"><span class="k">可用</span><b>' + ok + '</b></div>' +
      '<div class="st"><span class="k">已满</span><b>' + blocked + '</b></div>';
  }
  const q = (($('qsQ') || {}).value || '').trim().toLowerCase();
  const rows = !q ? qsRows : qsRows.filter(r =>
    String(r.uid || '').toLowerCase().includes(q) || String(r.model || '').toLowerCase().includes(q));
  const tb = $('qsBody');
  if (!tb) return;
  if (!rows.length) {
    tb.innerHTML = '<tr><td colspan="9" class="hint">' +
      (en ? '还没有扫描记录——点右上角「立即扫描一次」，或等下一个周期。' : '功能未启用。') + '</td></tr>';
    return;
  }
  tb.innerHTML = rows.map(r => {
    const [tag, why] = qsState(r);
    return '<tr>' +
      '<td><code>' + remarkName(r.uid, esc(String(r.uid || '').slice(0, 12))) + '</code></td>' +
      '<td>' + esc(r.model || '') + '</td>' +
      '<td>' + esc(r.realm || '—') + '</td>' +
      '<td>' + tag + '</td>' +
      '<td>' + ago(r.last_try) + '</td>' +
      '<td>' + ago(r.last_ok) + '</td>' +
      '<td>' + (r.next_due ? ago(r.next_due).replace('前', '后') : '—') + '</td>' +
      '<td>' + (r.fails || 0) + '</td>' +
      '<td class="hint">' + esc(why || r.last_result || '') + '</td>' +
    '</tr>';
  }).join('');
}
globalThis.renderQuotaScan = renderQuotaScan; /* wb-export */

async function loadQuotaScan() {
  try {
    const d = await api('quotascan');
    renderQuotaScan(d);
    // 只在扫描中才继续轮询：扫描一次要几十秒，无限轮询只是白耗请求。
    if (d.running) {
      clearTimeout(qsTimer);
      qsTimer = setTimeout(loadQuotaScan, 3000);
    }
  } catch (e) {
    const note = $('qsNote');
    if (note) note.textContent = '读取失败：' + (e.message || e);
  }
}
globalThis.loadQuotaScan = loadQuotaScan; /* wb-export */

async function runQuotaScan() {
  const btn = $('btnQuotaScan');
  if (btn) { btn.disabled = true; btn.textContent = '启动中…'; }
  try {
    await api('quotascan/run', { method: 'POST' });
    await loadQuotaScan();
  } catch (e) {
    // 409 = 已在跑（多标签/双击），刷新一次让按钮回到正确状态即可，不当错误报。
    if (e.status === 409) { await loadQuotaScan(); return; }
    const note = $('qsNote');
    if (note) note.textContent = '触发失败：' + (e.message || e);
    if (btn) { btn.disabled = false; btn.textContent = '立即扫描一次'; }
  }
}
globalThis.runQuotaScan = runQuotaScan; /* wb-export */

/* 事件绑定放在本块末尾：前端测试会按函数边界切片跑 node 校验，
   绑定写在别人切片里会引用到尚未定义的函数（实测 packages 用例 ReferenceError）。 */
if ($('btnQuotaScan')) $('btnQuotaScan').onclick = runQuotaScan;

/* 风控连坐暂停的人工解除入口（POST /panel/api/restriction/release）。
   幂等：没有暂停时后端返回空 map，提示「当前没有暂停」，不当错误处理。 */
async function releaseRestriction() {
  const btn = $('btnRestrictRelease');
  if (btn) { btn.disabled = true; btn.textContent = '解除中…'; }
  try {
    const d = await api('restriction/release', { method: 'POST' });
    const rel = (d && d.released) || {};
    const realms = Object.keys(rel);
    toast(realms.length
      ? '已解除：' + realms.map(r => r + '（原剩 ' + rel[r] + '）').join('、')
      : '当前没有连坐暂停');
  } catch (e) {
    toast('解除失败：' + e.message, 'err');
  } finally {
    if (btn) { btn.disabled = false; btn.textContent = '立即解除'; }
  }
}
globalThis.releaseRestriction = releaseRestriction; /* wb-export */
if ($('btnRestrictRelease')) $('btnRestrictRelease').onclick = releaseRestriction;
if ($('qsQ')) $('qsQ').oninput = () => renderQuotaScan({ rows: qsRows, enabled: true });