/* vouchers.js — 开学季券码、账号备注、积分包加载与同步
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 开学季券码查询（弹窗，仿活动页 #/prizes?tab=vouchers）──────────── */
/* copyText：clipboard API 只在 secure context（https/localhost）可用，
   远程 http 面板会拿不到 navigator.clipboard → 降级 execCommand。 */
function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) return navigator.clipboard.writeText(text);
  return new Promise((resolve, reject) => {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.cssText = 'position:fixed;opacity:0';
    document.body.appendChild(ta);
    ta.select();
    try { document.execCommand('copy') ? resolve() : reject(new Error('copy failed')); }
    catch (e) { reject(e); }
    finally { ta.remove(); }
  });
}
globalThis.copyText = copyText; /* wb-export */

function vcCard(v) {
  const expired = v.valid_to && new Date(v.valid_to) < new Date();
  return '<div class="vc' + (expired ? ' expired' : '') + '">' +
    '<div class="hd"><span class="nm">' + esc(v.prize_name || v.sku_code || '券') + '</span>' +
    (expired ? '<span class="tag bad">已过期</span>' : '<span class="tag ok">可使用</span>') + '</div>' +
    '<div class="meta">' +
      (v.valid_to ? '有效期至 ' + esc(v.valid_to) : '长期有效') +
      (v.granted_at ? ' · ' + esc(v.granted_at.slice(0, 10)) + ' 抽中' : '') +
    '</div>' +
    '<div class="sep"></div>' +
    '<div class="ft"><span class="lab">券码</span><code>' + esc(v.code || '-') + '</code>' +
    '<span class="acts">' +
      (v.code ? '<button class="xs ghost" data-qr="' + esc(v.code) + '">二维码</button>' : '') +
      '<button class="xs ghost" data-copy="' + esc(v.code || '') + '">复制</button>' +
    '</span></div>' +
    '</div>';
}
globalThis.vcCard = vcCard; /* wb-export */

async function loadSchoolVouchers() {
  const body = $('vcBody');
  $('vcVeil').classList.add('on');
  body.innerHTML = '<div class="state"><span class="dots">查询中</span></div>';
  $('vcNote').textContent = '';
  try {
    const d = await api('school/vouchers');
    const arr = d.accounts || [];
    const ok = arr.filter(a => !a.error);
    const total = ok.reduce((n, a) => n + (a.vouchers || []).length, 0);
    body.innerHTML = ok.filter(a => (a.vouchers || []).length).map(a =>
      '<div class="vc-acct"><span class="nm">' + remarkName(a.uid, esc(a.nickname || a.uid)) + '</span>' +
      '<span>' + a.vouchers.length + ' 张</span></div>' +
      a.vouchers.map(vcCard).join('')
    ).join('') || '<div class="empty"><div class="big">🎟️</div>还没有抽到券</div>';
    $('vcNote').textContent = total ? total + ' 张券 · ' + ok.filter(a => !(a.vouchers || []).length).length + ' 个账号未抽中' : '';
    const errs = arr.filter(a => a.error);
    if (errs.length) {
      body.insertAdjacentHTML('beforeend', '<div class="note" style="color:var(--warn);margin-top:8px">查询失败：' +
        errs.map(a => remarkName(a.uid, esc(a.nickname || a.uid.slice(0, 8))) + '（' + esc(a.error) + '）').join('、') + '</div>');
    }
    body.querySelectorAll('button[data-copy]').forEach(b => b.onclick = async () => {
      try { await copyText(b.dataset.copy); toast('券码已复制', 'ok'); }
      catch (e) { toast('复制失败，请手动选择券码', 'err'); }
    });
    // 二维码：券码本体编码为 QR（到店出示扫描），点击切换显示/隐藏
    body.querySelectorAll('button[data-qr]').forEach(b => b.onclick = () => {
      const card = b.closest('.vc');
      const old = card.querySelector('.vc-qr');
      if (old) { old.remove(); return; }
      const box = document.createElement('div');
      box.className = 'vc-qr';
      try { box.innerHTML = qrSVG(qrMatrix(b.dataset.qr), 148); }
      catch (e) { box.innerHTML = '<span class="note">二维码生成失败：' + esc(e.message) + '</span>'; }
      card.appendChild(box);
    });
  } catch (e) {
    body.innerHTML = '<div class="state err">' + esc(e.message) + '</div>';
  }
}
globalThis.loadSchoolVouchers = loadSchoolVouchers; /* wb-export */

// 按需拉取（移植上游 8391a05）：packages 是**逐账号实时查上游**，切进本视图就打一次，
// 账号一多既慢又压上游。有缓存先直接渲染（标注数据年龄），只有首次进入或显式刷新生效。
/* wb-state */ globalThis.lastPackages = null;
/* wb-state */ globalThis.lastPackagesAt = 0;
/* wb-state */ globalThis.lastPkLimit = 0;

// invalidatePackages 账号/凭据/余额变更后作废积分构成与到期明细缓存。
// 缓存没有 TTL，不加这一处会把旧 401 行一直顶到用户手点刷新——重新登录后
// 「点检查还是 401」的观感就是这么来的。
function invalidatePackages() { lastPackages = null; lastPackagesAt = 0; }
globalThis.invalidatePackages = invalidatePackages; /* wb-export */

async function loadPackages(force) {
  if (!force && lastPackages) {
    renderPackages(lastPackages, lastPkLimit);
    const ageMin = Math.floor((Date.now() - lastPackagesAt) / 60000);
    if (ageMin > 0) $('pkNote').textContent = lastPackages.accounts.length + ' 个账号 · ' + ageMin + ' 分钟前的数据，点「刷新」更新';
    return;
  }
  $('pkSummary').innerHTML = '<div class="empty">查询中…（逐账号向上游实时查询）</div>';
  $('pkDetail').innerHTML = '';
  $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">查询中…</div>';
  try {
    const [d, c] = await Promise.all([
      api('packages'),
      api('config').catch(() => null),
    ]);
    lastPackages = d;
    lastPackagesAt = Date.now();
    lastPkLimit = pkDetailLimit(c && c.config);
    renderPackages(d, lastPkLimit);
  } catch (e) {
    $('pkSummary').innerHTML = '<div class="empty">读取失败：' + esc(e.message) + '</div>';
    $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">读取失败：' + esc(e.message) + '</div>';
  }
}
globalThis.loadPackages = loadPackages; /* wb-export */

// 「刷新」始终实时查：必须显式 force —— 直接 `onclick = loadPackages` 会把事件对象当真值传进去，恒等于强刷。
if ($('btnPk')) $('btnPk').onclick = () => loadPackages(true);

/* ══ 账号备注（服务端 state.json；账号池 / 用量两个视图共用 overview 里的值）══════
   备注存在服务端（与分组同一条通路），换浏览器 / 清缓存都还在。
   展示层只替换文本并挂 .rm-ghost 虚体，账号标识本身仍由服务端下发；
   备注是纯管理信息，不参与选号 / 计费 / 鉴权。 */
function remarksAll() {
  if (remarksCache) return remarksCache;
  try { remarksCache = JSON.parse(localStorage.getItem(LS_REMARKS)) || {}; }
  catch (e) { remarksCache = {}; }
  return remarksCache;
}
globalThis.remarksAll = remarksAll; /* wb-export */
/* 本机旧备注自动上云：只跑一次。
   备注改存服务端之后，老用户浏览器里那份（键是 uid 前 8 位）如果不管，第一次打开就
   会「备注自己没了」——不报错、也没人会发现。这里在拿到第一份 overview（账号列表齐了）
   后自动逐条 POST，全部成功才清本地键；部分失败保留原样，下次启动重试（同值覆盖幂等）。
   账号列表还没加载时直接返回，免得把「查不到」当成「迁完了」。 */
/* wb-state */ globalThis.remarkAutoMigrated = false;
async function autoMigrateRemarks() {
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
    remarksCache = {};
  }
  if (ok) {
    toast('本机旧备注已自动上传到服务端（' + ok + ' 条）' +
      (bad.length ? '，失败 ' + bad.length + ' 条' : ''), bad.length ? 'err' : 'ok');
    await reloadRemarkViews();
  }
}
globalThis.autoMigrateRemarks = autoMigrateRemarks; /* wb-export */
// 账号记录（服务端 overview 快照里的一条），按完整 uid 精确匹配；查不到返回 null。
function accountOf(uid) {
  const u = String(uid == null ? '' : uid);
  if (!u) return null;
  return ((overviewData && overviewData.accounts) || []).find(s => String(s.uid || '') === u) || null;
}
globalThis.accountOf = accountOf; /* wb-export */
// 服务端昵称；没有记录/昵称为空白返回空串。
// 必须 trim：上游偶尔回 "   "，非空判断会放过它，界面上就变成一片空白。
function nicknameOf(uid) {
  const a = accountOf(uid);
  const n = a && a.nickname != null ? String(a.nickname).trim() : '';
  return n;
}
globalThis.nicknameOf = nicknameOf; /* wb-export */
// 备注值取自服务端下发的 overviewData.accounts[].remark（完整 uid）。
function remarkOf(uid) {
  const a = accountOf(uid);
  return a ? String(a.remark || '') : '';
}
globalThis.remarkOf = remarkOf; /* wb-export */
/* nameHtml 必须是已转义的 HTML。回落链「备注 → 服务端昵称 → 调用点自己拼的兜底」：
   显示名的判定必须收在这里。此前没备注时原样返回 nameHtml，而三十多个调用点各自拼的
   兜底值不同（uid8 / uid12 / 昵称/未命名 / 昵称||uid），同一个账号在五个页面能显示成
   五种样子，运维对不上号。昵称为空（上游没给 / 快照里没这个号）时才用调用点的值，
   行为与改动前一致。 */
function remarkName(uid, nameHtml) {
  const r = remarkOf(uid);
  if (r) return esc(r) + '<span class="rm-ghost">' + nameHtml + '</span>';
  const nick = nicknameOf(uid);
  return nick ? esc(nick) : nameHtml;
}
globalThis.remarkName = remarkName; /* wb-export */
/* 纯文本上下文（title / toast / confirm / option / textContent）不能塞 HTML */
function remarkText(uid, name) {
  const r = remarkOf(uid);
  if (r) return r + ' ' + name;
  const nick = nicknameOf(uid);
  return nick || name;
}
globalThis.remarkText = remarkText; /* wb-export */
/* 只有一列账号标识、没有独立 uid 列的表（用量按账号 / 配额扫描 / 模型限流明细）用这个：
   昵称顶掉 uid 之后就定位不到是哪个号，所以没备注时输出「昵称 + 浅色 uid」两样都留。
   有备注时与 remarkName 完全一致（备注 + 原标识虚体）。 */
function remarkNameWithUID(uid, uidHtml) {
  const r = remarkOf(uid);
  if (r) return esc(r) + '<span class="rm-ghost">' + uidHtml + '</span>';
  const nick = nicknameOf(uid);
  return nick ? esc(nick) + '<span class="rm-ghost">' + uidHtml + '</span>' : uidHtml;
}
globalThis.remarkNameWithUID = remarkNameWithUID; /* wb-export */
/* C 类：只拿得到「昵称(uid8)」标签，按 uid 前 8 位反查；前缀撞车或查不到就原样返回。
   shown 可覆盖展示文本（请求记录表格只显示剥掉括号的昵称，但仍按完整标签反查）。 */
function remarkLabel(acctLabel, shown) {
  const label = String(acctLabel == null ? '' : acctLabel);
  const out = shown == null ? label : String(shown);
  const m = /^(.*)\(([^()]*)\)$/.exec(label);
  if (!m || !m[2] || m[2].length > 8) return out;
  const hits = ((overviewData && overviewData.accounts) || []).filter(s => String(s.uid || '').slice(0, 8) === m[2]);
  if (hits.length !== 1) return out;
  const r = remarkOf(hits[0].uid);
  return r ? r + ' ' + out : out;
}
globalThis.remarkLabel = remarkLabel; /* wb-export */
/* C006：日志行是「昵称(uid8)」自由文本，只按已知标签做精确子串替换（不用正则） */
function remarkSysLog(text) {
  let t = String(text == null ? '' : text);
  for (const s of (overviewData && overviewData.accounts) || []) {
    const nick = String(s.nickname || '').trim();
    if (!nick || !s.remark) continue;
    const label = nick + '(' + String(s.uid || '').slice(0, 8) + ')';
    t = t.split(label).join(remarkOf(s.uid) + ' ' + label);
  }
  return t;
}
globalThis.remarkSysLog = remarkSysLog; /* wb-export */
/* 旧版本机备注迁移：本地键是 uid 前 8 位，服务端按完整 uid 存。把前缀映射回池内
   账号；前缀撞车（多个账号同前缀）或池里没有的，跳过不猜——宁可漏也不写到错的号上。 */
function remarkMigrateMap(local, accounts) {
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
globalThis.remarkMigrateMap = remarkMigrateMap; /* wb-export */

/* 编辑器的行来自 overview 缓存（账号池加载过就有）。只列池内账号——账号移出池后
   服务端不再下发它，本机也没有真值可改。 */
function remarkFormRows() {
  return ((overviewData && overviewData.accounts) || [])
    .filter(s => s.uid)
    .map(s => ({ uid: s.uid, who: s.nickname || s.uid, group: s.group || '', remark: s.remark || '' }));
}
globalThis.remarkFormRows = remarkFormRows; /* wb-export */

/* 备注 / 分组的原始值（保存时只提交真正改动过的行，避免「保存」顺手把几十个账号
   各打一次接口）。 */
/* wb-state */ globalThis.remarkOrig = {};
/* onlyUID 非空时只渲染该账号一行（账号池行内「备注」按钮走这条），避免为改一个号
   在几十行里翻找。 */
function renderRemarkBody(onlyUID) {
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
globalThis.renderRemarkBody = renderRemarkBody; /* wb-export */
function openRemarks(onlyUID) {
  renderRemarkBody(typeof onlyUID === 'string' ? onlyUID : '');
  if ($('remarkVeil')) $('remarkVeil').classList.add('on');
}
globalThis.openRemarks = openRemarks; /* wb-export */
function closeRemarks() { if ($('remarkVeil')) $('remarkVeil').classList.remove('on'); }
globalThis.closeRemarks = closeRemarks; /* wb-export */
/* 保存后重拉 overview（备注/分组都在它里面），用量视图再按新数据重渲染。 */
async function reloadRemarkViews() {
  try { await loadOverview(true); } catch (e) { /* 拉取失败保持旧画面，保存结果由 toast 报 */ }
  if (view === 'usage' && usageData) renderUsage(usageData);
}
globalThis.reloadRemarkViews = reloadRemarkViews; /* wb-export */
async function postRemarks(pairs) {
  let ok = 0;
  const bad = [];
  for (const [uid, remark] of pairs) {
    try { await api('accounts/' + encodeURIComponent(uid) + '/remark', { method: 'POST', body: JSON.stringify({ remark }) }); ok++; }
    catch (e) { bad.push(remarkText(uid, uid.slice(0, 8)) + '：' + e.message); }
  }
  return { ok, bad };
}
globalThis.postRemarks = postRemarks; /* wb-export */
async function migrateLocalRemarks() {
  const pending = remarkMigrateMap(remarksAll(), (overviewData && overviewData.accounts) || []);
  if (!pending.length) return;
  const { ok, bad } = await postRemarks(pending);
  // 全部成功才清本地键；部分失败保留，重试只会覆盖同值，无副作用。
  if (!bad.length) {
    try { localStorage.removeItem(LS_REMARKS); } catch (e) { /* 删不掉就下次再传，幂等 */ }
    remarksCache = {};
  }
  await reloadRemarkViews();
  renderRemarkBody('');
  toast(bad.length
    ? '本机备注已上传 ' + ok + ' 条，失败 ' + bad.length + ' 条（' + bad[0] + '）'
    : '本机备注已全部上传到服务端（' + ok + ' 条）', bad.length ? 'err' : 'ok');
}
globalThis.migrateLocalRemarks = migrateLocalRemarks; /* wb-export */
async function saveRemarkForm() {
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
globalThis.saveRemarkForm = saveRemarkForm; /* wb-export */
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

/* 账号身份色板（8 槽）。槽位 0 = var(--accent)（**主题主色**，浅色主题下
   自动跟随；刻意保留，因为它承载的是"第一条线=当前主题强调色"的既有语义，
   不是与状态语义撞车），槽位 1~7 走 CSS 变量 --bh-1..--bh-7，两套主题各一份。

   ── 各槽色相与选它的理由（色相为实测值） ──────────────────────────
   槽0 227°  var(--accent)   主题主色，非新增取舍
   槽1  58°  黄                语义色的 38°(warn) 与 154°(ok) 之间唯一能放的点
   槽2  96°  黄绿              离三语义色都远（≥46°），最"安全"的槽位
   槽3 135°  绿                在 warn/ok 之间的另一侧，与 58° 相距 77°
   槽4 191°  青                冷色区，与 accent(227°) 相距 36°
   槽5 247°  蓝紫              与 accent 相距 19°，靠明度/饱和度区分（见下）
   槽6 295°  品红              远离所有语义色（≥66°）
   槽7 343°  玫红              与 bad(2.6°) 相距 20°，靠低饱和暖粉区分
   相邻间距：77/40/42/42/42/42/40 度（槽1→槽7 内部链），最小 40°。

   ── 为何避开语义色 ────────────────────────────────────────────────
   绿/红/黄已被状态语义占用（--ok 可用 / --bad 失败 / --warn 限流告警）。
   账号身份色若与它们同色相，同一颜色就有两个互斥含义（"某账号" vs "状态"），
   读者必然误读 —— 这是 §十一"一个视觉通道只承载一种含义"的直接推论。
   故 1~7 槽都把色相放在距 warn/ok/bad 至少 20° 的位置（浅色主题下
   warn 37°、ok 155°、bad 3°，均已核验）。

   ⚠️ 这里有一个**已实测的取舍**，勿轻改：要求「8 色 + 相邻相差距 ≥40° +
   同时避开 全部 4 个语义色(含 accent) ±20°」三者**数学上不可同时成立** ——
   4 个禁区共占 160°，而 8 槽相邻 ≥40° 需要 320° 的弧，160+320 > 360。
   穷举求解证实：若同时避开 accent，最大可实现的相邻最小间距只有 38.5°。
   因此本色板选择：**槽位 0 复用 accent（不视为撞车）**，1~7 槽避开 warn/ok/bad
   且相邻间距 ≥40°。槽 5(247°) 与 accent 相距仅 19° 是这一取舍的唯一代价 ——
   它靠**明显不同的明度/饱和度**（accent 是高饱和靛蓝、槽5 是亮紫）来区分，
   这是 20° 色相判据之外的第二条判据，符合任务"或明度/饱和度明显不同"的允许。

   ── 两套主题（硬编码 hex 必须两套，见 index.html） ────────────────
   对比度实测（深底 #14171f / 浅底 #ffffff，WCAG 对比度）：
     槽1 13.3/4.6  槽2 14.1/4.5  槽3 13.5/4.5  槽4 11.8/4.5
     槽5  6.4/11.8 槽6  7.1/5.9  槽7  6.7/6.4   槽0(var(--accent)) 4.9/5.4
   全部达到非文本对比度 3:1 的要求，且多数 ≥4.5:1。 */
const BH_COLORS = [
  'var(--accent)', 'var(--bh-1)', 'var(--bh-2)', 'var(--bh-3)',
  'var(--bh-4)', 'var(--bh-5)', 'var(--bh-6)', 'var(--bh-7)',
];
globalThis.BH_COLORS = BH_COLORS; /* wb-export */
/* 域元数据：cn = 国内（CodeBuddy），global = 国际（WorkBuddy）。
   两域的积分不同源、不可互换（连上游 base 与模型目录都不同），
   因此**跨域求和语义不成立** —— 余额趋势与模型页都必须分域展示，
   不做"国内 + 国际"的全局总计。 */
const BH_REALMS = [
  { key: 'cn', label: '国内' },
  { key: 'global', label: '国际' },
];
globalThis.BH_REALMS = BH_REALMS; /* wb-export */
/* bhRealm 当前选中的域。null = 尚未初始化（首次加载时按数据自动选一个非空域）。 */
/* wb-state */ globalThis.bhRealm = null;
/* realmOf 归一化账号域：空/未知归入 'other'（不静默丢弃，让它可见）。 */
function realmOf(s) {
  const r = (s && s.realm) || '';
  return r === 'cn' || r === 'global' ? r : 'other';
}
globalThis.realmOf = realmOf; /* wb-export */
/* pickRealm 选择默认域：优先记住的选择，其次第一个有数据的已知域。 */
function pickRealm(rows) {
  const have = {};
  rows.forEach(s => { have[realmOf(s)] = true; });
  const remembered = (function () {
    try { return localStorage.getItem('bhRealm'); } catch (e) { return null; }
  })();
  if (remembered && have[remembered]) return remembered;
  const first = BH_REALMS.find(r => have[r.key]);
  if (first) return first.key;
  return have.other ? 'other' : (BH_REALMS[0] && BH_REALMS[0].key) || 'cn';
}
globalThis.pickRealm = pickRealm; /* wb-export */
/* filterRealm 取当前域的账号行。 */
function filterRealm(rows, realm) {
  return rows.filter(s => realmOf(s) === realm);
}
globalThis.filterRealm = filterRealm; /* wb-export */
/* renderBalanceChart 画多账号余额折线。
   x 轴按**真实时间比例**排布（30 分钟等间隔），而非数据序号等距——
   因为"什么时候到账/掉分"本身就是这张图要回答的问题。 */
function renderBalanceChart(series) {
  const host = $('bhChart');
  const rows = (series || []).filter(s => (s.points || []).length >= 1);
  if (!rows.length) {
    host.innerHTML = '<div class="us-empty">暂无余额采样。服务每 30 分钟自动记录一点，' +
      '余额刷新后即出现（也可点上方「刷新」立即采样一次）。</div>';
    return;
  }
  let t0 = Infinity, t1 = -Infinity, lo = Infinity, hi = -Infinity;
  rows.forEach(s => s.points.forEach(p => {
    const t = Number(p.t) * 1000;
    if (t < t0) t0 = t;
    if (t > t1) t1 = t;
    const c = Number(p.c);
    if (c < lo) lo = c;
    if (c > hi) hi = c;
  }));
  if (t1 <= t0) t1 = t0 + 1;                  // 单点：给最小跨度，避免除零
  if (hi <= lo) hi = lo + 1;                  // 水平线：撑开一点，否则贴边
  // y 轴下界（20260918 用户反馈"丑"的真实根因）。
  //
  // 现象：坐标轴 1854~7499，但两条线都在 2400 以上 —— 底部一大片空白。
  // 根因：`lo = Math.max(0, lo - pad)` 把下界夹到 0。夹 0 本身是对的
  //       （§十：余额非负，不能画负刻度），但代价是最低值离 0 很远时底部全空。
  //
  // 关键区分（我一开始诊断错了）：所谓"中间空档"实测只有 440/7833 = 5.6%，
  // 不是问题；真正的浪费是 0 ~ 最低值 这段（30.6%）。
  //
  // 修法：下界取 max(0, 最低值-留白)，仅当最低值本身贴近 0（< 轴高 15%）时
  // 才贴 0（那时更符合"余额从 0 起"的直觉）。
  // 不违反 §十：下界仍是真实值域下沿，轴标签是真余额，不产出不可能的刻度。
  const pad = (hi - lo) * 0.12;
  const rawLo = Math.max(0, lo - pad);
  const dataLo = lo;
  hi += pad;
  const AXIS_ZERO_SNAP = 0.15;
  lo = (dataLo <= (hi - rawLo) * AXIS_ZERO_SNAP) ? 0 : rawLo;

  // 坐标系 1:1：W 取容器实际宽度，文字/线宽不再被 CSS 缩放（见 measureWidth 注释）。
  const W = measureWidth(host), H = 200, PL = 52, PR = 12, PT = 12, PB = 26;
  const iw = W - PL - PR, ih = H - PT - PB;
  const X = t => PL + iw * ((t - t0) / (t1 - t0));
  // Y 映射：单段线性（不压缩空档 —— 实测空档仅 5.6%，压缩反而放大它）。
  const Y = c => PT + ih - ih * ((c - lo) / (hi - lo));
  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" preserveAspectRatio="none" role="img">';
  for (let i = 0; i <= 4; i++) {              // y 轴 4 档刻度
    const v = lo + (hi - lo) * i / 4;
    const y = Y(v);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) + '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) + '" text-anchor="end">' +
      fmtNum(Math.round(v)) + '</text>';
  }
  out += '<line class="ax" x1="' + PL + '" y1="' + (PT + ih) + '" x2="' + (W - PR) + '" y2="' + (PT + ih) + '"/>';

  // 轴不从 0 起时**必须显式标注**（§十一：口径不标注会被误读）。
  // 不标的话，读者会把"两线贴得很近/很远"按 0 基线理解，从而**高估相对差距**。
  // 这里画一个标准的"截断轴"符号（轴左下两道斜杠）+ 文字说明。
  if (lo > 0) {
    const yb = PT + ih;
    out += '<path class="axbreak" d="M' + (PL - 4) + ' ' + (yb - 3) + ' l4 -6 M' + (PL + 1) + ' ' +
      (yb - 3) + ' l4 -6" fill="none" stroke-width="1.4"/>';
    out += '<text class="tk" x="' + (PL + 9) + '" y="' + (yb - 4) + '" text-anchor="start">轴不从 0 起</text>';
  }

  const spanDays = (t1 - t0) / 86400000;      // x 轴标签：首/中/末三点
  const fmtT = t => {
    const d = new Date(t);
    const mm = String(d.getMonth() + 1).padStart(2, '0');
    const dd = String(d.getDate()).padStart(2, '0');
    if (spanDays <= 2) return mm + '-' + dd + ' ' + String(d.getHours()).padStart(2, '0') + ':00';
    return mm + '-' + dd;
  };
  // x 轴刻度：与下方「每日变化」图**用同一套刻度密度**（都按天数 / 10 取整）。
  // 为什么必须一致（设计心理学 · 格式塔相似律）：两张图上下排列、共享同一个时间窗，
  // 读者想回答「10-15 那根大绿柱对应上图的哪一段」时靠的是纵向对齐刻度；
  // 旧实现上图固定 3 点、下图按天算 8 点，两张图刻度错位，无法对照。
  const tickCount = Math.max(2, Math.min(10, Math.ceil(spanDays / 3) + 1));
  for (let i = 0; i < tickCount; i++) {
    const t = t0 + (t1 - t0) * (tickCount === 1 ? 0 : i / (tickCount - 1));
    out += '<text class="tk" x="' + X(t).toFixed(1) + '" y="' + (H - 8) +
      '" text-anchor="' + (i === 0 ? 'start' : i === tickCount - 1 ? 'end' : 'middle') + '">' + esc(fmtT(t)) + '</text>';
  }

  // 色板序号只按**健康系列**推进：失效号用灰线但不占号，避免健康号换色。
  let liveIdx = 0;
  rows.forEach((s, si) => {
    const dead = bhIsDead(s);
    const color = bhColorOf(s.uid, dead ? 0 : liveIdx++, dead);
    const pts = s.points.map(p => ({ x: X(Number(p.t) * 1000), y: Y(Number(p.c)), c: Number(p.c), t: Number(p.t) * 1000, g: p.d }));
    // 平滑 <path>（monotone，不过冲 —— 见 smoothPath 注释）+ 统一线宽/线帽。
    // 线宽按**本图系列数**取档，两处折线共用同一函数，风格不会各走各的。
    out += '<path fill="none" stroke="' + color + '" stroke-width="' + lineWidthFor(rows.length) +
      '" stroke-linecap="round" stroke-linejoin="round" d="' + smoothPath(pts) + '"/>';
    // 点标记：**只标"显著变化"**，不是每个点都画圈。
    //
    // 为何改（20260918 用户反馈"丑"）：原先 delta !== 0 就画圈，151 个采样点
    // × 2 账号 ≈ 300 个绿/红圆点。折线本身已表达趋势，圆点是**重复编码**；
    // 而鲜艳小圆点是人眼**前注意加工**最易捕捉的特征 —— 结果注意力被 300 个点
    // 抓走，反而看不见"线"（想看的趋势）。且相邻点间距 ~7px、圆点直径 6px，
    // 已经糊成一条花带，退化为噪音。
    //
    // 阈值取该账号**自身跨度**的 3%（而非固定值）：水位 4000 的号与 400 的号，
    // "显著"的绝对量不同，用相对值才等价可比。跨度极小时保底 1，避免永不标记。
    const span = Math.max(1, hi - lo);
    const markMin = Math.max(1, span * 0.03);
    // 点数自适应：点数 > POINT_MARK_MAX 时不再逐点画实心小圆（见其注释），
    // 显著变化点仍然标记 —— 两者是不同用途：前者是"采样点"，后者是"事件"。
    const markAll = shouldMarkPoints(pts.length);
    pts.forEach((p, i) => {
      const prev = i > 0 ? pts[i - 1] : null;
      const delta = prev ? p.c - prev.c : 0;
      const sig = prev && Math.abs(delta) >= markMin;
      const up = delta > 0;
      const when = new Date(p.t).toLocaleString('zh-CN', { hour12: false });
      const head = remarkText(s.uid, s.name || s.uid.slice(0, 8)) + '  ' + when + (p.g ? '（日粒度）' : '');
      const tip = head + '\n余额 ' + fmtNum(p.c) +
        (prev ? '\n较上一点 ' + (delta > 0 ? '+' : '') + fmtNum(delta) : '');
      if (sig) {
        // 显著变化：涨=绿、跌=红（唯一允许"借用"语义色的地方 —— 因为它
        // 表达的**就是**涨跌语义，不是账号身份）。
        out += '<circle cx="' + p.x.toFixed(1) + '" cy="' + p.y.toFixed(1) + '" r="2.6" ' +
          'fill="' + (up ? 'var(--ok)' : 'var(--bad)') + '"><title>' + esc(tip) + '</title></circle>';
      } else if (markAll) {
        out += drawPointMarker(p.x, p.y, true, color, tip);
      } else {
        // 点太密：不画圆点，但**保留透明热区**，悬停仍可查任意点。
        // 减少的是视觉噪音，不是信息量 —— 这是"降噪"与"减信息"的关键区别。
        out += drawPointMarker(p.x, p.y, false, color, tip);
      }
    });
    const last = pts[pts.length - 1];          // 末点加大命中圈，便于悬停
    out += '<circle cx="' + last.x.toFixed(1) + '" cy="' + last.y.toFixed(1) + '" r="9" fill="transparent">' +
      '<title>' + esc(remarkText(s.uid, s.name || s.uid.slice(0, 8))) + '  当前 ' + fmtNum(last.c) + '</title></circle>';
  });
  out += '</svg>';
  host.innerHTML = out;

  const lg = $('bhLegend');
  // 账号名加 truncate 包装：超长名（如「汪羽杰（工作相关内容不要发v）」）会挤压卡头，
  // 按 12em 截断 + 省略号，完整名放 title 悬浮可见（识别优先、完整信息可及）。
  if (lg) lg.innerHTML = rows.map((s, i) => {
    const nm = s.name || s.uid.slice(0, 8);
    return '<i class="sw" style="background:' + BH_COLORS[i % BH_COLORS.length] + '"></i>' +
      '<span class="lg-name" title="' + esc(remarkText(s.uid, nm)) + '">' + remarkName(s.uid, esc(nm)) + '</span>';
  }).join(' ');
}
globalThis.renderBalanceChart = renderBalanceChart; /* wb-export */
/* renderDailyBars 画「每日变化」分组柱状图：x = 日期，每账号一根。
   与余额折线的区别：折线看"水位随时间"，这里看"每天的净变化量"（涨跌方向 + 幅度）。
   不完整日（今日 / 服务中途启用那天）用低透明度 + 虚线描边标出 —— 否则
   「今天只涨了一点」会被误读成「今天赚得少」，其实是当天还没采完。 */
function renderDailyBars(series) {
  const host = $('bhDaily');
  if (!host) return;
  // 收集所有日期（并集，升序）
  const daySet = new Set();
  series.forEach(s => (s.daily || []).forEach(d => daySet.add(d.day)));
  const days = [...daySet].sort();
  if (!days.length) {
    host.innerHTML = '<div class="us-empty">暂无按日数据（需跨过零点后才出现第一天）。</div>';
    const lg = $('bhDailyLegend');
    if (lg) lg.innerHTML = '';
    return;
  }
  // 每个账号每天的变化值，以及是否有任一不完整
  const map = new Map(); // uid -> {day: {change, full}}
  const fullMap = new Map();
  series.forEach(s => {
    const m = {};
    (s.daily || []).forEach(d => { m[d.day] = d.change; if (!d.full) fullMap.set(s.uid + '|' + d.day, true); });
    map.set(s.uid, m);
  });
  // y 轴范围：正负分开，零轴居中
  let hi = 0, lo = 0;
  series.forEach(s => (s.daily || []).forEach(d => {
    if (d.change > hi) hi = d.change;
    if (d.change < lo) lo = d.change;
  }));
  // ⭐ 离群点裁剪（20261021）：纵轴用 P95 分位而非极值，超出者单独标记。
  // 为什么：一次 +4414 的到账（如新手礼包）会把轴拉到 ±4414，其余日常 ±500
  // 的波动被压成 2px 短线 —— 韦伯-费希纳定律：人读的是**比例**，轴被离群值
  // 撑开后，真正想看的「今天比昨天多赚多少」在视觉上消失，80% 的像素在
  // 表达「接近零」（数据墨水比极低）。
  // 做法：把 |change| 排序取 P95 作为轴范围，超出者画成贴顶的三角标记 +
  // title 标注真实值 —— 既保留离群点的存在感，又让主体数据可读。
  const absVals = [];
  series.forEach(sr => (sr.daily || []).forEach(d => {
    if (!d || typeof d.change !== 'number') return;
    if (!days.includes(d.day)) return;
    absVals.push(Math.abs(d.change));
  }));
  if (absVals.length >= 8) {
    absVals.sort((a, b) => a - b);
    const p95 = absVals[Math.floor(absVals.length * 0.95)];
    // 只用 P95 收窄「明显比主体大一个量级」的离群点；不无条件裁剪，
    // 否则数据本身就在高位时会被误裁。判据：极值 > P95 的 3 倍才启用。
    const curMax = Math.max(Math.abs(hi), Math.abs(lo));
    if (p95 > 0 && curMax > p95 * 3) {
      hi = Math.min(hi, p95 * 1.12);
      lo = Math.max(lo, -p95 * 1.12);
    }
  }

  // 上下独立缩放 + 各留 12% 余量（不再强制对称）。
  // 为什么：强制对称（hi=lo=-span）在"几乎只涨"的数据上会把下半区留成
  // 5 倍空白（实测 +1998/-393 → 轴 ±1998），视觉上又空又怪，且正柱贴顶。
  // 独立缩放让柱高比例真实反映数值比例。
  // 边界断言（§十：不得产出物理上不可能的值）：日变化可正可负，故只在
  // 该侧确有数据时才外扩；两侧都无数据时兜底 ±1 避免除零。
  if (hi > 0) hi *= 1.12;
  if (lo < 0) lo *= 1.12;
  // 单侧有数据时，给另一侧留一点呼吸空间，否则零轴贴边、柱子像被裁掉。
  if (hi > 0 && lo === 0) lo = -Math.max(1, hi * 0.15);
  if (lo < 0 && hi === 0) hi = Math.max(1, -lo * 0.15);
  if (hi === 0 && lo === 0) { hi = 1; lo = -1; }

  // 坐标系 1:1（同余额折线，见 measureWidth 注释）。
  const W = measureWidth(host), H = 180, PL = 56, PR = 12, PT = 14, PB = 34;
  const iw = W - PL - PR, ih = H - PT - PB;
  const Y = v => PT + ih - ih * ((v - lo) / (hi - lo));
  const zeroY = Y(0);

  const nAcc = Math.max(1, series.length);
  const groupW = iw / days.length;
  const bw = Math.max(2, Math.min(14, (groupW - 8 - Math.max(0, nAcc - 1)) / nAcc));

  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" preserveAspectRatio="none" role="img">';
  // 网格（4 档）+ 零轴加粗
  for (let i = 0; i <= 4; i++) {
    const v = lo + (hi - lo) * i / 4;
    const y = Y(v);
    const isZero = Math.abs(v) < Math.max(hi, -lo) / 8;
    out += '<line class="' + (isZero ? 'ax' : 'gl') + '" x1="' + PL + '" y1="' + y.toFixed(1) +
      '" x2="' + (W - PR) + '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) + '" text-anchor="end">' +
      (v > 0 ? '+' : '') + fmtNum(Math.round(v)) + '</text>';
  }
  // 色板序号只按健康系列推进，与折线同一口径（见 bhColorOf 注释）——
  // 否则同一账号在两张图上颜色不同。
  const barColor = new Map();
  let barLive = 0;
  series.forEach(s => {
    const dead = bhIsDead(s);
    barColor.set(s.uid, bhColorOf(s.uid, dead ? 0 : barLive++, dead));
  });
  // 每日一组柱
  days.forEach((day, di) => {
    const gx = PL + di * groupW;
    series.forEach((s, si) => {
      const v = (map.get(s.uid) || {})[day];
      if (v === undefined) return;
      const color = barColor.get(s.uid) || 'var(--ink-3)';
      // 组内柱之间留 1px 缝：无缝隙时相邻两柱会被知觉成一个整体
      // （格式塔共边界效应），看不出"两根独立的柱"。
      const gap = nAcc > 1 ? 1 : 0;
      const x = gx + (groupW - (bw * nAcc + gap * (nAcc - 1))) / 2 + si * (bw + gap);
      const y0 = Math.min(zeroY, Y(v)), h = Math.max(1, Math.abs(Y(v) - zeroY));
      const incomplete = fullMap.get(s.uid + '|' + day);
      // <title> 必须挂在柱子自己身上：作为 <svg> 根的直接子节点时浏览器把它当整图
      // 说明，于是**所有柱子共用第一条**（issue #289；token 图同理，见 renderUsageChart）。
      const tip = '<title>' + esc(remarkText(s.uid, s.name || s.uid.slice(0, 8))) + '  ' + esc(day) + '\n' +
        (v > 0 ? '+' : '') + fmtNum(v) + (incomplete ? '\n⚠️ 该日采样不完整（当天未结束或中途启用）' : '') + '</title>';
      // 零值画一条中性底痕（与 buka 规范一致：0 值也要可见）
      if (v === 0) {
        out += '<rect x="' + x.toFixed(1) + '" y="' + (zeroY - 1).toFixed(1) + '" width="' + bw.toFixed(1) +
          '" height="2" fill="var(--line)" rx="1">' + tip + '</rect>';
      } else {
        // 离群点（超出裁剪后的轴范围）：柱子贴边 + 顶部三角标记，
        // 让读者一眼看出「这根比轴还高」，而不是误以为它只有这么高。
        const clippedHi = v > hi, clippedLo = v < lo;
        out += '<rect x="' + x.toFixed(1) + '" y="' + y0.toFixed(1) + '" width="' + bw.toFixed(1) +
          '" height="' + h.toFixed(1) + '" fill="' + (v > 0 ? 'var(--ok)' : 'var(--bad)') + '"' +
          (incomplete ? ' opacity=".38" stroke="' + color + '" stroke-width="1" stroke-dasharray="2 2"' : '') +
          ' rx="1.5">' + tip + '</rect>';
        if (clippedHi || clippedLo) {
          const ty = clippedHi ? PT : PT + ih;
          out += '<path d="M' + (x + bw / 2).toFixed(1) + ' ' + (clippedHi ? ty : ty - 5).toFixed(1) +
            ' l-3.5 ' + (clippedHi ? 5 : -5) + ' h7 z" fill="var(--ink-2)" opacity=".9">' +
            '<title>超出纵轴范围（已裁剪），实际 ' + (v > 0 ? '+' : '') + fmtNum(v) + '</title></path>';
        }
      }
    });
    // x 轴日期标签（稀疏）
    // 与上方「积分水位」图同一口径（天数 / 3 + 1，夹在 2~10 之间），保证可纵向对照。
    const every = Math.max(1, Math.ceil(days.length / Math.max(2, Math.min(10, Math.ceil(days.length / 3) + 1))));
    if (di % every === 0) {
      out += '<text class="tk" x="' + (gx + groupW / 2).toFixed(1) + '" y="' + (H - 12) +
        '" text-anchor="middle">' + esc(day.slice(5)) + '</text>';
    }
  });
  out += '</svg>';
  host.innerHTML = out;

  // 图例：柱色表示**涨跌**（绿=净增、红=净减），不表示账号——账号由组内
  // 左→右的位置区分（与下方表格行序一致）。故这里只说明颜色语义，
  // 再按位置列出账号顺序，避免"颜色=账号"的错误暗示。
  const lg = $('bhDailyLegend');
  if (lg) lg.innerHTML =
    '<span class="lg-key"><i class="sw" style="background:var(--ok)"></i>净增</span>' +
    '<span class="lg-key"><i class="sw" style="background:var(--bad)"></i>净减</span>' +
    '<span class="lg-sep"></span>' +
    '<span class="lg-order">组内左→右：' +
    series.map((s, i) => (i + 1) + '. ' + remarkName(s.uid, esc(s.name || s.uid.slice(0, 8)))).join('　') +
    '</span>';
}
globalThis.renderDailyBars = renderDailyBars; /* wb-export */
/* 取某账号的「今日/昨日」变化（用于表格列）。 */
function dayChangeOf(s, which) {
  const d = s.daily || [];
  if (!d.length) return null;
  if (which === 'today') return d[d.length - 1];
  return d.length >= 2 ? d[d.length - 2] : null;
}
globalThis.dayChangeOf = dayChangeOf; /* wb-export */
function fmtChange(v, full) {
  if (v === null || v === undefined) return '—';
  const txt = (v > 0 ? '+' : '') + fmtNum(v);
  const color = v > 0 ? 'var(--ok)' : v < 0 ? 'var(--bad)' : 'inherit';
  // 不完整日用虚线底 + 提示，避免与完整日直接比较
  return '<span style="color:' + color + (full ? '' : '; opacity:.6') + '"' +
    (full ? '' : ' title="该日采样不完整（当天未结束或中途启用），不宜与完整日直接比较"') + '>' + txt + '</span>';
}
globalThis.fmtChange = fmtChange; /* wb-export */
/* monthFlowOf 取某账号**当月**的消耗/到账合计，以及这份合计是否覆盖了整月。
   返回 { consumed, gained, covered, firstDay, today }：
     - consumed/gained：本月已发生部分的下界估计（口径同 Daily，相邻采样差值累加）；
     - covered=false 表示 s.daily 里没有当月 1 号及更早的点 → 窗口没覆盖整月，
       此时数值只是「窗口内那几天」的和，必须淡化并标注，否则会被当成整月值；
     - firstDay 是当月最早有数据的那天，用于标题说明到底从哪天算起。

   为什么不做「全年」：balance 折叠成日粒度后每账号每天只剩 1 个点，虽然
   折叠时已把当日流量写在点上（Point.Consumed/Gained），但 30 天窗口以外的
   日仍受 dayKeep 约束，且 balance_history 的 days 被钳在 30（panel.go）。
   超出窗口的月份这里拿不到数据，故只算本月、且显式标注覆盖范围。 */
function monthFlowOf(s, now) {
  const d = s.daily || [];
  const today = new Date(now || Date.now());
  const ym = today.getFullYear() + '-' + String(today.getMonth() + 1).padStart(2, '0');
  const firstOfMonth = ym + '-01';
  let consumed = 0, gained = 0, n = 0, firstDay = null;
  d.forEach(x => {
    if (!x || typeof x.day !== 'string' || x.day.slice(0, 7) !== ym) return;
    if (typeof x.consumed === 'number') consumed += x.consumed;
    if (typeof x.gained === 'number') gained += x.gained;
    n++;
    if (!firstDay || x.day < firstDay) firstDay = x.day;
  });
  return {
    consumed: consumed,
    gained: gained,
    covered: !!firstDay && firstDay <= firstOfMonth,
    firstDay: firstDay,
    days: n,
  };
}
globalThis.monthFlowOf = monthFlowOf; /* wb-export */
/* fmtFlow 渲染「消耗/到账」这类恒非负的流量值。
   与 fmtChange 的区别：这些量不表示方向（消耗恒 >=0），故不用涨跌色，
   用中性色 + 弱化不完整日。0 显示为 "–"（无变化比 "0" 更易扫读）。 */
/* fmtFlow 渲染「消耗/到账」单个数值（今日或本月的一行）。
   「无数据」与「零」必须用**不同符号**（§十一 口径标注）。

   事故：原先零值用 en-dash「–」(U+2013)、无数据用 em-dash「—」(U+2014) ——
   两者都是一条横线，12px 下仅差 6px 宽，扫视时无法区分（用户看到「今日消耗 –」
   以为是"没数据"，实际是当天消耗 0）。故：零值显式写 0（灰化），无数据才「—」。
   dim=true 表示该数口径受限（不完整日 / 本月未覆盖整月），淡化 + title 说明。 */
function fmtFlow(v, dim, dimTitle) {
  if (v === null || v === undefined) return '<span class="fl-na">—</span>';
  const n = Number(v);
  if (!n) {
    return '<span class="fl-zero" title="' + (dim ? esc(dimTitle || "该日采样不完整") :
      "该区间无消耗记录（余额未下降过）") + '">0</span>';
  }
  return '<span class="fl-v' + (dim ? ' fl-dim' : '') + '"' +
    (dim ? ' title="' + esc(dimTitle || "该区间采样不完整，为下界估计") + '"' : '') + '>' +
    fmtNum(n) + '</span>';
}
globalThis.fmtFlow = fmtFlow; /* wb-export */
/* fmtFlowCell 把「今日 / 本月」两行合成一个单元格（方案 A：不增列）。
   上行 = 今日（完整度口径同「今日」列），下行 = 本月。
   本月行有两种受限情形，都必须标注而不是静默给数字：
     - 窗口未覆盖整月（monthFlowOf().covered === false）→ 淡化 + 说明起算日；
     - bhWindow 选了「近 24 小时」→ 本月合计几乎等于今日，等于没意义，直接说明。 */
function fmtFlowCell(today, month, key, winDays) {
  const t = fmtFlow(today && today[key], !!today && !today.full,
    '该日采样不完整（当天未结束或中途启用），消耗/到账均为下界估计');
  let m;
  if (!month || !month.days) {
    m = fmtFlow(null); // 本月无任何采样
  } else if (Number(winDays) < 28) {
    // 窗口短于 28 天时「本月」必然不含全月，数字虽真但会误导 —— 只标下标不显示值。
    m = '<span class="fl-na" title="当前窗口不足以覆盖整月，切到「近 30 天」才可看本月值">—</span>';
  } else if (!month.covered) {
    m = fmtFlow(month[key], true,
      '窗口只覆盖本月 ' + String(month.firstDay || '').slice(5) + ' 起，本月值为该区间之和（下界）');
  } else {
    m = fmtFlow(month[key], false);
  }
  return '<td class="num fl" title="上行 今日 / 下行 本月">' +
    '<span class="fl-row">' + t + '</span>' +
    '<span class="fl-row fl-sub">' + m + '</span></td>';
}
globalThis.fmtFlowCell = fmtFlowCell; /* wb-export */
function bhCard(k, v, tone) {
  return '<div class="st"><span class="k">' + esc(k) + '</span><span class="v' +
    (tone ? ' ' + tone : '') + '">' + esc(v) + '</span></div>';
}
globalThis.bhCard = bhCard; /* wb-export */
/* renderRealmSeg 画域切换分段控件。只列出**有数据的域**（避免点了空白页），
   并在按钮上标明账号数，让"这个域有几个号"一眼可见。 */
function renderRealmSeg(all) {
  const seg = $('bhRealmSeg');
  if (!seg) return;
  const count = {};
  all.forEach(s => { const r = realmOf(s); count[r] = (count[r] || 0) + 1; });
  const items = BH_REALMS.filter(r => count[r.key]).concat(
    count.other ? [{ key: 'other', label: '其他' }] : []);
  if (!items.length) { seg.innerHTML = ''; return; }
  seg.innerHTML = items.map(r =>
    '<button type="button" aria-pressed="' + (r.key === bhRealm ? 'true' : 'false') + '" data-realm="' + esc(r.key) + '">' +
    esc(r.label) + ' · ' + count[r.key] + '</button>').join('');
  Array.prototype.forEach.call(seg.querySelectorAll('button'), function (b) {
    b.onclick = function () {
      bhRealm = b.getAttribute('data-realm');
      try { localStorage.setItem('bhRealm', bhRealm); } catch (e) { /* 隐私模式：忽略 */ }
      loadBalance();
    };
  });
}
globalThis.renderRealmSeg = renderRealmSeg; /* wb-export */
/* renderBalanceFoot 画「按账号」表的合计行（**域内小计**）。
   口径纪律（§十：不得产出语义错误的数）：
     - 当前 / 净变化 / 今日 / 昨日 / 采样点 —— 可加，给出合计；
     - 最低 / 最高 —— **不可加**！各账号的低谷/高峰不在同一时刻，
       Σ最低 没有任何物理含义（会得出一个从未存在过的水位），故填 "—"。
   不做跨域总计：cn 与 global 的积分不同源、不可互换（见 BH_REALMS）。 */
function renderBalanceFoot(rows, now, winDays) {
  const host = $('bhAccFoot');
  if (!host) return;
  if (!rows.length) { host.innerHTML = ''; return; }
  // 合计行的本月口径与明细行必须**同源**（同一个 now、同一个窗口），
  // 否则行与合计会在"覆盖了几天"上打架。
  const footNow = now, footDays = winDays;
  let cur = 0, chg = 0, pts = 0;
  let todaySum = 0, todayHas = false, ydaySum = 0, ydayHas = false;
  let consSum = 0, consHas = false, gainSum = 0, gainHas = false;
  // 本月合计：逐账号求和（同域绝对量可加），覆盖范围按「是否所有账号都覆盖整月」
  // 取严 —— 只要有一个账号的本月不全，合计就不全，不能当成整月值展示。
  let mcSum = 0, mgSum = 0, mHas = false, mCovered = true, mFirstDay = null;
  rows.forEach(s => {
    cur += Number(s.current || 0);
    chg += Number(s.change || 0);
    pts += (s.points || []).length;
    const t = dayChangeOf(s, 'today'), y = dayChangeOf(s, 'yesterday');
    if (t && typeof t.change === 'number') { todaySum += t.change; todayHas = true; }
    if (y && typeof y.change === 'number') { ydaySum += y.change; ydayHas = true; }
    // 消耗/到账可跨账号相加（都是同域的绝对量），但**同为下界估计**
    if (t && typeof t.consumed === 'number') { consSum += t.consumed; consHas = true; }
    if (t && typeof t.gained === 'number') { gainSum += t.gained; gainHas = true; }
    const mo = monthFlowOf(s, footNow);
    if (mo.days) {
      mHas = true;
      mcSum += mo.consumed;
      mgSum += mo.gained;
      if (!mo.covered) mCovered = false;
      if (mo.firstDay && (!mFirstDay || mo.firstDay < mFirstDay)) mFirstDay = mo.firstDay;
    }
  });
  const num = (v, has) => has
    ? '<td class="num" style="color:' + (v > 0 ? 'var(--ok)' : v < 0 ? 'var(--bad)' : 'inherit') + '">' +
      (v > 0 ? '+' : '') + fmtNum(v) + '</td>'
    : '<td class="num na">—</td>';
  // 可用账号数：该域内**当前真正能干活**的账号（未禁用且未暂停）。
  // 为什么放在合计行：「合计余额」是历史水位之和，可能包含已死号的残留 ——
  // 只看余额会高估可用资源，必须并排给出「这些钱有几个号在扛」。
  let usable = 0;
  rows.forEach(s => {
    const a = acctStateOf(s.uid);
    if (!a) { usable += 1; return; } // 无状态记录：按可用计（不无端扣减）
    if (!a.disabled && !a.paused) usable += 1;
  });
  host.innerHTML = '<tr>' +
    '<td class="mark" aria-hidden="true"></td>' +
    '<td>合计（' + esc(realmLabel(bhRealm)) + '）' +
      '<span class="hint" style="margin-left:8px;color:var(--ink-3)">可用 ' + usable + '/' + rows.length + '</span>' +
    '</td>' +
    '<td class="num">' + fmtNum(cur) + '</td>' +
    // 最低/最高不求和——见函数头注释
    '<td class="num na" title="各账号低谷不在同一时刻，不可相加">—</td>' +
    '<td class="num na" title="各账号高峰不在同一时刻，不可相加">—</td>' +
    '<td class="num" style="color:' + (chg > 0 ? 'var(--ok)' : chg < 0 ? 'var(--bad)' : 'inherit') + '">' +
      (chg > 0 ? '+' : '') + fmtNum(chg) + '</td>' +
    num(todaySum, todayHas) + num(ydaySum, ydayHas) +
    fmtFlowCell({ consumed: consSum, gained: gainSum, full: true }, { consumed: mcSum, gained: mgSum, days: mHas ? 1 : 0, covered: mCovered, firstDay: mFirstDay }, 'consumed', footDays) +
    fmtFlowCell({ consumed: consSum, gained: gainSum, full: true }, { consumed: mcSum, gained: mgSum, days: mHas ? 1 : 0, covered: mCovered, firstDay: mFirstDay }, 'gained', footDays) +
    '<td class="num">' + fmtNum(pts) + '</td>' +
    '</tr>';
}
globalThis.renderBalanceFoot = renderBalanceFoot; /* wb-export */
async function loadBalance() {
  const host = $('bhChart');
  const days = Number(($('bhWindow') || {}).value || 30);
  try {
    const d = await api('balance_history?days=' + days);
    const all = d.series || [];
    // 首次进入（或记忆的域已无数据）时确定默认域；之后保持用户的显式选择。
    if (bhRealm === null || !all.some(s => realmOf(s) === bhRealm)) {
      bhRealm = pickRealm(all);
    }
    renderRealmSeg(all);
    // 失效账号（禁用）**不参与统计**，但保留记录单独列出。
    //
    // 为什么分开：禁用号的余额是历史残留（人已不能干活），混进「当前合计 / 净变化 /
    // 消耗到账」会把死钱算成活钱，运维据此判断容量必然高估。但历史曲线本身有诊断
    // 价值（能看出「哪天开始不更新」），所以不是删掉，而是移出统计区单独陈列。
    // 暂停号不受影响：它照常保号、余额仍会更新，只是暂不接流量。
    const inRealm = filterRealm(all, bhRealm);
    const isDead = s => { const a = acctStateOf(s.uid); return !!(a && a.disabled); };
    const rows = inRealm.filter(s => !isDead(s));
    const deadRows = inRealm.filter(isDead);
    renderBalanceChart(inRealm);  // 折线画全部：失效号用灰线保留历史轨迹（表格才做统计剔除）
    renderDailyBars(inRealm);    // 同上：柱子也画全，灰线/灰柱表示已失效
    // 分域小计：同域内可加（语义成立）；**不做跨域总计**——cn 与 global 的
    // 积分不同源、不可互换，相加得出的数没有意义（见 BH_REALMS 注释）。
    let total = 0, delta = 0;
    rows.forEach(s => { total += Number(s.current || 0); delta += Number(s.change || 0); });
    // 可用账号数：未禁用且未暂停（口径与合计行一致，两处必须同源）。
    let usableCount = 0;
    rows.forEach(s => {
      const a = acctStateOf(s.uid);
      if (!a || (!a.disabled && !a.paused)) usableCount += 1;
    });
    const st = $('bhStats');
    if (st) st.innerHTML =
      bhCard('账号', String(rows.length)) +
      // 可用数单列：合计余额可能包含已死号的残留，必须并排看「几个号在扛这些分」。
      bhCard('可用', String(usableCount) + '/' + String(rows.length), usableCount < rows.length ? 'bad' : '') +
      bhCard('当前合计', fmtNum(total)) +
      bhCard('窗口净变化', (delta > 0 ? '+' : '') + fmtNum(delta), delta > 0 ? 'ok' : delta < 0 ? 'bad' : '') +
      bhCard('采样点数', fmtNum(rows.reduce((a, s) => a + (s.points || []).length, 0)));
    const tb = $('bhAccBody');
    const renderRow = (s, i, dead) =>
      '<tr' + (dead ? ' class="bh-dead"' : '') + '><td class="mark"><i class="dot" style="background:' + bhColorOf(s.uid, i, dead) + '"></i></td>' +
      (() => {
        const a = acctStateOf(s.uid);
        // 账号已禁用/暂停：名字后加小标签。曲线仍展示（历史数据有意义），
        // 但要让读者知道「之后不再更新」的原因，否则会把断更误读成没在用。
        const mark = !a ? ''
          : a.disabled ? '<span class="tag bad" style="margin-left:6px">' + esc(disabledKind(a.reason).label) + '</span>'
          : a.paused ? '<span class="tag warn" style="margin-left:6px">暂停选号</span>'
          : '';
        const nm = s.name || s.uid.slice(0, 8);
        const tip = a && a.reason ? remarkText(s.uid, nm) + ' · ' + a.reason : remarkText(s.uid, nm);
        return '<td title="' + esc(tip) + '">' + remarkName(s.uid, esc(nm)) + mark + '</td>';
      })() +
      '<td class="num">' + fmtNum(s.current) + '</td>' +
      '<td class="num">' + fmtNum(s.min) + '</td>' +
      '<td class="num">' + fmtNum(s.max) + '</td>' +
      '<td class="num" style="color:' + (s.change > 0 ? 'var(--ok)' : s.change < 0 ? 'var(--bad)' : 'inherit') + '">' +
        (s.change > 0 ? '+' : '') + fmtNum(s.change) + '</td>' +
      (function () {
        const t = dayChangeOf(s, 'today'), y = dayChangeOf(s, 'yesterday');
        // 本月口径：与窗口脱钩判定覆盖范围（见 monthFlowOf 注释）
        const mo = monthFlowOf(s, d.now);
        return '<td class="num">' + fmtChange(t && t.change, t && t.full) + '</td>' +
               '<td class="num">' + fmtChange(y && y.change, y && y.full) + '</td>' +
               // 消耗/到账：上行今日、下行本月（方案 A，不增列）
               fmtFlowCell(t, mo, 'consumed', days) +
               fmtFlowCell(t, mo, 'gained', days);
      })() +
      '<td class="num">' + (s.points || []).length + '</td></tr>';

    const deadHtml = deadRows.length
      ? '<tr class="bh-sep"><td colspan="11">已失效 ' + deadRows.length + ' 个（不计入上方统计，仅保留历史记录）</td></tr>' +
        deadRows.map((s, i) => renderRow(s, rows.length + i, true)).join('')
      : '';
    const liveHtml = rows.map((s, i) => renderRow(s, i, false)).join('');
    if (tb) tb.innerHTML = (rows.length + deadRows.length) ? (liveHtml + deadHtml)
      : '<tr><td colspan="11"><div class="empty"><div class="big">该域暂无采样</div>' +
        '切到其他域，或等待下一次余额刷新</div></td></tr>';
    renderBalanceFoot(rows, d.now, days);
    const note = $('bhNote');
    if (note) note.textContent = '更新于 ' + new Date(d.now).toLocaleTimeString('zh-CN', { hour12: false });
  } catch (e) {
    if (host) host.innerHTML = '<div class="us-empty">读取余额趋势失败：' + esc(e.message) + '</div>';
  }
}
globalThis.loadBalance = loadBalance; /* wb-export */
/* 窗口选择与「刷新」自己没有事件：切换视图才会重跑 loadBalance，
   改了窗口或点刷新都没反应，控件形同摆设（issue #186）。 */
if ($('bhWindow')) $('bhWindow').onchange = loadBalance;
if ($('btnBalHist')) $('btnBalHist').onclick = loadBalance;