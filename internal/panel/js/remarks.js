/* remarks.js — 账号备注（服务端备注的读取/迁移/编辑弹窗）
 *
 * 拆自 internal/panel/app.js（WB-C-20 拆分 vouchers.js）。模块之间用显式 import/export 协作；
 * 共享状态是各模块导出的 `export let`，需要跨模块改写的状态走定义模块的 setter。
 */
import { $, LS_REMARKS, api, esc, overviewData, remarksCache, setRemarksCache, toast, usageData, view } from './core.js';
import { loadOverview } from './accounts.js';
import { renderUsage } from './usage.js';
/* ══ 账号备注（服务端 state.json；账号池 / 用量两个视图共用 overview 里的值）══════
   备注存在服务端（与分组同一条通路），换浏览器 / 清缓存都还在。
   展示层只替换文本并挂 .rm-ghost 虚体，账号标识本身仍由服务端下发；
   备注是纯管理信息，不参与选号 / 计费 / 鉴权。 */
export function remarksAll() {
  if (remarksCache) return remarksCache;
  try { setRemarksCache(JSON.parse(localStorage.getItem(LS_REMARKS)) || {}); }
  catch (e) { setRemarksCache({}); }
  return remarksCache;
}
/* 本机旧备注自动上云：只跑一次。
   备注改存服务端之后，老用户浏览器里那份（键是 uid 前 8 位）如果不管，第一次打开就
   会「备注自己没了」——不报错、也没人会发现。这里在拿到第一份 overview（账号列表齐了）
   后自动逐条 POST，全部成功才清本地键；部分失败保留原样，下次启动重试（同值覆盖幂等）。
   账号列表还没加载时直接返回，免得把「查不到」当成「迁完了」。 */
export let remarkAutoMigrated = false;
export async function autoMigrateRemarks() {
  if (remarkAutoMigrated) return;
  const accs = (overviewData && overviewData.accounts) || [];
  if (!accs.length) return;
  remarkAutoMigrated = true;
  let pending = [];
  try { pending = remarkMigrateMap(remarksAll(), accs); } catch (e) { return; }
  if (!pending.length) {
    // 没有可迁移的：顺手把空键删掉，免得每次启动都解析一遍。
    try { if (!Object.keys(remarksAll() || {}).length) localStorage.removeItem(LS_REMARKS); } catch (e) { /* 无所谓 */ }
    return;
  }
  const { ok, bad } = await postRemarks(pending);
  if (!bad.length) {
    try { localStorage.removeItem(LS_REMARKS); } catch (e) { /* 删不掉就下次再传，幂等 */ }
    setRemarksCache({});
  }
  if (ok) {
    toast('本机旧备注已自动上传到服务端（' + ok + ' 条）' +
      (bad.length ? '，失败 ' + bad.length + ' 条' : ''), bad.length ? 'err' : 'ok');
    await reloadRemarkViews();
  }
}
// 账号记录（服务端 overview 快照里的一条），按完整 uid 精确匹配；查不到返回 null。
export function accountOf(uid) {
  const u = String(uid == null ? '' : uid);
  if (!u) return null;
  return ((overviewData && overviewData.accounts) || []).find(s => String(s.uid || '') === u) || null;
}
// 服务端昵称；没有记录/昵称为空白返回空串。
// 必须 trim：上游偶尔回 "   "，非空判断会放过它，界面上就变成一片空白。
export function nicknameOf(uid) {
  const a = accountOf(uid);
  const n = a && a.nickname != null ? String(a.nickname).trim() : '';
  return n;
}
// 备注值取自服务端下发的 overviewData.accounts[].remark（完整 uid）。
export function remarkOf(uid) {
  const a = accountOf(uid);
  return a ? String(a.remark || '') : '';
}
/* nameHtml 必须是已转义的 HTML。回落链「备注 → 服务端昵称 → 调用点自己拼的兜底」：
   显示名的判定必须收在这里。此前没备注时原样返回 nameHtml，而三十多个调用点各自拼的
   兜底值不同（uid8 / uid12 / 昵称/未命名 / 昵称||uid），同一个账号在五个页面能显示成
   五种样子，运维对不上号。昵称为空（上游没给 / 快照里没这个号）时才用调用点的值，
   行为与改动前一致。 */
export function remarkName(uid, nameHtml) {
  const r = remarkOf(uid);
  if (r) return esc(r) + '<span class="rm-ghost">' + nameHtml + '</span>';
  const nick = nicknameOf(uid);
  return nick ? esc(nick) : nameHtml;
}
/* 纯文本上下文（title / toast / confirm / option / textContent）不能塞 HTML */
export function remarkText(uid, name) {
  const r = remarkOf(uid);
  if (r) return r + ' ' + name;
  const nick = nicknameOf(uid);
  return nick || name;
}
/* 只有一列账号标识、没有独立 uid 列的表（用量按账号 / 配额扫描 / 模型限流明细）用这个：
   昵称顶掉 uid 之后就定位不到是哪个号，所以没备注时输出「昵称 + 浅色 uid」两样都留。
   有备注时与 remarkName 完全一致（备注 + 原标识虚体）。 */
export function remarkNameWithUID(uid, uidHtml) {
  const r = remarkOf(uid);
  if (r) return esc(r) + '<span class="rm-ghost">' + uidHtml + '</span>';
  const nick = nicknameOf(uid);
  return nick ? esc(nick) + '<span class="rm-ghost">' + uidHtml + '</span>' : uidHtml;
}
/* C 类：只拿得到「昵称(uid8)」标签，按 uid 前 8 位反查；前缀撞车或查不到就原样返回。
   shown 可覆盖展示文本（请求记录表格只显示剥掉括号的昵称，但仍按完整标签反查）。 */
export function remarkLabel(acctLabel, shown) {
  const label = String(acctLabel == null ? '' : acctLabel);
  const out = shown == null ? label : String(shown);
  const m = /^(.*)\(([^()]*)\)$/.exec(label);
  if (!m || !m[2] || m[2].length > 8) return out;
  const hits = ((overviewData && overviewData.accounts) || []).filter(s => String(s.uid || '').slice(0, 8) === m[2]);
  if (hits.length !== 1) return out;
  const r = remarkOf(hits[0].uid);
  return r ? r + ' ' + out : out;
}
/* C006：日志行是「昵称(uid8)」自由文本，只按已知标签做精确子串替换（不用正则） */
export function remarkSysLog(text) {
  let t = String(text == null ? '' : text);
  for (const s of (overviewData && overviewData.accounts) || []) {
    const nick = String(s.nickname || '').trim();
    if (!nick || !s.remark) continue;
    const label = nick + '(' + String(s.uid || '').slice(0, 8) + ')';
    t = t.split(label).join(remarkOf(s.uid) + ' ' + label);
  }
  return t;
}
/* 旧版本机备注迁移：本地键是 uid 前 8 位，服务端按完整 uid 存。把前缀映射回池内
   账号；前缀撞车（多个账号同前缀）或池里没有的，跳过不猜——宁可漏也不写到错的号上。 */
export function remarkMigrateMap(local, accounts) {
  const byPrefix = {};
  for (const s of accounts || []) {
    const p = String(s.uid || '').slice(0, 8);
    if (p) (byPrefix[p] = byPrefix[p] || []).push(s.uid);
  }
  const out = [];
  for (const k of Object.keys(local || {})) {
    const v = String(local[k] || '').trim();
    const hits = byPrefix[k] || [];
    if (v && hits.length === 1) out.push([hits[0], v]);
  }
  return out;
}

/* 编辑器的行来自 overview 缓存（账号池加载过就有）。只列池内账号——账号移出池后
   服务端不再下发它，本机也没有真值可改。 */
export function remarkFormRows() {
  return ((overviewData && overviewData.accounts) || [])
    .filter(s => s.uid)
    .map(s => ({ uid: s.uid, who: s.nickname || s.uid, group: s.group || '', remark: s.remark || '' }));
}

/* 备注 / 分组的原始值（保存时只提交真正改动过的行，避免「保存」顺手把几十个账号
   各打一次接口）。 */
export let remarkOrig = {};
/* onlyUID 非空时只渲染该账号一行（账号池行内「备注」按钮走这条），避免为改一个号
   在几十行里翻找。 */
export function renderRemarkBody(onlyUID) {
  const box = $('remarkBody');
  if (!box) return;
  let rows = remarkFormRows();
  if (onlyUID) rows = rows.filter(r => r.uid === onlyUID);
  remarkOrig = {};
  rows.forEach(r => { remarkOrig[r.uid] = { remark: r.remark, group: r.group }; });
  // 旧版本机备注（uid 前 8 位）只在用户点按钮后逐条上传，不自动写服务端。
  const pending = remarkMigrateMap(remarksAll(), (overviewData && overviewData.accounts) || []);
  box.innerHTML = (rows.length
    ? rows.map(r => '<div class="rm-row"><span class="rm-who" title="' + esc(r.who) + '">' + esc(r.who) + '</span>' +
        '<input type="text" data-uid="' + esc(r.uid) + '" value="' + esc(r.remark) + '" placeholder="备注（留空即清除）" maxlength="24">' +
        '<input type="text" data-guid="' + esc(r.uid) + '" value="' + esc(r.group) + '" placeholder="分组（留空即未分组）" maxlength="24">' +
        '</div>').join('')
    : '<div class="empty">暂无账号：先在「账号池」加载一次账号列表。</div>') +
    (pending.length
      ? '<div class="rm-row"><span class="rm-who">本机旧备注</span>' +
        '<button class="xs" data-rmigrate="1" type="button">把 ' + pending.length + ' 条本机旧备注上传到服务端</button></div>'
      : '');
  const mb = box.querySelector('[data-rmigrate]');
  if (mb) mb.onclick = migrateLocalRemarks;
}
export function openRemarks(onlyUID) {
  renderRemarkBody(typeof onlyUID === 'string' ? onlyUID : '');
  if ($('remarkVeil')) $('remarkVeil').classList.add('on');
}
export function closeRemarks() { if ($('remarkVeil')) $('remarkVeil').classList.remove('on'); }
/* 保存后重拉 overview（备注/分组都在它里面），用量视图再按新数据重渲染。 */
export async function reloadRemarkViews() {
  try { await loadOverview(true); } catch (e) { /* 拉取失败保持旧画面，保存结果由 toast 报 */ }
  if (view === 'usage' && usageData) renderUsage(usageData);
}
export async function postRemarks(pairs) {
  let ok = 0;
  const bad = [];
  for (const [uid, remark] of pairs) {
    try { await api('accounts/' + encodeURIComponent(uid) + '/remark', { method: 'POST', body: JSON.stringify({ remark }) }); ok++; }
    catch (e) { bad.push(remarkText(uid, uid.slice(0, 8)) + '：' + e.message); }
  }
  return { ok, bad };
}
export async function migrateLocalRemarks() {
  const pending = remarkMigrateMap(remarksAll(), (overviewData && overviewData.accounts) || []);
  if (!pending.length) return;
  const { ok, bad } = await postRemarks(pending);
  // 全部成功才清本地键；部分失败保留，重试只会覆盖同值，无副作用。
  if (!bad.length) {
    try { localStorage.removeItem(LS_REMARKS); } catch (e) { /* 删不掉就下次再传，幂等 */ }
    setRemarksCache({});
  }
  await reloadRemarkViews();
  renderRemarkBody('');
  toast(bad.length
    ? '本机备注已上传 ' + ok + ' 条，失败 ' + bad.length + ' 条（' + bad[0] + '）'
    : '本机备注已全部上传到服务端（' + ok + ' 条）', bad.length ? 'err' : 'ok');
}
export async function saveRemarkForm() {
  // 备注与分组都是服务端字段：只提交真正改动过的行，其余账号不发请求。
  const changed = [];
  document.querySelectorAll('#remarkBody input[data-uid]').forEach(inp => {
    const uid = inp.getAttribute('data-uid'), v = inp.value.trim();
    if (((remarkOrig[uid] || {}).remark || '') !== v) changed.push([uid, 'remark', { remark: v }]);
  });
  document.querySelectorAll('#remarkBody input[data-guid]').forEach(inp => {
    const uid = inp.getAttribute('data-guid'), v = inp.value.trim();
    if (((remarkOrig[uid] || {}).group || '') !== v) changed.push([uid, 'group', { group: v }]);
  });
  closeRemarks();
  let ok = 0;
  const bad = [];
  for (const [uid, kind, body] of changed) {
    try { await api('accounts/' + encodeURIComponent(uid) + '/' + kind, { method: 'POST', body: JSON.stringify(body) }); ok++; }
    catch (e) { bad.push(remarkText(uid, uid.slice(0, 8)) + '：' + e.message); }
  }
  await reloadRemarkViews();
  if (!changed.length) { toast('没有改动'); return; }
  const head = bad.length
    ? '已更新 ' + ok + ' 项，失败 ' + bad.length + ' 项（' + bad[0] + '）'
    : '已更新 ' + ok + ' 项';
  toast(head, bad.length ? 'err' : 'ok');
}
if ($('btnRemarks')) $('btnRemarks').onclick = () => openRemarks('');
if ($('btnRemarkClose')) $('btnRemarkClose').onclick = closeRemarks;
if ($('btnRemarkClear')) $('btnRemarkClear').onclick = async () => {
  const rows = ((overviewData && overviewData.accounts) || []).filter(s => s.uid && s.remark);
  if (!rows.length) { toast('当前没有备注可清空'); return; }
  const names = rows.slice(0, 5).map(s => remarkText(s.uid, s.nickname || String(s.uid).slice(0, 8))).join('、');
  if (!confirm('将清空服务端 ' + rows.length + ' 个账号的备注：' + names +
    (rows.length > 5 ? ' 等' : '') + '。确认？')) return;
  const { ok, bad } = await postRemarks(rows.map(s => [s.uid, '']));
  await reloadRemarkViews();
  renderRemarkBody('');
  toast(bad.length
    ? '已清空 ' + ok + ' 个，失败 ' + bad.length + ' 个（' + bad[0] + '）'
    : '已清空 ' + ok + ' 个账号的备注', bad.length ? 'err' : 'ok');
};
if ($('btnRemarkSave')) $('btnRemarkSave').onclick = saveRemarkForm;
