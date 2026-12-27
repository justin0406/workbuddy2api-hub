/* proxies.js — 代理池：代理列表与编辑、账号行代理选择
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
const PROXY_STATES = { pending: ['warn', '待检测'], healthy: ['ok', '可用'], unhealthy: ['bad', '自动禁用'], disabled: ['bad', '手动禁用'] };
// proxyExitText 出口画像的一行描述（IP · 国家 地区 城市 住宅/机房 · ISP）。空画像返回空串。
function proxyExitText(p) {
  const e = p && p.exit;
  if (!e || !e.ip) return '';
  const kind = ({ residential: '住宅', datacenter: '机房' })[e.ip_type] || '';
  const where = [e.country, e.region, e.city].filter(Boolean).join(' ');
  return ['出口 ' + e.ip, [where, kind].filter(Boolean).join(' '), e.isp || ''].filter(Boolean).join(' · ');
}
// 出口画像推导的地区分组键/显示名（后端 View 的 region_key/region_label）。
function proxyRegionKey(p) { return (p && p.region_key) || ''; }
function proxyRegionLabel(p) { return (p && p.region_label) || '未知地区'; }
function proxyPerProxyCap() {
  const n = Number(proxyData?.health?.max_bindings_per_proxy || 0);
  return Number.isFinite(n) && n > 0 ? n : 0;
}
// 可用于自动分配的节点：启用且未被判不健康（待检测也算，刚导入/重启时还没探测完）。
function proxyUsable(p) { return !!p && p.enabled && p.status !== 'unhealthy'; }
function proxyGroups(list) {
  const map = new Map();
  for (const p of (list || [])) {
    const key = proxyRegionKey(p);
    let g = map.get(key);
    if (!g) { g = { key, label: proxyRegionLabel(p), proxies: [] }; map.set(key, g); }
    g.proxies.push(p);
  }
  return [...map.values()].sort((a, b) => {
    if (!!a.key !== !!b.key) return a.key ? -1 : 1;  // 未知地区排最后
    return a.label.localeCompare(b.label, 'zh-Hans-CN');
  });
}
function proxyGroupFreeCount(g, cap) {
  return g.proxies.filter(p => proxyUsable(p) && (!cap || Number(p.bound_count || 0) < cap)).length;
}
// proxyChoiceOptionsHtml 按地区分组的 <optgroup> 选项；regionAuto=false 时不生成
// 「固定地区」（realm 默认出口只支持随机/直连/指定节点）。
function proxyChoiceOptionsHtml(list, regionAuto = true) {
  const groups = proxyGroups(list), cap = proxyPerProxyCap();
  const auto = regionAuto ? groups.filter(g => g.key && proxyGroupFreeCount(g, cap) > 0).map(g =>
    '<option value="region:' + esc(g.key) + '">固定地区 · ' + esc(g.label + '（' + proxyGroupFreeCount(g, cap) + ' 个可分配）') + '</option>').join('') : '';
  return (auto ? '<optgroup label="固定地区（地区内自动切换）">' + auto + '</optgroup>' : '') +
    groups.map(g => '<optgroup label="' + esc('代理 · ' + g.label) + '">' +
      g.proxies.map(p => '<option value="' + esc(p.id) + '">' + esc(proxyChoiceLabel(p)) + '</option>').join('') + '</optgroup>').join('');
}
// proxyChoiceLabel 下拉选项文案：名称 · 状态 · 出口信息（有画像时带上 IP，方便按出口选）。
function proxyChoiceLabel(p) {
  const st = PROXY_STATES[p.status]?.[1] || p.status;
  const ex = proxyExitText(p);
  const region = p.region_key ? p.region_label : '';
  return p.name + (region ? ' · ' + region : '') + ' · ' + st + (ex ? ' · ' + ex : '');
}
// fillAddProxyOptions 填充「添加账号」弹窗的出口下拉。只列启用中的节点；
// 缺省保留「自动选择」，手动选直连/节点后登录与落盘后的固定绑定都走同一条出口。
function fillAddProxyOptions() {
  const sel = $('addProxy');
  if (!sel) return;
  const cur = sel.value || 'auto';
  const list = (Array.isArray(proxyData && proxyData.proxies) ? proxyData.proxies : []).filter(p => p.enabled);
  sel.innerHTML = '<option value="auto">自动选择（随机可用代理）</option><option value="direct">直连</option>' +
    proxyChoiceOptionsHtml(list);
  sel.value = [...sel.options].some(o => o.value === cur) ? cur : 'auto';
}
function accountProxyHTML(uid) {
  // overview 的紧凑 account_proxy 是绑定状态的最新来源（全量 proxyData 可能已过期）。
  const meta = (typeof accountProxyMeta !== 'undefined' && accountProxyMeta && accountProxyMeta[uid]) || null;
  if (!proxyData) {
    // 全量代理池尚未拉取时也能渲染账号行的当前绑定；
    // 聚焦下拉时 populateProxySelect 会懒加载 /panel/api/proxies 补齐全部选项。
    if (!meta) return '';
    const mode = meta.mode || 'random';
    let opts = '<option value="random"' + (mode === 'random' ? ' selected' : '') + '>默认随机</option>' +
      '<option value="direct"' + (mode === 'direct' ? ' selected' : '') + '>直连</option>';
    if (mode === 'region') {
      const key = meta.region || '';
      opts += '<option selected value="region:' + esc(key) + '">' + esc('固定地区 · ' + (meta.region_label || key || '未知地区')) + '</option>';
    } else if (mode === 'fixed') {
      opts += '<option selected value="' + esc(meta.proxy_id || '') + '">' + esc(meta.label || meta.proxy_id || '指定节点') + (meta.auto ? ' · 自动分配' : '') + '</option>';
    }
    return '<div class="account-proxy"><select aria-label="账号代理" data-proxy-uid="' + esc(uid) + '">' + opts + '</select></div>';
  }
  const list = Array.isArray(proxyData.proxies) ? proxyData.proxies : [];
  const binding = meta
    ? { mode: meta.mode, proxy_id: meta.proxy_id, region: meta.region, auto: meta.auto }
    : (proxyData.bindings?.[uid] || { mode: 'random' });
  if (!list.length && (!binding.mode || binding.mode === 'random')) return '';
  const selected = binding.mode === 'fixed' ? list.find(p => p.id === binding.proxy_id) : null;
  const current = binding.proxy_id ? list.find(p => p.id === binding.proxy_id) : null;
  const regionKey = binding.mode === 'region' ? (binding.region || '') : '';
  const regionGroup = regionKey ? proxyGroups(list).find(g => g.key === regionKey) : null;
  const regionLabel = regionGroup ? regionGroup.label : (regionKey || '未知地区');
  return '<div class="account-proxy"><select aria-label="账号代理" data-proxy-uid="' + esc(uid) + '">' +
    '<option value="random"' + (binding.mode === 'random' ? ' selected' : '') + '>默认随机</option>' +
    '<option value="direct"' + (binding.mode === 'direct' ? ' selected' : '') + '>直连</option>' +
    (regionKey ? '<option selected value="region:' + esc(regionKey) + '">' + esc('固定地区 · ' + regionLabel + (current ? ' · 当前 ' + current.name : '')) + '</option>' : '') +
    (selected ? '<option selected value="' + esc(selected.id) + '">' + esc(proxyChoiceLabel(selected) + (binding.auto ? ' · 自动分配' : '')) + '</option>' : '') +
    '</select>' +
    (binding.mode === 'fixed' && (!selected || selected.status !== 'healthy' || !selected.enabled) ? '<span class="proxy-binding-error">绑定代理不可用</span>' : '') +
    (binding.mode === 'region' && (!current || current.status === 'unhealthy' || !current.enabled) ? '<span class="proxy-binding-error">' + esc(current ? '当前节点不可用，地区内自动切换中' : '地区内暂无可用代理') + '</span>' : '') +
    '</div>';
}

async function populateProxySelect(select) {
  if (!proxyData) {
    try { proxyData = await api('proxies'); } catch (e) { return; }
    if (!proxyData) return;
  }
  const current = select.value;
  select.innerHTML = '<option value="random">默认随机</option><option value="direct">直连</option>' +
    proxyChoiceOptionsHtml(proxyData.proxies || []);
  if (current.startsWith('region:') && ![...select.options].some(o => o.value === current)) {
    const key = current.slice(7);
    const g = proxyGroups(proxyData.proxies || []).find(x => x.key === key);
    const opt = document.createElement('option');
    opt.value = current;
    opt.textContent = '固定地区 · ' + (g ? g.label : key) + '（当前绑定）';
    select.insertBefore(opt, select.options[2] || null);
  }
  select.value = [...select.options].some(o => o.value === current) ? current : 'random';
}
globalThis.PROXY_STATES = PROXY_STATES; /* wb-export */
globalThis.proxyExitText = proxyExitText; /* wb-export */
globalThis.proxyRegionKey = proxyRegionKey; /* wb-export */
globalThis.proxyRegionLabel = proxyRegionLabel; /* wb-export */
globalThis.proxyPerProxyCap = proxyPerProxyCap; /* wb-export */
globalThis.proxyUsable = proxyUsable; /* wb-export */
globalThis.proxyGroups = proxyGroups; /* wb-export */
globalThis.proxyGroupFreeCount = proxyGroupFreeCount; /* wb-export */
globalThis.proxyChoiceOptionsHtml = proxyChoiceOptionsHtml; /* wb-export */
globalThis.proxyChoiceLabel = proxyChoiceLabel; /* wb-export */
globalThis.fillAddProxyOptions = fillAddProxyOptions; /* wb-export */
globalThis.accountProxyHTML = accountProxyHTML; /* wb-export */
globalThis.populateProxySelect = populateProxySelect; /* wb-export */
$('accBody').addEventListener('focusin', ev => {
  if (ev.target.matches('[data-proxy-uid]')) populateProxySelect(ev.target);
});
$('accBody').addEventListener('change', async ev => {
  const select = ev.target;
  if (!select.matches('[data-proxy-uid]')) return;
  const uid = select.dataset.proxyUid, value = select.value;
  const hadFocus = document.activeElement === select;
  select.disabled = true;
  try {
    const body = value === 'random' || value === 'direct' ? { mode: value }
      : value.startsWith('region:') ? { mode: 'region', region: value.slice(7) }
      : { mode: 'fixed', proxy_id: value };
    await api('accounts/' + encodeURIComponent(uid) + '/proxy', { method: 'PUT', body: JSON.stringify(body) });
    toast(value.startsWith('region:') ? '已固定到地区代理组' : '账号代理已保存', 'ok');
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally {
    select.disabled = false;
    const restoreFocus = hadFocus && (document.activeElement === select || document.activeElement === document.body);
    if (restoreFocus) select.blur();
    await loadOverview(true);
    if (restoreFocus) {
      [...$('accBody').querySelectorAll('[data-proxy-uid]')].find(el => el.dataset.proxyUid === uid)?.focus();
    }
  }
});

function proxyIcon(name) {
  const paths = {
    check: '<path d="M22 12h-4l-3 9L9 3l-3 9H2"/>',
    edit: '<path d="m16 3 5 5M4 20l4-1L21 6a2.1 2.1 0 0 0-3-3L5 16z"/>',
    remove: '<path d="M3 6h18M9 6V4h6v2M5 6l1 14h12l1-14M10 10v6M14 10v6"/>',
  };
  return '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">' + paths[name] + '</svg>';
}
globalThis.proxyIcon = proxyIcon; /* wb-export */
function renderProxies() {
  if (!proxyData) return;
  const list = proxyData.proxies || [];
  const groups = proxyGroups(list);
  const groupByKey = new Map(groups.map(g => [g.key, g]));
  const filter = $('proxyRegionFilter');
  if (filter) {
    filter.innerHTML = '<option value="">全部地区</option>' + groups.map(g =>
      '<option value="' + esc(g.key || '__unknown__') + '">' + esc(g.label + '（' + g.proxies.length + '）') + '</option>').join('');
    if (![...filter.options].some(o => o.value === proxyRegion)) proxyRegion = '';
    filter.value = proxyRegion;
  }
  const ordered = groups.flatMap(g => g.proxies);
  const visible = proxyRegion ? ordered.filter(p => proxyRegion === '__unknown__' ? !proxyRegionKey(p) : proxyRegionKey(p) === proxyRegion) : ordered;
  const pages = Math.max(1, Math.ceil(visible.length / 25));
  proxyPage = Math.max(1, Math.min(proxyPage, pages));
  const healthy = list.filter(p => p.status === 'healthy').length;
  $('proxySummary').textContent = list.length + ' 个代理 · ' + groups.length + ' 个地区 · ' + healthy + ' 个可用';
  $('proxyPage').textContent = proxyPage + ' / ' + pages;
  $('proxyPrev').disabled = proxyPage === 1;
  $('proxyNext').disabled = proxyPage === pages;
  $('proxyCheckAll').disabled = !list.length;
  const cap = proxyPerProxyCap();
  const rows = [];
  let lastKey = null;
  for (const p of visible.slice((proxyPage - 1) * 25, proxyPage * 25)) {
    const key = proxyRegionKey(p);
    if (key !== lastKey) {
      lastKey = key;
      const g = groupByKey.get(key) || { label: proxyRegionLabel(p), proxies: [p] };
      const usable = g.proxies.filter(x => proxyUsable(x) && x.status === 'healthy').length;
      const bound = g.proxies.reduce((sum, x) => sum + Number(x.bound_count || 0), 0);
      rows.push('<tr class="proxy-group-head"><td colspan="9"><b>' + esc(g.label) + '</b>' +
        '<span class="note">' + g.proxies.length + ' 个代理 · ' + usable + ' 个可用 · 已绑定 ' + bound + ' 个账号 · ' +
        (cap ? '每代理上限 ' + cap : '每代理不限') + '</span></td></tr>');
    }
    const [tone, text] = PROXY_STATES[p.status] || ['warn', p.status];
    const action = (type, label, disabled = false) => '<button class="icon ghost' + (type === 'remove' ? ' danger' : '') + '" data-proxy-action="' + type + '" data-id="' + esc(p.id) + '" title="' + esc(label) + '" aria-label="' + esc(label + ' ' + p.name) + '"' + (disabled ? ' disabled' : '') + '>' + proxyIcon(type) + '</button>';
    const exitText = proxyExitText(p);
    const exitTitle = p.exit ? [p.exit.country_code, p.exit.asn].filter(Boolean).join(' · ') : '';
    const exitNote = exitText
      ? '<div class="note"' + (exitTitle ? ' title="' + esc(exitTitle) + '"' : '') + '>' + esc(exitText) + '</div>'
      : '';
    const bound = Number(p.bound_count || 0);
    const capTag = cap && bound > cap ? ' <span class="tag bad">超上限</span>'
      : (cap && bound === cap ? ' <span class="tag warn">已满</span>' : '');
    rows.push('<tr><td class="proxy-name"><b>' + esc(p.name) + '</b><div class="note">' + esc(p.protocol.toUpperCase()) + '</div></td>' +
      '<td class="proxy-address">' + esc(p.url) + (p.password_set ? '<div class="note">已设置密码</div>' : '') + exitNote + '</td>' +
      '<td><span class="tag ' + tone + '">' + (p.checking ? '检测中' : esc(text)) + '</span></td>' +
      '<td class="num">' + (p.checked_at && !p.checked_at.startsWith('0001-') ? p.latency_ms + ' ms' : '—') + '</td>' +
      '<td class="note">' + (p.checked_at && !p.checked_at.startsWith('0001-') ? esc(fmtLocalDateTime(p.checked_at)) : '—') + '</td>' +
      '<td class="proxy-error">' + esc(p.last_error || '—') + '</td><td class="num">' + bound + capTag + '</td>' +
      '<td><input type="checkbox" data-proxy-toggle="' + esc(p.id) + '" aria-label="' + esc('启用 ' + p.name) + '"' + (p.enabled ? ' checked' : '') + '></td>' +
      '<td><div class="proxy-actions">' + action('check', '检测', p.checking) + action('edit', '编辑') + action('remove', p.bound_count ? '先解除账号绑定' : '删除', p.bound_count > 0) + '</div></td></tr>');
  }
  setHTML($('proxyBody'), rows.length ? rows.join('') : '<tr><td colspan="9"><div class="empty">' + (proxyRegion ? '该地区没有代理' : '代理池为空') + '</div></td></tr>');
  // realm 级默认出口（issue #39 P3）：选项集与账号行下拉同源。
  const realmOpts = '<option value="random">默认随机</option><option value="direct">直连</option>' +
    proxyChoiceOptionsHtml(list, false);
  for (const [id, realm] of [['proxyRealmCn', 'cn'], ['proxyRealmGlobal', 'global']]) {
    const sel = $(id);
    if (!sel) continue;
    const b = (proxyData.realms || {})[realm] || { mode: 'random' };
    const want = b.mode === 'fixed' ? b.proxy_id : b.mode;
    sel.innerHTML = realmOpts;
    sel.value = want;
    if (sel.value !== want) sel.value = 'random';  // 绑的代理已删 → 显示「默认随机」
  }
  if (!proxySettingsDirty) {
    const s = proxyData.health;
    $('proxyHealthURL').value = s.url;
    $('proxyInterval').value = s.interval_seconds;
    $('proxyTimeout').value = s.timeout_seconds;
    $('proxyFailures').value = s.failure_threshold;
    $('proxySuccesses').value = s.success_threshold;
    $('proxyMaxBindings').value = s.max_bindings_per_proxy || 0;
    $('proxyRebindMinutes').value = s.rebind_minutes || 0;
  }
}
globalThis.renderProxies = renderProxies; /* wb-export */
async function loadProxies(quiet = false) {
  if (proxyLoading) return;
  proxyLoading = true;
  try {
    proxyData = await api('proxies');
    renderProxies();
  } catch (e) {
    $('proxySummary').textContent = '读取失败：' + e.message;
    if (!quiet) toast(e.message, 'err');
  } finally { proxyLoading = false; }
}
globalThis.loadProxies = loadProxies; /* wb-export */
$('proxyAdd').onclick = () => {
  $('proxyImportPanel').open = true;
  $('proxyLines').focus();
};
if ($('proxyRegionFilter')) $('proxyRegionFilter').onchange = ev => {
  proxyRegion = ev.target.value;
  proxyPage = 1;
  renderProxies();
};
$('proxyPrev').onclick = () => { proxyPage--; renderProxies(); };
$('proxyNext').onclick = () => { proxyPage++; renderProxies(); };
$('proxyImport').onclick = async () => {
  const button = $('proxyImport'), lines = $('proxyLines').value;
  if (!lines.trim()) { $('proxyLines').focus(); return; }
  button.disabled = true;
  try {
    const data = await api('proxies', { method: 'POST', body: JSON.stringify({ lines }) });
    const rows = data.results || [];
    $('proxyImportResults').textContent = '添加 ' + rows.filter(r => r.status === 'added').length + ' 个 · 重复 ' + rows.filter(r => r.status === 'duplicate').length + ' 个 · 无效 ' + rows.filter(r => r.status === 'invalid').length + ' 个' +
      rows.filter(r => r.status === 'invalid').map(r => '\n第 ' + r.line + ' 行：' + r.error).join('');
    const inputLines = lines.split('\n');
    $('proxyLines').value = rows.filter(r => r.status === 'invalid').map(r => inputLines[r.line - 1]).join('\n');
    await loadProxies();
  } catch (e) { toast('添加失败：' + e.message, 'err'); }
  finally { button.disabled = false; }
};
$('proxyCheckAll').onclick = async () => {
  const button = $('proxyCheckAll');
  button.disabled = true;
  try { await api('proxies/check', { method: 'POST' }); toast('检测已排队', 'ok'); await loadProxies(); }
  catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
};
$('proxyBody').addEventListener('click', async ev => {
  const button = ev.target.closest('button[data-proxy-action]');
  if (!button) return;
  const { id, proxyAction: action } = button.dataset;
  const item = proxyData?.proxies.find(p => p.id === id);
  if (!item) return;
  if (action === 'edit') {
    proxyEditID = id;
    $('proxyName').value = item.name;
    $('proxyURL').value = item.url;
    $('proxyPassword').value = '';
    $('proxyEditor').hidden = false;
    $('proxyName').focus();
    return;
  }
  button.disabled = true;
  try {
    await api('proxies/' + encodeURIComponent(id) + (action === 'check' ? '/check' : ''), { method: action === 'check' ? 'POST' : 'DELETE' });
    if (action === 'remove' && proxyEditID === id) { proxyEditID = null; $('proxyEditor').hidden = true; }
    toast(action === 'check' ? '检测已排队' : '代理已删除', 'ok');
    await loadProxies();
  } catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
});
$('proxyBody').addEventListener('change', async ev => {
  const input = ev.target;
  if (!input.matches('[data-proxy-toggle]')) return;
  input.disabled = true;
  try {
    await api('proxies/' + encodeURIComponent(input.dataset.proxyToggle), { method: 'PATCH', body: JSON.stringify({ enabled: input.checked }) });
    await loadProxies();
  } catch (e) { input.checked = !input.checked; toast(e.message, 'err'); }
  finally { input.disabled = false; }
});
$('proxyCancel').onclick = () => {
  const id = proxyEditID;
  proxyEditID = null;
  $('proxyEditor').hidden = true;
  $('proxyPassword').value = '';
  const origin = [...$('proxyBody').querySelectorAll('[data-proxy-action="edit"]')].find(el => el.dataset.id === id);
  (origin || $('proxyAdd')).focus();
};
$('proxySave').onclick = async () => {
  if (!proxyEditID) return;
  const button = $('proxySave');
  button.disabled = true;
  try {
    await api('proxies/' + encodeURIComponent(proxyEditID), { method: 'PATCH', body: JSON.stringify({
      name: $('proxyName').value, url: $('proxyURL').value, password: $('proxyPassword').value,
    }) });
    await loadProxies();
    $('proxyCancel').click();
    toast('代理已保存', 'ok');
  } catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
};
$('proxyHealthFields').addEventListener('input', () => { proxySettingsDirty = true; });
$('proxyHealthSave').onclick = async () => {
  const button = $('proxyHealthSave');
  button.disabled = true;
  try {
    await api('proxies/health', { method: 'PUT', body: JSON.stringify({
      url: $('proxyHealthURL').value, interval_seconds: Number($('proxyInterval').value), timeout_seconds: Number($('proxyTimeout').value),
      failure_threshold: Number($('proxyFailures').value), success_threshold: Number($('proxySuccesses').value),
      max_bindings_per_proxy: Number($('proxyMaxBindings').value), rebind_minutes: Number($('proxyRebindMinutes').value),
    }) });
    proxySettingsDirty = false;
    toast('测活设置已保存', 'ok');
    await loadProxies();
  } catch (e) { toast(e.message, 'err'); }
  finally { button.disabled = false; }
};

// realm 级默认出口（issue #39 P3）：账号绑定优先于它，两者都没有才是随机池 / 直连。
for (const [id, realm] of [['proxyRealmCn', 'cn'], ['proxyRealmGlobal', 'global']]) {
  if (!$(id)) continue;
  $(id).onchange = async ev => {
    const v = ev.target.value;
    const body = v === 'random' || v === 'direct' ? { mode: v } : { mode: 'fixed', proxy_id: v };
    try {
      await api('proxies/realm/' + realm, { method: 'PUT', body: JSON.stringify(body) });
      toast((realm === 'cn' ? '国内版' : '国际版') + '默认出口已保存', 'ok');
    } catch (e) { toast('保存失败：' + e.message, 'err'); }
    await loadProxies(true);
  };
}