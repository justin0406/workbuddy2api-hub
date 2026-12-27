/* events.js — 请求事件日志（Keeper 风格大屏）：加载、筛选、导出、上下文
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 请求事件日志 (Keeper 风格大屏) ────────────────────────────────── */
/* wb-state */ globalThis.rawEventsData = [];
// eventRows 当前筛选后的行序（与表格 data-ev 下标一致）：展开上下文时按它取事件。
/* wb-state */ globalThis.eventRows = [];
// 世代号：5s 轮询与手动筛选并发时，只允许最新一次请求的结果落到表格。
/* wb-state */ globalThis.eventsLoadSeq = 0;
// 上次拉取事件的时间与内容签名：自动轮询据此降频（15s）并对无新数据的一轮跳过整表重渲染。
/* wb-state */ globalThis.eventsPollAt = 0;
/* wb-state */ globalThis.eventsLastSig = '';
/* wb-state */ globalThis.eventsRendered = false;

async function loadEvents() {
  const gen = ++eventsLoadSeq;
  eventsPollAt = Date.now();
  const tb = $('eventTableBody');
  const limit = ($('eventFilterLimit') && $('eventFilterLimit').value) || 100;
  let query = 'limit=' + limit;
  if (typeof trangeQuery === 'function') {
    const rq = trangeQuery('reqRange', false);
    rq.set('limit', limit);
    query = rq.toString();
  }
  try {
    const res = await api('request_logs?' + query);
    if (gen !== eventsLoadSeq) return;
    const nextRows = res.entries || [];
    const sig = JSON.stringify(nextRows);
    rawEventsData = nextRows;
    // 无新事件（轮询常见）：选项与表格都保持原样，跳过重建。
    if (sig === eventsLastSig && eventsRendered) return;
    eventsLastSig = sig;
    eventsRendered = true;
    populateEventFilterOptions(rawEventsData);
    renderEventTable();
  } catch (err) {
    if (gen !== eventsLoadSeq) return;
    // 不能把失败渲染成「共 0 条事件」——归档没开和查询出错是两回事，用户得知道是哪种。
    rawEventsData = [];
    eventRows = [];
    if ($('eventBadge')) $('eventBadge').textContent = '读取失败';
    if (tb) setHTML(tb, '<tr><td colspan="13" style="text-align:center;padding:20px;color:var(--err);">' +
      (err.status === 501 ? '请求归档未开启，事件日志不可用' : '读取失败: ' + esc(err.message || String(err))) + '</td></tr>');
  }
}
globalThis.loadEvents = loadEvents; /* wb-export */

function populateEventFilterOptions(list) {
  const modelSel = $('eventFilterModel');
  const acctSel = $('eventFilterAccount');
  if (!modelSel || !acctSel) return;
  const currModel = modelSel.value;
  const currAcct = acctSel.value;

  const models = new Set();
  const accts = new Set();
  list.forEach(e => {
    if (e.model) models.add(e.model);
    if (e.account) accts.add(e.account);
  });

  let mOpt = '<option value="">全部 (' + models.size + ')</option>';
  models.forEach(m => mOpt += '<option value="' + esc(m) + '"' + (m === currModel ? ' selected' : '') + '>' + esc(m) + '</option>');
  setHTML(modelSel, mOpt);

  let aOpt = '<option value="">全部 (' + accts.size + ')</option>';
  accts.forEach(a => aOpt += '<option value="' + esc(a) + '"' + (a === currAcct ? ' selected' : '') + '>' + esc(remarkLabel(a)) + '</option>');
  setHTML(acctSel, aOpt);
}
globalThis.populateEventFilterOptions = populateEventFilterOptions; /* wb-export */

function renderEventTable() {
  const tb = $('eventTableBody');
  if (!tb) return;
  const modelFilter = ($('eventFilterModel') && $('eventFilterModel').value) || '';
  const acctFilter = ($('eventFilterAccount') && $('eventFilterAccount').value) || '';
  const statusFilter = ($('eventFilterStatus') && $('eventFilterStatus').value) || '';
  // 成败以 outcome 为准（issue #440）：SSE 提前提交 200（keepalive）后逻辑失败的事件，
  // 归档里是 status=200 + ok=false + outcome=http_error/stream_error；只看 status
  // 会把它当成功展示并混进「成功」筛选。无 outcome 的老行沿用 status/ok 判定。
  const eventOk = e => (e && e.outcome) ? e.outcome === 'success'
    : !!(e && (e.ok || (e.status >= 200 && e.status < 300)));

  let filtered = rawEventsData.filter(e => {
    if (modelFilter && e.model !== modelFilter) return false;
    if (acctFilter && e.account !== acctFilter) return false;
    if (statusFilter === 'success' && !eventOk(e)) return false;
    if (statusFilter === '429' && e.status !== 429) return false;
    if (statusFilter === 'error' && eventOk(e)) return false;
    if (typeof reqMatch === 'function' && typeof reqFilter !== 'undefined' && reqFilter && reqFilter.q && !reqMatch(e, { q: reqFilter.q, outcome: '' })) return false;
    return true;
  });

  if ($('eventBadge')) $('eventBadge').textContent = '共 ' + filtered.length + ' 条事件';

  eventRows = filtered;
  if (!filtered.length) {
    setHTML(tb, '<tr><td colspan="13" style="text-align:center;padding:30px;color:var(--ink-3);">没有符合筛选条件的请求事件</td></tr>');
    return;
  }
  const html = filtered.map((e, i) => {
    const d = new Date(e.time);
    const tStr = isNaN(d) ? '-' : (String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') + ':' + String(d.getSeconds()).padStart(2, '0'));
    const dStr = isNaN(d) ? '' : (d.getFullYear() + '/' + (d.getMonth() + 1) + '/' + d.getDate());

    const acctRaw = e.account || '-';
    const acctClean = acctRaw.replace(/\([^)]*\)/, '');
    const mName = typeof reqModelText === 'function' ? reqModelText(e) : (e.model || '-');
    // 落在哪个域：同名模型两域都有，裸名/前缀/映射改道后「这个请求到底打到了谁」只有
    // realm 能答（issue #320 让用户看这一列，结果表里根本没有）。老归档行没有这个键，
    // 不给标签也不臆测。国内版是常态，但仍标出来——不然「没标签」既可能是 cn 也可能是
    // 升级前的行，用户没法区分。
    const realmTag = e.realm === 'global' ? '<span class="realm-tag">国际版</span>'
      : (e.realm ? '<span class="realm-tag">国内版</span>' : '');

    const effort = e.reasoning_effort || '';
    // 旧归档行没有这个键（不知道客户端发了什么）；新行恒有（空串 = 确认没发）。
    const hasEffortReq = 'reasoning_effort_requested' in e;
    const effortReq = e.reasoning_effort_requested || '';

    let resTag = '<span class="tag-badge tag-success">成功</span>';
    if (e.status === 429) {
      resTag = '<span class="tag-badge tag-warn">429 限流</span>';
    } else if (e.status && (e.status < 200 || e.status >= 300)) {
      resTag = '<span class="tag-badge tag-error">' + e.status + ' 错误</span>';
    } else if (e.outcome && e.outcome !== 'success') {
      // 状态码 2xx 但逻辑失败（SSE 已提交后出错/中断/被剪流）：按 outcome 标失败。
      const olabel = ({ http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' })[e.outcome] || '失败';
      const ocls = e.outcome === 'interrupted' ? 'tag-warn' : 'tag-error';
      resTag = '<span class="tag-badge ' + ocls + '">' + esc(olabel) + '</span>';
    }

    const reqProto = (e.mode === 'stream' || (e.path && e.path.includes('responses'))) ? 'SSE' : 'POST';
    const reqPath = (e.path || '/chat').replace(/^\/v1/, '');

    const durSec = ((e.duration_ms || 0) / 1000).toFixed(1) + 's';
    const ttfbSec = e.ttfb_ms ? '首字延迟 ' + ((e.ttfb_ms) / 1000).toFixed(1) + 's' : '-';

    let tpsStr = '-';
    if (e.completion_tokens > 0) {
      const genMs = Math.max(100, (e.duration_ms || 0) - (e.ttfb_ms || 0));
      tpsStr = ((e.completion_tokens / genMs) * 1000).toFixed(1) + ' t/s';
    }

    const totTok = formatEventNum(e.total_tokens || 0);
    const pTok = formatEventNum(e.prompt_tokens || 0);
    const cTok = formatEventNum(e.completion_tokens || 0);
    const thinkTok = e.reasoning_tokens > 0 ? ('<span class="tok-think" title="思考 Token">🧠 ' + formatEventNum(e.reasoning_tokens) + '</span>') : '';
    let creditTag = '';
    if (e && e.credit_known) {
      const cv = Number(e.credit);
      if (Number.isFinite(cv)) {
        const cStr = typeof trimFixed === 'function' ? trimFixed(cv.toFixed(2)) : String(Number(cv.toFixed(2)));
        creditTag = '<span class="tok-credit" title="实测积分">' + esc(cStr) + ' 积分</span>';
      }
    }

    const cHit = e.cache_hit_tokens || 0;
    const cMiss = e.cache_miss_tokens || 0;
    const cTot = cHit + cMiss;
    const cRate = cTot > 0 ? ((cHit / cTot) * 100).toFixed(2) + '%' : '-';

    const exec = e.executor_type || deriveEventExecutor(e.user_agent);
    const ip = e.client_ip || '-';
    const ua = e.user_agent || '-';

    return '<tr data-ev="' + i + '"' + (e.context ? ' title="点击查看请求上下文"' : '') + '>' +
      '<td class="time-cell"><div class="t-time">' + esc(tStr) + '</div><div class="t-date">' + esc(dStr) + '</div></td>' +
      '<td><div class="acct-cell"><span class="acct-icon"></span><span title="' + esc(remarkLabel(acctRaw)) + '">' + esc(remarkLabel(acctRaw, acctClean)) + '</span></div></td>' +
      '<td class="model-cell"><div class="m-name">' + esc(mName) + realmTag + '</div></td>' +
      '<td>' + eventEffortPill(effort, effortReq, hasEffortReq) + '</td>' +
      '<td>' + resTag + '</td>' +
      '<td><span class="req-tag">' + esc(reqProto) + '</span><div class="req-path-sub">' + esc(reqPath) + '</div></td>' +
      '<td><div class="metric-main">' + esc(durSec) + '</div><div class="metric-sub">' + esc(ttfbSec) + '</div></td>' +
      '<td><div class="metric-main">' + esc(tpsStr) + '</div></td>' +
      '<td class="token-cell"><div class="tok-total">' + esc(totTok) + creditTag + '</div><div class="token-breakdown"><div class="token-breakdown-row"><span class="tok-in">↑ ' + esc(pTok) + '</span></div><div class="token-breakdown-row"><span class="tok-out">↓ ' + esc(cTok) + '</span> ' + thinkTok + '</div></div></td>' +
      '<td class="cache-cell"><div class="cache-rate">' + esc(cRate) + '</div><div class="cache-breakdown"><div><span class="cache-hit">命中 ' + esc(formatEventNum(cHit)) + '</span></div><div><span class="cache-miss">未命中 ' + esc(formatEventNum(cMiss)) + '</span></div></div></td>' +
      '<td><span class="executor-name">' + esc(exec) + '</span></td>' +
      '<td><code class="ip-mono">' + esc(ip) + '</code></td>' +
      '<td><div class="ua-cell" title="' + esc(ua) + '">' + esc(ua) + '</div></td>' +
    '</tr>';
  }).join('');

  setHTML(tb, html);
}
globalThis.renderEventTable = renderEventTable; /* wb-export */

// eventEffortPill 事件页「推理强度」列：「客户端要的」→「网关实际发出去的」两段显示。
// 网关会在客户端没带档位时补模型默认档（thinking 默认档）、按策略改写或就近降级；
// 只显示生效值时整列都是 max，看不出这一档是谁定的（与聊天行日志的
// effort=max->high / effort=- ->max 同一口径）。
//   - 一致：max；不一致（改写/降级）：high→max；客户端没发（网关补默认档）：-→max；都没有：-
//   - hasReq=false 是升级前的老归档行（没有这个键），按旧口径只显示生效值，不臆测。
function eventEffortPill(eff, req, hasReq) {
  if (!hasReq) return '<span class="pill-effort">' + esc(eff || '-') + '</span>';
  if (!eff && !req) return '<span class="pill-effort">-</span>';
  if (!req) return '<span class="pill-effort" title="客户端未携带思考档位，这是网关补的默认档">-→' + esc(eff) + '</span>';
  if (!eff) return '<span class="pill-effort" title="客户端要求关闭思考，或该档位模型不支持">' + esc(req) + '</span>';
  if (req === eff) return '<span class="pill-effort">' + esc(eff) + '</span>';
  return '<span class="pill-effort" title="左：客户端请求；右：网关实际发送">' + esc(req) + '→' + esc(eff) + '</span>';
}
globalThis.eventEffortPill = eventEffortPill; /* wb-export */

// renderEventContext 把一次请求的会话上下文渲染成「角色 + 原文」块。
// 只认 archiveContext 写出的三种键（system / messages / prompt）；content 是数组的
// 多模态块原样 JSON 展示——拆开反而丢掉结构。
function renderEventContext(ctx) {
  if (!ctx) return '<div class="ev-ctx-empty">本次请求没有记录上下文（在「配置 → 日志」打开「记录请求上下文」后新产生的请求才有）</div>';
  const textOf = c => typeof c === 'string' ? c : (c == null ? '' : JSON.stringify(c, null, 2));
  const block = (role, text) => '<div class="ev-ctx-msg"><span class="ev-ctx-role">' + esc(role) + '</span><pre>' + esc(text) + '</pre></div>';
  const parts = [];
  if (ctx.system != null) parts.push(block('system', textOf(ctx.system)));
  if (ctx.prompt != null) parts.push(block('prompt', textOf(ctx.prompt)));
  (ctx.messages || []).forEach(m => parts.push(block((m && m.role) || '?', textOf(m && m.content))));
  return '<div class="ev-ctx">' + parts.join('') + '</div>';
}
globalThis.renderEventContext = renderEventContext; /* wb-export */

// 事件行点击打开上下文弹窗。挂 tbody 一次，重渲染后照样有效。
if ($('eventTableBody')) $('eventTableBody').onclick = ev => {
  const tr = ev.target.closest('tr[data-ev]');
  if (!tr) return;
  const e = eventRows[Number(tr.dataset.ev)] || {};
  // 标题带上请求身份：弹窗遮住表格后，否则看不出打开的是哪一条。
  $('evCtxHint').textContent = [e.time ? fmtLocalDateTime(e.time) : '', e.path, e.model].filter(Boolean).join(' · ');
  setHTML($('evCtxBody'), renderEventContext(e.context));
  $('evCtxVeil').classList.add('on');
};
if ($('btnEvCtxClose')) $('btnEvCtxClose').onclick = () => $('evCtxVeil').classList.remove('on');
// 点遮罩关闭（与其它弹窗一致：只在点在 veil 自身时关，点内容不关）。
if ($('evCtxVeil')) $('evCtxVeil').onclick = ev => { if (ev.target === $('evCtxVeil')) $('evCtxVeil').classList.remove('on'); };

function formatEventNum(n) {
  if (!n || n < 0) return '0';
  if (n >= 1000000) return (n / 1000000).toFixed(2) + 'M';
  if (n >= 1000) return (n / 1000).toFixed(2) + 'K';
  return String(n);
}
globalThis.formatEventNum = formatEventNum; /* wb-export */

function deriveEventExecutor(ua) {
  if (!ua) return 'WorkBuddyExecutor';
  const l = ua.toLowerCase();
  if (l.includes('antigravity')) return 'AntigravityExecutor';
  if (l.includes('codex')) return 'CodexExecutor';
  if (l.includes('claude')) return 'ClaudeCodeExecutor';
  if (l.includes('cursor')) return 'CursorExecutor';
  if (l.includes('continue')) return 'ContinueExecutor';
  if (l.includes('openai') || l.includes('python')) return 'OpenAIClient';
  return 'WorkBuddyExecutor';
}
globalThis.deriveEventExecutor = deriveEventExecutor; /* wb-export */

// 筛选下拉记住上次选择（issue #160）：日志范围和状态是长期偏好，模型/来源是一次性
// 查询——后者每次都会按当前归档重建选项，记住反而容易指向已不存在的事件。
if ($('eventFilterStatus')) {
  const saved = prefGet('eventStatus');
  if (saved) $('eventFilterStatus').value = saved;
}
if ($('eventFilterLimit')) {
  const saved = prefGet('eventLimit');
  if (saved) $('eventFilterLimit').value = saved;
}
if ($('eventFilterModel')) $('eventFilterModel').onchange = renderEventTable;
if ($('eventFilterAccount')) $('eventFilterAccount').onchange = renderEventTable;
if ($('eventFilterStatus')) $('eventFilterStatus').onchange = () => {
  prefSet('eventStatus', $('eventFilterStatus').value);
  renderEventTable();
};
if ($('eventFilterLimit')) $('eventFilterLimit').onchange = () => {
  prefSet('eventLimit', $('eventFilterLimit').value);
  loadEvents();
};
// 清空归档（issue #160）：删的是磁盘上的事件文件，不可恢复，二次确认后再打。
if ($('btnEventClearLogs')) $('btnEventClearLogs').onclick = async () => {
  if (!confirm('清空归档会删掉归档目录里的全部请求事件文件（不可恢复，导出过的 JSON 不受影响）。确认清空？')) return;
  const b = $('btnEventClearLogs');
  b.disabled = true;
  try {
    const r = await api('request_logs/clear', { method: 'POST' });
    toast('已清空归档：删除 ' + (r.files || 0) + ' 个文件（' + fmtBytes(r.bytes || 0) + '）', 'ok');
    await loadEvents();
  } catch (e) {
    toast('清空失败：' + e.message, 'err');
  } finally { b.disabled = false; }
};
if ($('btnEventClearFilters')) $('btnEventClearFilters').onclick = () => {
  if ($('eventFilterModel')) $('eventFilterModel').value = '';
  if ($('eventFilterAccount')) $('eventFilterAccount').value = '';
  if ($('eventFilterStatus')) $('eventFilterStatus').value = '';
  if ($('reqQ')) $('reqQ').value = '';
  if (typeof reqFilter !== 'undefined') reqFilter.q = '';
  // 记住的状态也是「筛选条件」的一部分（issue #160 引入的偏好）：只清下拉不清偏好，
  // 下次打开页面 / reload 时会把「错误」重新选回去，用户以为清除筛选没生效。
  // 模型 / 来源两项本来就不落盘（每次按归档重建选项），无需处理。
  prefSet('eventStatus', '');
  renderEventTable();
};
if ($('btnEventRefresh')) $('btnEventRefresh').onclick = loadEvents;
if ($('btnEventExport')) $('btnEventExport').onclick = () => {
  const blob = new Blob([JSON.stringify(rawEventsData, null, 2)], { type: 'application/json' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = 'request-events-' + new Date().toISOString().slice(0, 10) + '.json';
  a.click();
  URL.revokeObjectURL(url);
};