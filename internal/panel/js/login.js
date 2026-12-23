/* login.js — 添加账号：登录轮询、二维码登录、文件导入
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 添加账号 ─────────────────────────────────────────────────────── */
// 导入预览态的暂存：{files: File[], ready: bool, result?: 预览响应}。
// 只活到确认导入或关闭弹窗为止；File 对象本身在浏览器里，再次 POST 时重发即可。
/* wb-state */ globalThis.importPending = null;
function openAdd() {
  $('addVeil').classList.add('on');
  // 重置到登录标签
  switchAddTab('login');
  $('addPick').hidden = false;
  $('addLoad').hidden = true; $('addReady').hidden = true;
  $('addDone').hidden = true; $('addErr').hidden = true;
  $('importDone').hidden = true; $('importErr').hidden = true;
  $('apiKeyDone').hidden = true; $('apiKeyErr').hidden = true;
  $('btnCopyUrl').hidden = true; $('btnOpenUrl').hidden = true;
  $('addQr').hidden = true; $('addQr').innerHTML = ''; // 上一次的 state 已作废，二维码不留
  $('addRoute').hidden = true; $('addRoute').textContent = '';
  if ($('addProxy')) $('addProxy').value = 'auto';
  fillAddProxyOptions();
  api('proxies').then(d => { proxyData = d; fillAddProxyOptions(); }).catch(() => {});
  $('btnStartLogin').hidden = false; $('btnStartLogin').disabled = false;
  $('btnAddApiKey').hidden = true;
  stopPoll();
}
globalThis.openAdd = openAdd; /* wb-export */
function switchAddTab(tab) {
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  $('addTabLogin').hidden = tab !== 'login';
  $('addTabImport').hidden = tab !== 'import';
  $('addTabApiKey').hidden = tab !== 'apikey';
  // 页脚按钮随标签切：登录页「获取授权链接」、API Key 页「添加 API Key」、
  // 导入页「确认导入」（仅预览通过后出现，见 renderImportPreview）。
  $('btnAddApiKey').hidden = tab !== 'apikey';
  $('btnStartLogin').hidden = tab !== 'login' || loginState != null;
  $('btnImportCommit').hidden = !(tab === 'import' && importPending && importPending.ready);
}
globalThis.switchAddTab = switchAddTab; /* wb-export */
document.querySelectorAll('#addTabs .tab').forEach(b => {
  b.onclick = () => switchAddTab(b.dataset.tab);
});
function startAddLogin() {
  // 站点（官方域表 cn/intl/workbuddy）：面板只传 site，realm 由后端按站点表决定，
  // 避免前端自己维护一份域表。
  const site = (document.querySelector('input[name="addSite"]:checked') || {}).value || 'cn';
  // 出口：auto = 后端随机挑可用代理；direct = 直连；region:<key> = 按地区分配；其余为指定节点 ID。
  const proxy = ($('addProxy') && $('addProxy').value) || 'auto';
  $('btnStartLogin').disabled = true;
  $('addLoad').hidden = false; $('addErr').hidden = true; $('addRoute').hidden = true;
  api('login/start', { method: 'POST', body: JSON.stringify({ site, proxy }) }).then(r => {
    loginState = r.state;
    loginStartAt = Date.now();
    $('addUrl').textContent = r.url;
    // 手机/异地添加：链接转发常被 IM 预览抓取或截断 state，扫码这条路径不受影响。
    // 超出编码容量（workbuddy 站带 ww_device_nonce 时 157 字节）就只留链接。
    try {
      const M = qrMatrix(r.url);
      // 模块整数像素（4×）：非整数的 viewBox 缩放会把模块边缘糊成半像素，手机更难扫。
      $('addQr').innerHTML = qrSVG(M, (M.length + 8) * 4);
      $('addQr').hidden = false;
    } catch (e) {
      // shortcut: 编码器到 v9（230 字节）为止；更长只可能是部署侧塞了超长 nonce，
      // 那时退回只显示链接。降级必须说出来 —— 静默不显示二维码会被当成 bug 反复报。
      $('addQr').innerHTML = '<span class="note">链接过长，无法生成二维码，请用下方「复制链接」或「在浏览器打开」</span>';
      $('addQr').hidden = false;
    }
    $('addPick').hidden = true; // 选域锁定（会话已按该域发起）
    $('addLoad').hidden = true; $('addReady').hidden = false;
    $('addRoute').hidden = false;
    $('addRoute').textContent = '本次登录出口：' + (r.proxy || '直连');
    $('btnStartLogin').hidden = true;
    $('btnCopyUrl').hidden = false; $('btnOpenUrl').hidden = false;
    pollFails = 0;
  loginTimer = setInterval(pollLogin, 3000);
  }).catch(e => {
    $('addLoad').hidden = true;
    $('btnStartLogin').disabled = false;
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  });
}
globalThis.startAddLogin = startAddLogin; /* wb-export */
function stopPoll() { if (loginTimer) { clearInterval(loginTimer); loginTimer = null; } }
globalThis.stopPoll = stopPoll; /* wb-export */
// pollFails 连续查询失败计数：网络抖动不该让用户以为「重新登录没用」。OAuth 可能已经在
// 浏览器侧完成，只是这次没收到结果——停掉轮询账号就永远不入池。
/* wb-state */ globalThis.pollFails = 0;
const POLL_MAX_FAILS = 20;
globalThis.POLL_MAX_FAILS = POLL_MAX_FAILS; /* wb-export */
async function pollLogin() {
  if (!loginState) return;
  try {
    const r = await api('login/poll?state=' + encodeURIComponent(loginState));
    pollFails = 0;
    if (r.fatal) {
      // 上游许可类终态（席位满 / 许可证过期 / 试用到期）：重试无意义，直接把上游
      // 原话给用户（官方 SignLicenseError 行为）。
      stopPoll();
      $('addReady').hidden = true;
      $('addErr').hidden = false;
      $('addErr').textContent = r.message || '登录被上游拒绝';
      return;
    }
    if (r.done) {
      stopPoll();
      $('addReady').hidden = true;
      $('addDone').hidden = false;
      const warn = r.balance_error ? '；但余额校验失败：' + r.balance_error + '（若持续 401，请在浏览器退出腾讯账号后重登）' : '';
      const via = r.proxy ? ' · 出口 ' + r.proxy : '';
      $('addDone').textContent = '已添加 ' + remarkText(r.uid, r.nickname || r.uid) + (r.realm === 'global' ? '（国际版）' : '') + (r.credits >= 0 ? ' · 积分 ' + r.credits + (r.credits_total > 0 ? '/' + r.credits_total : '') : '') + via + '，账号已载入池中' + warn;
      invalidatePackages(); // 凭据换新：缓存里的旧 401 行必须作废
      setTimeout(() => { closeAdd(); loadOverview(true); }, 1600);
    }
    // 浏览器侧一旦显示「登录失败」，这边只会一直 pending 到 15 分钟 TTL，用户盯着
    // 「等待中」不知道要不要重来。90s 后给一次可操作提示，别让他空等。
    if (!r.done && loginStartAt && Date.now() - loginStartAt > 90000 && $('addErr').hidden) {
      $('addErr').hidden = false;
      $('addErr').textContent = '仍在等待浏览器完成登录。若浏览器已显示「登录失败」，请关闭本窗口重新获取授权链接（链接 15 分钟内有效）。';
    }
  } catch (e) {
    if (e.status === 404 || e.status === 410) {
      stopPoll();
      $('addReady').hidden = true;
      $('addErr').hidden = false;
      $('addErr').textContent = '登录会话已过期，请关闭后重新添加';
      return;
    }
    pollFails++;
    if (pollFails >= POLL_MAX_FAILS) {
      stopPoll();
      $('addReady').hidden = true;
      $('addErr').hidden = false;
      $('addErr').textContent = '连续 ' + POLL_MAX_FAILS + ' 次查询失败，已停止轮询：' + e.message + '（授权可能已完成，可关闭后重新添加）';
      return;
    }
    $('addErr').hidden = false;
    $('addErr').textContent = '网络中断，自动重试中（' + pollFails + '/' + POLL_MAX_FAILS + '）：' + e.message;
  }
}
globalThis.pollLogin = pollLogin; /* wb-export */
function closeAdd() {
  stopPoll(); loginState = null; $('addVeil').classList.remove('on');
  // 导入预览态一并清掉：关掉弹窗再打开时不该还挂着上一次的文件和「确认导入」。
  importPending = null;
  $('importPreview').hidden = true;
  $('importPreview').innerHTML = '';
  $('btnImportCommit').hidden = true;
  $('importDone').hidden = true;
  $('importErr').hidden = true;
  $('importFile').value = '';
}
globalThis.closeAdd = closeAdd; /* wb-export */
$('btnCloseAdd').onclick = closeAdd;
$('btnStartLogin').onclick = startAddLogin;

$('btnAddApiKey').onclick = async () => {
  const token = ($('apiKeyInput').value || '').trim();
  $('apiKeyDone').hidden = true; $('apiKeyErr').hidden = true;
  if (!token) { $('apiKeyErr').hidden = false; $('apiKeyErr').textContent = '请填写 API Key'; return; }
  const btn = $('btnAddApiKey');
  btn.disabled = true;
  try {
    const r = await api('accounts/add_apikey', {
      method: 'POST',
      body: JSON.stringify({
        access_token: token,
        nickname: ($('apiKeyNickname').value || '').trim(),
        uid: ($('apiKeyUid').value || '').trim(),
      }),
    });
    $('apiKeyDone').hidden = false;
    $('apiKeyDone').textContent = '已添加 ' + remarkText(r.uid, r.nickname || r.uid) + '（API Key 账号），账号已载入池中';
    $('apiKeyInput').value = '';
    setTimeout(() => { closeAdd(); loadOverview(true); }, 1600);
  } catch (e) {
    $('apiKeyErr').hidden = false;
    $('apiKeyErr').textContent = '添加失败：' + e.message;
  } finally { btn.disabled = false; }
};
$('btnOpenUrl').onclick = () => open($('addUrl').textContent, '_blank');
$('btnCopyUrl').onclick = () => navigator.clipboard.writeText($('addUrl').textContent)
  .then(() => toast('链接已复制', 'ok'), () => toast('复制失败，请手动选择复制', 'err'));
$('importFile').onchange = async () => {
  const files = Array.from($('importFile').files || []);
  $('importDone').hidden = true; $('importErr').hidden = true;
  importPending = null;
  $('importPreview').hidden = true;
  $('btnImportCommit').hidden = true;
  if (!files.length) return;
  // 导入是不可逆动作（覆盖已有凭据前还要过上游校验），所以分两步：选中文件后先
  // 发一次 dryRun 预览——服务端只做解析、必填、uid 合法性与批内去重，不落盘、
  // 不发上游请求；点「确认导入」才真正写入。
  //
  // 多文件在服务端是整体事务：任一文件不是合法 JSON 或没有任何账号就整体 400，
  // 不做「先把前面那部分导进去」。顺序即选择顺序（先选的优先）。
  importPending = { files, ready: false };
  const label = files.length > 1 ? files.length + ' 个文件' : files[0].name;
  $('importPreview').hidden = false;
  $('importPreview').innerHTML = '<div class="hint">正在校验 ' + esc(label) + '…</div>';
  try {
    const d = await postImport(true);
    importPending.result = d;
    importPending.ready = true;
    renderImportPreview(label, d);
    $('btnImportCommit').hidden = false;
  } catch (e) {
    importPending = null;
    $('importPreview').innerHTML = '<div class="hint" style="color:var(--warn)">校验失败，未导入任何账号：' + esc(e.message) + '</div>';
    $('btnImportCommit').hidden = true;
  }
};
$('btnImportCommit').onclick = async () => {
  if (!importPending || !importPending.ready) return;
  const btn = $('btnImportCommit');
  btn.disabled = true;
  const label = importPending.files.length > 1 ? importPending.files.length + ' 个文件' : importPending.files[0].name;
  try {
    const d = await postImport(false);
    $('importPreview').hidden = true;
    $('importDone').hidden = false;
    $('importDone').textContent = '导入完成（' + label + '）：新增 ' + (d.creates || 0)
      + ' 个，覆盖 ' + (d.overwrites || 0) + ' 个'
      + (d.skipped ? '，跳过 ' + d.skipped + ' 个' : '')
      + (d.warnings && d.warnings.length ? '；其中 ' + d.warnings.length + ' 个凭据落盘失败（新令牌只在内存里，请检查凭证目录后重新导入）' : '');
    if (d.errors && d.errors.length) console.warn('import errors:', d.errors);
    importPending = null;
    $('btnImportCommit').hidden = true;
    invalidatePackages();
    loadOverview(true);
  } catch (e) {
    $('importErr').hidden = false;
    $('importErr').textContent = '导入失败：' + e.message;
    btn.disabled = false;
  }
  $('importFile').value = '';
};

// 预览区：先给一句人话结论（新增/覆盖/跳过），再列具体条目问题。
// 跳过项只列前 20 条——几百条的清单塞进弹窗只会把「结论」顶出视野。
function renderImportPreview(label, d) {
  const bits = ['新增 ' + (d.creates || 0) + ' 个', '覆盖 ' + (d.overwrites || 0) + ' 个'];
  if (d.skipped) bits.push('跳过 ' + d.skipped + ' 个');
  let html = '<div class="hint"><b>' + esc(label) + '</b> · 共 ' + (d.total || 0) + ' 条：' + bits.join('，') + '</div>';
  if (d.overwrites) {
    html += '<div class="hint" style="font-size:12px">覆盖项会先用 refresh 向上游求证新凭据可用，通过才写盘；不通过则保留原有凭据。</div>';
  }
  const errs = d.errors || [];
  if (errs.length) {
    const shown = errs.slice(0, 20);
    html += '<div class="hint" style="font-size:12px;margin-top:4px;color:var(--ink-3)">跳过明细'
      + (errs.length > shown.length ? '（前 ' + shown.length + ' 条，共 ' + errs.length + ' 条）' : '')
      + '：</div><div style="max-height:120px;overflow:auto;font-size:12px;color:var(--ink-2)">'
      + shown.map(e => '<div>' + esc(e) + '</div>').join('') + '</div>';
  }
  if (!d.imported) {
    html += '<div class="hint" style="color:var(--warn)">没有可导入的账号。</div>';
  }
  $('importPreview').innerHTML = html;
}
globalThis.renderImportPreview = renderImportPreview; /* wb-export */

// 导入请求：多文件按选择顺序塞进同一个 multipart，服务端逐份解码后合并。
function postImport(dryRun) {
  const fd = new FormData();
  for (const f of importPending.files) fd.append('file', f, f.name);
  if (dryRun) fd.append('dryRun', 'true');
  const h = {};
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  return fetch('api/import/cockpit', { method: 'POST', body: fd, headers: h })
    .then(async r => {
      const d = await r.json().catch(() => ({}));
      if (!r.ok) throw new Error(d.error || ('HTTP ' + r.status));
      return d;
    });
}
globalThis.postImport = postImport; /* wb-export */