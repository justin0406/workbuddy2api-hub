/* proxies.js — 代理池：代理列表与编辑、账号行代理选择
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
const PROXY_STATES = { pending: ['warn', '待检测'], healthy: ['ok', '可用'], unhealthy: ['bad', '自动禁用'], disabled: ['bad', '手动禁用'] };
globalThis.PROXY_STATES = PROXY_STATES; /* wb-export */
function accountProxyHTML(uid) {
  if (!proxyData) return '';
  const list = Array.isArray(proxyData.proxies) ? proxyData.proxies : [];
  const binding = proxyData.bindings?.[uid] || { mode: 'random' };
  if (!list.length && (!binding.mode || binding.mode === 'random')) return '';
  const selected = binding.mode === 'fixed' ? list.find(p => p.id === binding.proxy_id) : null;
  return '<div class="account-proxy"><select aria-label="账号代理" data-proxy-uid="' + esc(uid) + '">' +
    '<option value="random"' + (binding.mode === 'random' ? ' selected' : '') + '>默认随机</option>' +
    '<option value="direct"' + (binding.mode === 'direct' ? ' selected' : '') + '>直连</option>' +
    (selected ? '<option selected value="' + esc(selected.id) + '">' + esc(selected.name) + '</option>' : '') +
    '</select>' + (binding.mode === 'fixed' && selected?.status !== 'healthy' ? '<span class="proxy-binding-error">绑定代理不可用</span>' : '') + '</div>';
}
globalThis.accountProxyHTML = accountProxyHTML; /* wb-export */

function populateProxySelect(select) {
  if (!proxyData) return;
  const current = select.value;
  select.innerHTML = '<option value="random">默认随机</option><option value="direct">直连</option>' +
    (proxyData.proxies || []).map(p => '<option value="' + esc(p.id) + '">' + esc(p.name + ' · ' + (PROXY_STATES[p.status]?.[1] || p.status)) + '</option>').join('');
  select.value = current;
}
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
    const body = value === 'random' || value === 'direct' ? { mode: value } : { mode: 'fixed', proxy_id: value };
    await api('accounts/' + encodeURIComponent(uid) + '/proxy', { method: 'PUT', body: JSON.stringify(body) });
    toast('账号代理已保存', 'ok');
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
  const list = proxyData.proxies || [], pages = Math.max(1, Math.ceil(list.length / 25));
  proxyPage = Math.max(1, Math.min(proxyPage, pages));
  const healthy = list.filter(p => p.status === 'healthy').length;
  $('proxySummary').textContent = list.length + ' 个代理 · ' + healthy + ' 个可用';
  $('proxyPage').textContent = proxyPage + ' / ' + pages;
  $('proxyPrev').disabled = proxyPage === 1;
  $('proxyNext').disabled = proxyPage === pages;
  $('proxyCheckAll').disabled = !list.length;
  setHTML($('proxyBody'), list.length ? list.slice((proxyPage - 1) * 25, proxyPage * 25).map(p => {
    const [tone, text] = PROXY_STATES[p.status] || ['warn', p.status];
    const action = (type, label, disabled = false) => '<button class="icon ghost' + (type === 'remove' ? ' danger' : '') + '" data-proxy-action="' + type + '" data-id="' + esc(p.id) + '" title="' + esc(label) + '" aria-label="' + esc(label + ' ' + p.name) + '"' + (disabled ? ' disabled' : '') + '>' + proxyIcon(type) + '</button>';
    const exitNote = p.exit && p.exit.ip
      ? '<div class="note">出口 ' + esc(p.exit.ip) + ' · ' + esc([p.exit.country, ({residential:'住宅',datacenter:'机房'})[p.exit.ip_type] || ''].filter(Boolean).join(' ')) + (p.exit.isp ? ' · ' + esc(p.exit.isp) : '') + '</div>'
      : '';
    return '<tr><td class="proxy-name"><b>' + esc(p.name) + '</b><div class="note">' + esc(p.protocol.toUpperCase()) + '</div></td>' +
      '<td class="proxy-address">' + esc(p.url) + (p.password_set ? '<div class="note">已设置密码</div>' : '') + exitNote + '</td>' +
      '<td><span class="tag ' + tone + '">' + (p.checking ? '检测中' : esc(text)) + '</span></td>' +
      '<td class="num">' + (p.checked_at && !p.checked_at.startsWith('0001-') ? p.latency_ms + ' ms' : '—') + '</td>' +
      '<td class="note">' + (p.checked_at && !p.checked_at.startsWith('0001-') ? esc(fmtLocalDateTime(p.checked_at)) : '—') + '</td>' +
      '<td class="proxy-error">' + esc(p.last_error || '—') + '</td><td class="num">' + p.bound_count + '</td>' +
      '<td><input type="checkbox" data-proxy-toggle="' + esc(p.id) + '" aria-label="' + esc('启用 ' + p.name) + '"' + (p.enabled ? ' checked' : '') + '></td>' +
      '<td><div class="proxy-actions">' + action('check', '检测', p.checking) + action('edit', '编辑') + action('remove', p.bound_count ? '先解除账号绑定' : '删除', p.bound_count > 0) + '</div></td></tr>';
  }).join('') : '<tr><td colspan="9"><div class="empty">代理池为空</div></td></tr>');
  // realm 级默认出口（issue #39 P3）：选项集与账号行下拉同源。
  const realmOpts = '<option value="random">默认随机</option><option value="direct">直连</option>' +
    list.map(p => '<option value="' + esc(p.id) + '">' + esc(p.name + ' · ' + (PROXY_STATES[p.status]?.[1] || p.status)) + '</option>').join('');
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