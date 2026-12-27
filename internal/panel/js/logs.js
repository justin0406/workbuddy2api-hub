/* logs.js — 运行日志：事件日志流、积分历史、请求记录与账号状态 CSV
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 日志（频道：全部/任务/对话/系统） ─────────────────────────────── */
/* wb-state */ globalThis.logCh = 'all';
// 运行日志的增量拉取状态（perf）：logRows 是本地窗口，logSeq 是下次增量的起点。
// 常态每 5 秒只传新增行，不再每轮重拉 500 行（~90KB）并重建整块 DOM。
// LOG_ROWS_MAX 与服务端环形缓冲同量级（500）——本地窗口不必更大。
/* wb-state */ globalThis.logRows = [];
/* wb-state */ globalThis.logSeq = 0;
/* wb-state */ globalThis.logCursorAt = null;
// 轮询世代号：每次请求领一个号，响应回来只有仍是最新请求才允许改状态/重建 DOM。
/* wb-state */ globalThis.logLoadSeq = 0;
/* wb-state */ globalThis.sysLogSeq = 0;
/* wb-state */ globalThis.errLoadSeq = 0;
/* wb-state */ globalThis.creditHistSeq = 0;
const LOG_ROWS_MAX = 500;
globalThis.LOG_ROWS_MAX = LOG_ROWS_MAX; /* wb-export */
// 增量游标最长有效期：超过则改全量拉（服务端环形缓冲只有 500 行，久了会淘汰
// 中间旧行，增量就拿不到「完整的一段」）。
const LOG_CURSOR_MAX_AGE_MS = 5 * 60 * 1000;
globalThis.LOG_CURSOR_MAX_AGE_MS = LOG_CURSOR_MAX_AGE_MS; /* wb-export */
// resetLogWindow 丢弃本地窗口，下次改为全量拉（切视图/手动重载时用）。
function resetLogWindow() { logRows = []; logSeq = 0; logCursorAt = null; }
globalThis.resetLogWindow = resetLogWindow; /* wb-export */
$('logChips').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-ch]');
  if (!b) return;
  logCh = b.dataset.ch;
  document.querySelectorAll('#logChips .chip').forEach(c => c.classList.toggle('on', c === b));
  loadLogs();
});
function setLogTab(tab, reload = true) {
  logTab = tab === 'errors' || tab === 'sys' ? tab : 'events';
  const panes = { events: $('logPaneEvents'), errors: $('logPaneErrors'), sys: $('logPaneSys') };
  for (const [k, el] of Object.entries(panes)) if (el) el.hidden = k !== logTab;
  document.querySelectorAll('#logTabs button[data-ltab]').forEach(b => {
    const on = b.dataset.ltab === logTab;
    b.classList.toggle('on', on);
    b.setAttribute('aria-selected', on ? 'true' : 'false');
  });
  if (logTab === 'sys' && !logRows.length) resetLogWindow();
  if (reload) loadLogs();
}
globalThis.setLogTab = setLogTab; /* wb-export */
if ($('logTabs')) $('logTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-ltab]');
  if (b) setLogTab(b.dataset.ltab, true);
});
// logLevel 日志行的颜色级别。先抹掉「空赋值」字段再判：
// `claim_error=""`（值为空 = 这一项没有错误）里带 error 字样，裸匹配会把成功的任务行
// 整行标红；非空赋值（`claim_error="task not completed"`）仍然照常标红。
function logLevel(text) {
  const t = String(text == null ? '' : text).replace(/\b[a-z_]+=(?:""|'')/g, '');
  if (/error|失败|错误/.test(t)) return ' e';
  if (/warn|冷却|熔断/.test(t)) return ' w';
  return '';
}
globalThis.logLevel = logLevel; /* wb-export */

async function loadLogs() {
  const gen = ++logLoadSeq;
  try {
    if (logTab === 'events') {
      await Promise.all([
        api('request_metrics?recent=0')
          .then(d => { if (gen === logLoadSeq) renderRequestMetrics(d); })
          .catch(() => { if (gen === logLoadSeq) renderRequestMetrics({}); }),
        loadEvents(),
      ]);
      return;
    }
    if (logTab === 'errors') {
      if (gen === logLoadSeq) await loadErrorSummary();
      return;
    }
    if (gen === logLoadSeq) await loadSysLogs();
    if (gen === logLoadSeq && $('creditHistDetails')?.open) await loadCreditHistory();
  } catch (e) { /* 概览已提示 */ }
}
globalThis.loadLogs = loadLogs; /* wb-export */

async function loadSysLogs() {
  const box = $('logBox');
  if (!box) return;
  const gen = ++sysLogSeq;
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  // 运行日志：常态只传**新增行**（?since=），不再每 5 秒重拉 500 行。
  // logRows 是本地累积的窗口（上限 LOG_ROWS_MAX）；首次加载/手动重载时全量拉
  // （since 置空），之后走增量。
  //
  // 例外：切走很久再回来时，服务端环形缓冲（500 行）可能已经把中间的旧行
  // 淘汰掉了——增量只会拿到「还在环里」的那部分，中间缺一段。因此游标超过
  // LOG_CURSOR_MAX_AGE_MS 就退回全量拉（一次 90KB，换来不缺行）。
  if (logCursorAt && (Date.now() - logCursorAt.getTime()) > LOG_CURSOR_MAX_AGE_MS) {
    resetLogWindow();
  }
  const lq = logSeq ? '?since_seq=' + logSeq : '';
  const d = await api('logs' + lq);
  if (gen !== sysLogSeq) return;
  // 增量合并到本地窗口（增量拉到的行 append；全量拉到的行 replace）。
  const incoming = d.entries || [];
  if (logSeq) {
    logRows = logRows.concat(incoming);
    if (logRows.length > LOG_ROWS_MAX) logRows = logRows.slice(-LOG_ROWS_MAX);
  } else {
    logRows = incoming.slice(-LOG_ROWS_MAX);
  }
  // 下次增量的起点：**服务端给的单调节号 seq**，不是时间戳。
  for (const e of incoming) {
    if (e && typeof e.seq === 'number' && e.seq > logSeq) logSeq = e.seq;
  }
  logCursorAt = new Date();
  const entries = logRows.filter(e => logCh === 'all' || e.ch === logCh);
  setHTML(box, entries.length
    ? entries.map(e => {
      const lvl = logLevel(e.text);
      const t = e.ts ? new Date(e.ts).toLocaleTimeString('zh-CN', { hour12: false }) : '';
      const ch = logCh === 'all' ? '<i class="lch c-' + esc(e.ch) + '">' + ({ task: '任务', chat: '对话', sys: '系统' }[e.ch] || e.ch) + '</i>' : '';
      return '<span class="ln' + lvl + '">' + ch + esc(t + ' ' + remarkSysLog(e.text)) + '</span>';
    }).join('')
    : '<span style="color:var(--ink-3)">暂无日志</span>');
  if (logPin && atEnd) box.scrollTop = box.scrollHeight;
  const counts = {};
  for (const e of logRows) counts[e.ch] = (counts[e.ch] || 0) + 1;
  $('logNote').textContent = logCh === 'all'
    ? '任务 ' + (counts.task || 0) + ' · 对话 ' + (counts.chat || 0) + ' · 系统 ' + (counts.sys || 0)
    : (logCh === 'task' ? '任务' : logCh === 'chat' ? '对话' : '系统') + ' ' + entries.length + ' 行';
}
globalThis.loadSysLogs = loadSysLogs; /* wb-export */

/* 错误汇总（后端 /panel/api/error_summary?window= 已按时间窗口聚合+排序）：
   主表按「类型」汇总、可展开到账号×模型明细；info 类折叠在下方独立区块。
   「确认」存服务端文件（见 errorack.go），按 key 记确认时刻，再次发生自动回到未确认。 */
let errData = null;
let errWindow = '24h';
let errLevel = 'all';
let errScope = '';
let errSearch = '';
let errOnlyUnacked = false;
const errOpen = new Set();
try {
  const w = localStorage.getItem('wb2api.errWindow');
  if (['1h', '6h', '24h', '7d'].indexOf(w) >= 0) errWindow = w;
} catch (e) { /* 隐私模式 */ }

async function loadErrorSummary() {
  const gen = ++errLoadSeq;
  const d = await api('error_summary?window=' + encodeURIComponent(errWindow)).catch(() => null);
  if (gen !== errLoadSeq) return;
  renderErrorSummary(d);
}

function errSevLabel(sev) { return sev === 'bad' ? '严重' : sev === 'warn' ? '警告' : '提示'; }
function errSevCls(sev) { return sev === 'bad' ? 'lv-e' : sev === 'warn' ? 'lv-w' : 'lv-i'; }
function errSpark(buckets) {
  const b = buckets || [];
  if (!b.length) return '—';
  const max = Math.max.apply(null, b.concat([1]));
  return '<span class="err-spark">' + b.map(n =>
    '<i style="height:' + Math.round(n / max * 100) + '%" title="' + n + '"></i>').join('') + '</span>';
}
function errTrend(count, prev) {
  if (!prev) return '新增';
  if (count > prev) return '↑ +' + (count - prev);
  if (count < prev) return '↓ −' + (prev - count);
  return '持平';
}
function errEmptyText(d) {
  if (d.source === 'ring') {
    return '日志落盘未开启：仅内存环' + (d.covered_from_at ? '（覆盖自 ' + d.covered_from_at + '）' : '（窗口内没有日志）');
  }
  if (!d.scanned) return '窗口内没有日志';
  return '窗口内没有 WARN/ERR';
}
function errKeysOf(rows, kind, unacked) {
  return rows.filter(r => r.kind === kind && (unacked ? !r.acked : r.acked)).map(r => r.key).join('\n');
}
function errGroupHTML(g, rows) {
  const open = errOpen.has(g.kind);
  const inv = (g.accounts || g.models)
    ? (g.accounts || 0) + ' 账号' + (g.models ? ' · ' + g.models + ' 模型' : '')
    : '—';
  const cls = 'err-group ' + errSevCls(g.sev) + (g.active ? ' is-active' : '') +
    (g.unacked === 0 ? ' is-acked' : '');
  let html =
    '<tr class="' + cls + '" data-kind="' + esc(g.kind) + '">' +
    '<td>' + errSevLabel(g.sev) + '</td>' +
    '<td>' + esc(g.kind) + '</td>' +
    '<td>' + esc(g.scope || '—') + '</td>' +
    '<td class="num">' + g.count + '</td>' +
    '<td class="num">' + esc(errTrend(g.count, g.prev_count)) + '</td>' +
    '<td>' + esc(inv) + '</td>' +
    '<td>' + esc(g.first || '—') + '</td>' +
    '<td>' + esc(g.last || '—') + '</td>' +
    '<td>' + (g.active ? '<span class="err-tag on">活跃中</span>' : '<span class="err-tag">已停止</span>') + '</td>' +
    '<td>' + errSpark(g.buckets) + '</td>' +
    '<td class="sample" title="' + esc(g.sample_full || g.sample || '') + '">' + esc(g.sample || '') + '</td>' +
    '<td class="err-ops">' +
      '<button class="xs" data-err-open="' + esc(g.kind) + '">' + (open ? '收起' : '展开') + '</button>' +
      (g.unacked > 0
        ? '<button class="xs" data-err-ack="' + esc(errKeysOf(rows, g.kind, true)) + '">确认</button>'
        : '<button class="xs" data-err-unack="' + esc(errKeysOf(rows, g.kind, false)) + '">取消确认</button>') +
    '</td></tr>';
  if (open) {
    rows.filter(r => r.kind === g.kind).forEach(r => {
      html += '<tr class="err-detail ' + errSevCls(r.sev) + (r.acked ? ' is-acked' : '') + '">' +
        '<td></td>' +
        '<td>' + esc(remarkLabel(r.account || '（全局）')) + '</td>' +
        '<td>' + esc(r.model || '—') + '</td>' +
        '<td class="num">' + r.count + '</td>' +
        '<td class="num">' + esc(errTrend(r.count, r.prev_count)) + '</td>' +
        '<td>' + esc(r.code || '—') + '</td>' +
        '<td>' + esc(r.first || '—') + '</td>' +
        '<td>' + esc(r.last || '—') + '</td>' +
        '<td>' + (r.active ? '<span class="err-tag on">活跃中</span>' : '<span class="err-tag">已停止</span>') + '</td>' +
        '<td></td>' +
        '<td class="sample" title="' + esc(r.sample_full || r.sample || '') + '">' + esc(r.sample || '') + '</td>' +
        '<td class="err-ops">' + (r.acked
          ? '<span class="err-tag ok">已确认</span><button class="xs" data-err-unack="' + esc(r.key) + '">取消</button>'
          : '<button class="xs" data-err-ack="' + esc(r.key) + '">确认</button>') + '</td></tr>';
    });
  }
  return html;
}
function errInfoHTML(g, rows) {
  const inv = (g.accounts || g.models)
    ? (g.accounts || 0) + ' 账号' + (g.models ? ' · ' + g.models + ' 模型' : '')
    : '—';
  return '<tr class="err-group ' + errSevCls(g.sev) + '">' +
    '<td>' + esc(g.kind) + '</td>' +
    '<td>' + esc(g.scope || '—') + '</td>' +
    '<td class="num">' + g.count + '</td>' +
    '<td>' + esc(inv) + '</td>' +
    '<td>' + esc(g.last || '—') + '</td>' +
    '<td>' + errSpark(g.buckets) + '</td>' +
    '<td class="sample" title="' + esc(g.sample_full || g.sample || '') + '">' + esc(g.sample || '') + '</td>' +
    '<td class="err-ops">' + (g.unacked > 0
      ? '<button class="xs" data-err-ack="' + esc(errKeysOf(rows, g.kind, true)) + '">确认</button>'
      : '<span class="err-tag ok">已确认</span>') + '</td></tr>';
}
function errMatch(g, rows) {
  if (errScope && g.scope !== errScope) return false;
  if (errOnlyUnacked && !(g.unacked > 0)) return false;
  if (errSearch) {
    const q = errSearch.toLowerCase();
    const own = (g.kind + ' ' + (g.sample || '') + ' ' + (g.sample_full || '')).toLowerCase().indexOf(q) >= 0;
    const sub = rows.some(r => r.kind === g.kind &&
      ((r.account || '') + ' ' + (r.model || '') + ' ' + (r.sample || '')).toLowerCase().indexOf(q) >= 0);
    if (!own && !sub) return false;
  }
  return true;
}
function renderErrTable() {
  const d = errData;
  if (!d) return;
  const groups = d.groups || [];
  const rows = d.rows || [];
  const mainGroups = groups.filter(g => {
    if (errLevel === 'bad' || errLevel === 'warn' || errLevel === 'info') return g.sev === errLevel;
    return g.sev !== 'info'; // 全部 = bad+warn；info 在下方独立区块
  }).filter(g => errMatch(g, rows));
  const infoGroups = errLevel === 'all' ? groups.filter(g => g.sev === 'info').filter(g => errMatch(g, rows)) : [];
  setHTML($('errBody'), mainGroups.length
    ? mainGroups.map(g => errGroupHTML(g, rows)).join('')
    : '<tr><td colspan="12" class="err-empty">' +
      (groups.length ? '当前筛选下没有匹配项' : errEmptyText(d)) + '</td></tr>');
  const infoWrap = $('errInfoWrap');
  if (infoWrap) {
    infoWrap.hidden = !infoGroups.length;
    if (infoGroups.length) {
      $('errInfoSummary').textContent = '提示 / 正常事件（' + infoGroups.length + ' 类 · ' +
        infoGroups.reduce((a, g) => a + (g.count || 0), 0) + ' 次）';
      setHTML($('errInfoBody'), infoGroups.map(g => errInfoHTML(g, rows)).join(''));
    } else {
      setHTML($('errInfoBody'), '');
    }
  }
}
function renderErrorSummary(d) {
  errData = d;
  const tabBadge = $('errTabBadge');
  if (!d) {
    if ($('errOverview')) setHTML($('errOverview'), '');
    if ($('errBody')) setHTML($('errBody'), '<tr><td colspan="12" class="err-empty">加载失败</td></tr>');
    return;
  }
  const t = d.totals || {};
  if (tabBadge) {
    tabBadge.textContent = String(t.unacked || 0);
    tabBadge.hidden = !(t.unacked > 0);
  }
  if ($('errOverview')) setHTML($('errOverview'),
    '<span class="err-stat bad"><b>' + (t.bad || 0) + '</b>严重</span>' +
    '<span class="err-stat warn"><b>' + (t.warn || 0) + '</b>警告</span>' +
    '<span class="err-stat"><b>' + (t.info || 0) + '</b>提示</span>' +
    '<span class="err-stat bad"><b>' + (t.active || 0) + '</b>活跃中</span>' +
    '<span class="err-stat ok"><b>' + (t.unacked || 0) + '</b>未确认</span>' +
    '<span class="err-stat"><b>' + (t.rows || 0) + '</b>明细行</span>');
  document.querySelectorAll('#errWindows button[data-win]').forEach(b =>
    b.classList.toggle('on', b.dataset.win === errWindow));
  let note = '窗口 ' + (d.from_at || '—') + ' ~ ' + (d.to_at || '—') +
    ' · 扫描 ' + (d.scanned || 0) + ' 行 · 数据源 ' + (d.source === 'logstore' ? '日志落盘' : '内存环') +
    ' · 截至 ' + (d.updated_at || '—');
  if (d.clamped) note += ' · 窗口被日志保留期截断';
  if (!d.prev_available) note += ' · 无上一窗口对比';
  if (d.ack_error) note += ' · 确认状态异常：' + d.ack_error;
  if ($('errNote')) $('errNote').textContent = note;
  renderErrTable();
}
async function errPostAck(action, keys) {
  keys = (keys || []).filter(k => k);
  if (!keys.length) { toast('没有需要确认的错误'); return; }
  try {
    await api('error_ack', { method: 'POST', body: JSON.stringify({ action: action, keys: keys }) });
  } catch (e) {
    toast(e.message || '操作失败', 'err');
    return;
  }
  await loadErrorSummary();
}
function errClick(ev) {
  const b = ev.target.closest('button');
  if (!b) return;
  if (b.dataset.errOpen != null) {
    const k = b.dataset.errOpen;
    if (errOpen.has(k)) errOpen.delete(k); else errOpen.add(k);
    renderErrTable();
    return;
  }
  if (b.dataset.errAck != null) { errPostAck('ack', b.dataset.errAck.split('\n')); return; }
  if (b.dataset.errUnack != null) { errPostAck('unack', b.dataset.errUnack.split('\n')); return; }
}

function renderRequestMetrics(m) {
  m = m || {};
  const a = m.archive || {};
  if ($('reqStats')) $('reqStats').innerHTML =
    usStat(fmtTok(m.completed), '已完成') +
    usStat(m.success_rate == null ? '—' : Number(m.success_rate).toFixed(1) + '%', '完成成功率') +
    usStat(m.http_success_rate == null ? '—' : Number(m.http_success_rate).toFixed(1) + '%', 'HTTP 成功率') +
    usStat(fmtMs(m.avg_duration_ms), '平均耗时') +
    usStat(String(m.in_flight || 0), '进行中') +
    usStat(fmtTok(a.files), '归档文件');
  if ($('reqNote')) $('reqNote').textContent = a.enabled
    ? 'JSONL 归档 ' + fmtBytes(a.bytes) + (a.dropped_writes ? ' · 丢弃 ' + a.dropped_writes + ' 条' : '') +
      (a.last_error ? ' · 错误：' + a.last_error : '')
    : '仅内存指标，JSONL 归档已关闭';
}
globalThis.renderRequestMetrics = renderRequestMetrics; /* wb-export */

/* ── 积分历史（每次真实查到余额与上次比对，变动即留痕）─────────────────
   纯格式化函数集中在此，便于前端测试按切片断言；变动列 +N / −N（U+2212，
   与请求记录一致），余额用千分位。 */
function creditNum(n) {
  return Number(n || 0).toLocaleString('zh-CN');
}
globalThis.creditNum = creditNum; /* wb-export */
function creditDeltaText(delta) {
  const d = Number(delta || 0);
  if (d > 0) return '+' + creditNum(d);
  if (d < 0) return '−' + creditNum(-d);
  return '0';
}
globalThis.creditDeltaText = creditDeltaText; /* wb-export */
function creditTimeText(e) {
  if (!e || !e.time) return '—';
  const d = new Date(e.time);
  return isNaN(d.getTime()) ? '—' : d.toLocaleTimeString('zh-CN', { hour12: false });
}
globalThis.creditTimeText = creditTimeText; /* wb-export */
function creditAccountText(e) {
  e = e || {};
  return e.account ? String(e.account) : (e.uid || '—');
}
globalThis.creditAccountText = creditAccountText; /* wb-export */
function creditBalanceText(e) {
  return creditNum(e && e.after);
}
globalThis.creditBalanceText = creditBalanceText; /* wb-export */
function creditDescText(e) {
  return '余额 ' + creditNum(e && e.before) + ' → ' + creditNum(e && e.after);
}
globalThis.creditDescText = creditDescText; /* wb-export */
function creditEntryText(e) {
  return creditTimeText(e) + ' | ' + creditAccountText(e) + ' | ' + creditDeltaText(e && e.delta) +
    ' | ' + creditBalanceText(e) + ' | ' + creditDescText(e);
}
globalThis.creditEntryText = creditEntryText; /* wb-export */
function creditHistoryNote(entries) {
  entries = entries || [];
  if (!entries.length) return '暂无积分变动记录';
  let net = 0;
  for (const e of entries) net += Number(e && e.delta || 0);
  return entries.length + ' 条 · 净 ' + (net > 0 ? '+' : net < 0 ? '−' : '') + creditNum(Math.abs(net));
}
globalThis.creditHistoryNote = creditHistoryNote; /* wb-export */
function renderCreditHistory(d) {
  const body = $('creditBody'), note = $('creditNote');
  if (!body) return;
  if (!d) {
    if (note) note.textContent = '积分历史不可用';
    body.innerHTML = '<tr><td colspan="5" style="color:var(--ink-3)">积分历史不可用</td></tr>';
    return;
  }
  const entries = d.entries || [];
  if (note) note.textContent = creditHistoryNote(entries);
  setHTML(body, entries.length
    ? entries.map(e => '<tr>' +
      '<td>' + esc(creditTimeText(e)) + '</td>' +
      '<td>' + remarkName(e && e.uid, esc(creditAccountText(e))) + '</td>' +
      '<td class="num">' + esc(creditDeltaText(e && e.delta)) + '</td>' +
      '<td class="num">' + esc(creditBalanceText(e)) + '</td>' +
      '<td>' + esc(creditDescText(e)) + '</td>' +
      '</tr>').join('')
    : '<tr><td colspan="5" style="color:var(--ink-3)">暂无积分变动记录</td></tr>');
}
globalThis.renderCreditHistory = renderCreditHistory; /* wb-export */
function creditLimitValue() {
  const el = $('creditLimit');
  const n = el ? Number(el.value) : 100;
  return n === 300 || n === 1000 ? n : 100;
}
globalThis.creditLimitValue = creditLimitValue; /* wb-export */
async function loadCreditHistory() {
  const gen = ++creditHistSeq;
  let d = null;
  try { d = await api('credit_history?limit=' + creditLimitValue()); } catch (e) { d = null; }
  if (gen !== creditHistSeq) return;
  renderCreditHistory(d);
}
globalThis.loadCreditHistory = loadCreditHistory; /* wb-export */

/* reqMatch 请求记录筛选：q 对 IP/UA/模型/账号/请求 ID 做空格分词的 AND 包含匹配，
   outcome 精确匹配。两者都在已拉取的条目上做（最多 1000 条），不发新请求。 */
function reqMatch(e, f) {
  f = f || reqFilter;
  if (f.outcome && String(e && e.outcome || '') !== f.outcome) return false;
  if (f.q) {
    const text = [e && e.client_ip, e && e.user_agent, e && e.model, e && e.model_eff, e && e.account, e && e.request_id, e && e.session]
      .filter(Boolean).join(' ').toLowerCase();
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  return true;
}
globalThis.reqMatch = reqMatch; /* wb-export */

function reqOutcomeTag(e) {
  const outcome = String(e && e.outcome || '');
  const label = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' }[outcome] || outcome || '—';
  const cls = outcome === 'success' ? 'ok'
    : outcome === 'interrupted' ? 'warn'
    : outcome ? 'bad' : 'mute';
  return '<span class="tag ' + cls + '">' + esc(String(e && e.status || '—') + ' ' + label) + '</span>';
}
globalThis.reqOutcomeTag = reqOutcomeTag; /* wb-export */

/* reqModelText 请求记录模型列：请求模型与降级后实际模型是两个不同模型（计价/能力
   都不同，2026-10-25 实案），显示成 requested->effective；未降级保持单值旧格式。 */
function reqModelText(e) {
  const m = e && e.model;
  const eff = e && e.model_eff;
  if (!m) return '—';
  return eff && eff !== m ? m + '->' + eff : m;
}
globalThis.reqModelText = reqModelText; /* wb-export */

/* ── 请求记录 CSV 导出 ───────────────────────────────────────────────
   导出的是**当前筛选后的列表**（与表格可见行一致，受「最近 N 条」上限），
   不是归档全量；转义与公式注入防护口径同 kiro2cc 的 usage CSV 导出。 */
/* 列名 time_local：时间按浏览器本地时区输出（与表格、文件名时间戳同口径），
   不是 RFC3339 带 offset 的 UTC 时间；导出后跨机分析需自行换算。 */
const REQ_CSV_HEADER = ['time_local', 'result', 'model', 'account', 'client_ip', 'user_agent', 'duration_ms', 'total_tokens', 'credit', 'request_id', 'session'];
globalThis.REQ_CSV_HEADER = REQ_CSV_HEADER; /* wb-export */

/* reqCsvField RFC 4180 字段转义。guardFormula 用于模型 / UA / 账号这类来自客户端或
   上游的文本：以 = + - @ 或制表/回车开头时前置单引号，避免被 Excel / WPS 当公式执行。 */
function reqCsvField(value, guardFormula) {
  const s = String(value == null ? '' : value);
  const guard = guardFormula && /^[=+\-@\t\r]/.test(s);
  if (!guard && !/[",\r\n]/.test(s)) return s;
  return '"' + (guard ? "'" : '') + s.replace(/"/g, '""') + '"';
}
globalThis.reqCsvField = reqCsvField; /* wb-export */

function reqCsvTime(iso) {
  const d = new Date(iso || '');
  if (isNaN(d.getTime())) return '';
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
    p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
}
globalThis.reqCsvTime = reqCsvTime; /* wb-export */

function reqCsvText(rows) {
  const lines = [REQ_CSV_HEADER.join(',')];
  const labels = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  for (const e of rows || []) {
    const model = (e && e.model) || '';
    const eff = (e && e.model_eff) || '';
    const outcome = (e && e.outcome) || '';
    // status 为 0（归档旧行缺字段）时仍保留 outcome 标签，与表格 reqOutcomeTag 同口径。
    const resultLabel = labels[outcome] || outcome;
    const total = Number(e && e.total_tokens || 0) ||
      (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
    lines.push([
      reqCsvField(reqCsvTime(e && e.time), false),
      reqCsvField(e && e.status ? String(e.status) + ' ' + resultLabel : resultLabel, false),
      reqCsvField(!model ? '' : (eff && eff !== model ? model + '->' + eff : model), true),
      reqCsvField(e && e.account, true),
      reqCsvField(e && e.client_ip, true),
      reqCsvField(e && e.user_agent, true),
      reqCsvField(e && e.duration_ms == null ? '' : e.duration_ms, false),
      reqCsvField(total, false),
      reqCsvField(e && e.credit_known ? e.credit : '', false),
      reqCsvField(e && e.request_id, true),
      reqCsvField(e && e.session, true),
    ].join(','));
  }
  // BOM 让 Excel 按 UTF-8 识别中文；CRLF 是 RFC 4180 的换行。
  return '\uFEFF' + lines.join('\r\n') + '\r\n';
}
globalThis.reqCsvText = reqCsvText; /* wb-export */

/* ── 账号状态清单 CSV（issue #338）─────────────────────────────────────
   与「导出账号」（凭证 JSON）并列：那个含 token、用于换实例；这份**不含任何 token**、
   用于派活/对账/钉群里。范围 = 当前筛选视图（lastVisibleAccounts），选了「待重登」就只导
   那几行。转义与公式注入防护复用 reqCsvField（昵称/禁用原因都是外部来源文本）。 */
const ACC_STATE_HEADER = ['uid', 'nickname', 'realm', 'auth_state', 'disabled_reason', 'session_dead_fails', 'last_fail_at', 'last_success_at'];
globalThis.ACC_STATE_HEADER = ACC_STATE_HEADER; /* wb-export */

function accStateCsvText(rows) {
  const lines = [ACC_STATE_HEADER.join(',')];
  for (const s of rows || []) {
    lines.push([
      reqCsvField(s && s.uid, false),
      reqCsvField(s && s.nickname, true),
      reqCsvField(s && s.realm, false),
      reqCsvField(s && s.auth_state, false),
      reqCsvField(s && s.disabled_reason, true),
      reqCsvField(s && s.session_dead_fails || 0, false),
      reqCsvField(reqCsvTime(s && s.last_err), false),
      reqCsvField(reqCsvTime(s && s.last_success), false),
    ].join(','));
  }
  return '\uFEFF' + lines.join('\r\n') + '\r\n';
}
globalThis.accStateCsvText = accStateCsvText; /* wb-export */

/* renderRequestTable（已与请求事件表合并；保留此锚点注释以兼容 CSV 导出切片测试）*/
/* wb-state */ globalThis.reqQTimer = null;
if ($('reqQ')) $('reqQ').oninput = () => {
  clearTimeout(reqQTimer);
  reqQTimer = setTimeout(() => { reqFilter.q = $('reqQ').value.trim(); renderEventTable(); }, 150);
};
if ($('reqRange')) trangeBind('reqRange', loadLogs, '0');
if ($('btnReqCsv')) $('btnReqCsv').onclick = () => {
  if (!eventRows.length) { toast('当前列表没有可导出的请求事件', 'err'); return; }
  // 复用模型限流导出的 blob 下载助手（函数声明提升，定义在文件后部不影响）。
  mrlDownload('request-logs-' + mrlStamp() + '.csv', reqCsvText(eventRows), 'text/csv;charset=utf-8');
  toast('已导出 ' + eventRows.length + ' 条', 'ok');
};
if ($('creditHistDetails')) $('creditHistDetails').addEventListener('toggle', () => {
  if ($('creditHistDetails').open) loadCreditHistory();
});
if ($('creditLimit')) $('creditLimit').onchange = loadCreditHistory;
if ($('btnCreditReload')) $('btnCreditReload').onclick = loadCreditHistory;

function requestLogText(e) {
  const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const outcomeLabel = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  const token = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  let credit = 'credit —';
  if (e && e.credit_known) {
    const value = Number(e.credit);
    if (Number.isFinite(value)) credit = String(Number(value.toFixed(2))) + ' credit';
  }
  return [
    when,
    String(e && e.status || '—') + ' ' + (outcomeLabel[e && e.outcome] || (e && e.outcome) || '—'),
    e && e.model || '—',
    (e && e.model_eff && e.model_eff !== e.model) ? '⤳ ' + e.model_eff : '',
    remarkLabel(e && e.account) || e && e.account || '—',
    e && e.client_ip || '—',
    e && e.user_agent || '—',
    fmtMs(e && e.duration_ms),
    fmtTok(token) + ' tok',
    credit,
    cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens) === '—' ? '' : '命中 ' + cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens),
    e && e.request_id || '—',
    e && e.session ? '会话 ' + e.session : '',
  ].filter(Boolean).join(' | ');
}
globalThis.requestLogText = requestLogText; /* wb-export */

/* 缓存命中率纯文本（issue #92 同步）：requestLogText 与积分表/kpi 卡共用。
   自包含（不依赖 trimFixed）：前端纯函数切片测试只截取本段。 */
function cacheRateText(hit, miss) {
  const h = Number(hit || 0), m = Number(miss || 0), total = h + m;
  if (!total) return '—';
  return String(Math.round(h / total * 1000) / 10) + '%';
}
globalThis.cacheRateText = cacheRateText; /* wb-export */

function fmtBytes(bytes) {
  const n = Number(bytes || 0);
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  return (n / 1024 / 1024).toFixed(1) + ' MB';
}
globalThis.fmtBytes = fmtBytes; /* wb-export */
/* 运行日志导出：落盘文件按区间打包成 ZIP。
 * 走 fetch+Bearer→blob 而不是 location.href——启用鉴权后顶层导航带不上
 * Authorization 头，只会拿到 401（与账号导出同款处理，见 accounts.js）。
 * 失败（落盘未启用 / 区间无数据）时后端回 JSON 错误，按 JSON 取错误文案。 */
$('btnLogExport').onclick = async () => {
  const btn = $('btnLogExport');
  const days = $('logExportDays').value || '3';
  const url = 'api/logs/export?days=' + encodeURIComponent(days);
  btn.disabled = true;
  try {
    const h = {};
    const k = localStorage.getItem(LS_KEY);
    if (k) h['Authorization'] = 'Bearer ' + k;
    const resp = await fetch(url, { headers: h });
    if (!resp.ok) {
      const d = await resp.json().catch(() => ({}));
      alert('导出失败：' + (d.error || ('HTTP ' + resp.status)));
      return;
    }
    const cd = resp.headers.get('Content-Disposition') || '';
    const m = /filename="([^"]+)"/.exec(cd);
    const blobUrl = URL.createObjectURL(await resp.blob());
    const a = document.createElement('a');
    a.href = blobUrl;
    a.download = m ? m[1] : ('panel-logs-' + days + 'd.zip');
    a.click();
    setTimeout(() => URL.revokeObjectURL(blobUrl), 10000);
  } catch (e) {
    alert('导出失败：' + e);
  } finally {
    btn.disabled = false;
  }
};

$('btnLogPin').onclick = () => {
  logPin = !logPin;
  $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
};

/* 错误汇总：窗口切换 / 筛选 / 展开 / 确认（确认状态存服务端，见 errorack.go）。 */
if ($('errWindows')) $('errWindows').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-win]');
  if (!b) return;
  errWindow = b.dataset.win;
  try { localStorage.setItem('wb2api.errWindow', errWindow); } catch (e) { /* 隐私模式 */ }
  document.querySelectorAll('#errWindows button[data-win]').forEach(x => x.classList.toggle('on', x === b));
  loadErrorSummary();
});
if ($('errLevels')) $('errLevels').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-lv]');
  if (!b) return;
  errLevel = b.dataset.lv;
  document.querySelectorAll('#errLevels button[data-lv]').forEach(x => x.classList.toggle('on', x === b));
  renderErrTable();
});
if ($('errScope')) $('errScope').addEventListener('change', ev => { errScope = ev.target.value; renderErrTable(); });
if ($('errSearch')) $('errSearch').addEventListener('input', ev => { errSearch = ev.target.value.trim(); renderErrTable(); });
if ($('errOnlyUnacked')) $('errOnlyUnacked').addEventListener('change', ev => {
  errOnlyUnacked = ev.target.checked;
  renderErrTable();
});
if ($('btnErrAckAll')) $('btnErrAckAll').onclick = () => {
  if (!errData) return;
  errPostAck('ack', (errData.rows || []).filter(r => !r.acked).map(r => r.key));
};
if ($('errBody')) $('errBody').addEventListener('click', errClick);
if ($('errInfoBody')) $('errInfoBody').addEventListener('click', errClick);
