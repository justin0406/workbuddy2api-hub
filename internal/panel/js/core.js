/* core.js — 基础：全局状态、主题、导航、请求(api/toast/esc/setHTML)、时间范围控件、密钥门、路由 go()
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 状态 ─────────────────────────────────────────────────────────── */
const LS_KEY = 'wb2api.key', LS_THEME = 'wb2api.theme';
globalThis.LS_KEY = LS_KEY; /* wb-export */
globalThis.LS_THEME = LS_THEME; /* wb-export */
/* 账号备注的本机键（模块级声明放顶部，避开 TDZ）。 */
const LS_REMARKS = 'wb2api.remarks.v1';
globalThis.LS_REMARKS = LS_REMARKS; /* wb-export */
/* 下拉框记忆（issue #160）的单一键：日志范围、模型排序这类纯 UI 偏好存一份 JSON。
   写不进去（隐私模式 / 配额满）就当没设过——偏好丢了不影响功能，不能因此抛异常。 */
const LS_PREF = 'wb2api.pref.v1';
globalThis.LS_PREF = LS_PREF; /* wb-export */
function prefGet(k) {
  try { return (JSON.parse(localStorage.getItem(LS_PREF)) || {})[k] || ''; } catch (e) { return ''; }
}
globalThis.prefGet = prefGet; /* wb-export */
function prefSet(k, v) {
  try {
    const m = JSON.parse(localStorage.getItem(LS_PREF)) || {};
    if (v) m[k] = v; else delete m[k];
    localStorage.setItem(LS_PREF, JSON.stringify(m));
  } catch (e) { /* 偏好丢失可接受 */ }
}
globalThis.prefSet = prefSet; /* wb-export */
/* wb-state */ globalThis.remarksCache = null;
/* wb-state */ globalThis.proxyData = null;
/* wb-state */ globalThis.accountProxyMeta = {};
/* wb-state */ globalThis.proxyPage = 1;
/* wb-state */ globalThis.proxyLoading = false;
/* wb-state */ globalThis.proxyEditID = null;
/* wb-state */ globalThis.proxySettingsDirty = false;
/* wb-state */ globalThis.proxyRegion = '';
/* wb-state */ globalThis.theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
/* wb-state */ globalThis.view = 'accounts';
/* wb-state */ globalThis.overviewData = null;
/* wb-state */ globalThis.cfgLoaded = null;
/* wb-state */ globalThis.updateData = null;
/* wb-state */ globalThis.updateBusy = false;
/* wb-state */ globalThis.logPin = true;
/* wb-state */ globalThis.loginState = null;
/* wb-state */ globalThis.loginTimer = null;
/* wb-state */ globalThis.loginStartAt = 0;
/* wb-state */ globalThis.refTimer = null;
/* 视图级筛选状态（模块级声明放在文件顶部，避免顶层 go() 早于声明执行时踩 TDZ）。 */
/* wb-state */ globalThis.mdFilter = { q: '', realm: '', cap: '', effort: '', promo: '', sort: prefGet('mdSort') || 'default' };
/* 收纳行（「其余 N 个账号，展开」）的展开状态。必须存在 DOM 之外：账号池/任务中心视图
   每 5s 轮询重建 tbody，只把状态放在 aria-expanded / hidden 里会被下一轮渲染收回
   （表现为点「展开」后什么都不点又自动收起）。键 = tbody id。 */
const restOpen = Object.create(null);
globalThis.restOpen = restOpen; /* wb-export */
/* wb-state */ globalThis.mdAll = [];
/* wb-state */ globalThis.mdProbes = {};
/* wb-state */ globalThis.mdProbeOf = () => undefined;
/* wb-state */ globalThis.mdLocks = [];
/* wb-state */ globalThis.mdRecent = [];
/* wb-state */ globalThis.reqFilter = { q: '', outcome: '' };
/* wb-state */ globalThis.logTab = 'events';
/* wb-state */ globalThis.usDim = 'account';
/* wb-state */ globalThis.usCreditDim = 'account';
/* wb-state */ globalThis.usSort = 'total';
/* wb-state */ globalThis.usageData = null;
/* wb-state */ globalThis.reqRangeState = null; // 请求记录的时间范围（用量页的见 trangeState）

const $ = id => document.getElementById(id);
globalThis.$ = $; /* wb-export */

/* ── 主题 ─────────────────────────────────────────────────────────── */
/* 三态循环：跟随系统 → 浅色 → 深色 → 跟随系统（issue #389：按钮文案写着三态、
   实际只做两态翻转，且系统换色后页面不跟）。标题必须报出当前态，否则没人发现
   「再点一下就回到跟随系统」。 */
const LIGHT_MQ = matchMedia('(prefers-color-scheme: light)');
globalThis.LIGHT_MQ = LIGHT_MQ; /* wb-export */
function effTheme() {
  return theme === 'auto' ? (LIGHT_MQ.matches ? 'light' : 'dark') : theme;
}
globalThis.effTheme = effTheme; /* wb-export */
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  $('icoTheme').innerHTML = eff === 'light'
    ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
    : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  $('btnTheme').title = theme === 'auto'
    ? '跟随系统（当前' + (eff === 'light' ? '浅色' : '深色') + '），点击切到浅色'
    : theme === 'light' ? '浅色，点击切到深色' : '深色，点击切回跟随系统';
}
globalThis.applyTheme = applyTheme; /* wb-export */
/* 显式浅/深色下，系统换色不该抢走用户的选择；只有 auto 才跟着变。 */
LIGHT_MQ.addEventListener('change', () => { if (theme === 'auto') applyTheme(); });
$('btnTheme').onclick = () => {
  theme = theme === 'auto' ? 'light' : theme === 'light' ? 'dark' : 'auto';
  localStorage.setItem(LS_THEME, theme);
  applyTheme();
};
applyTheme();

/* ── 手机抽屉导航（≤760px；桌面按钮隐藏、类名无副作用） ─────────────── */
const navEl = document.querySelector('.nav'), navScrim = $('navScrim'), btnNav = $('btnNav');
globalThis.navEl = navEl; /* wb-export */
globalThis.navScrim = navScrim; /* wb-export */
globalThis.btnNav = btnNav; /* wb-export */
function navSet(open) {
  if (!navEl || !navScrim) return;
  navEl.classList.toggle('open', open);
  navScrim.classList.toggle('on', open);
  document.body.classList.toggle('nav-open', open);
  if (btnNav) btnNav.setAttribute('aria-expanded', String(open));
}
globalThis.navSet = navSet; /* wb-export */
if (btnNav && navScrim) {
  btnNav.onclick = () => navSet(!navEl.classList.contains('open'));
  navScrim.onclick = () => navSet(false);
}
addEventListener('keydown', e => { if (e.key === 'Escape') navSet(false); });

/* ── 请求 ─────────────────────────────────────────────────────────── */
async function api(path, opts = {}) {
  const h = Object.assign({}, opts.headers || {});
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  if (opts.body) h['Content-Type'] = 'application/json';
  const r = await fetch('api/' + path, Object.assign({}, opts, { headers: h }));
  // status 挂到错误上：调用方靠它区分「可重试的抖动」与「重试无意义的终态」
  // （登录轮询据此决定继续等 OAuth 还是提示重新发起）。
  if (r.status === 401) { openKey(); const e = new Error('密钥无效或未填写'); e.status = 401; throw e; }
  // 429 = 登录失败限速（服务端已回 Retry-After）。必须与「密钥不正确」区分开：
  // 继续按密钥错误重试只会让封禁时长翻倍，把自己锁在门外（历史坑）。
  if (r.status === 429) {
    const ra = parseInt(r.headers.get('Retry-After') || '', 10);
    const e = new Error('登录已被限流'); e.status = 429; e.retryAfter = (Number.isFinite(ra) && ra > 0) ? ra : 0; throw e;
  }
  const d = await r.json().catch(() => ({}));
  if (!r.ok) { const e = new Error(d.error || ('HTTP ' + r.status)); e.status = r.status; throw e; }
  return d;
}
globalThis.api = api; /* wb-export */
function toast(msg, cls) {
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 3600);
}
globalThis.toast = toast; /* wb-export */
// esc 文本/属性双安全转义。不能只用 div.innerHTML（它转义 <>& 但不转义引号），
// 否则字符串拼进 HTML 属性（如 title="uid: ..."）时引号可闭合属性并注入事件处理器。
// 显式替换 5 个字符：& < > " '（& 必须最先，避免二次转义）。
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}
globalThis.esc = esc; /* wb-export */

/* setHTML：内容与上次相同时不碰 DOM（perf）。
 *
 * 面板每 5 秒重建一次整张表（innerHTML = ...）。即使内容没变，也会：
 *  - 重新解析整段 HTML（构造大量临时节点），
 *  - 丢弃旧子树（整批 GC 压力），
 *  - 触发一次全表重排（LayoutCount / RecalcStyleCount 随之上涨）。
 *
 * 实测（账号池视图，10 个账号）：每 5 秒 DOM 节点数在 3278↔7088 之间震荡——
 * 一次轮询就把整表换掉。数据没变时这纯属白烧 CPU 与内存。
 *
 * 做法：记住上次写入的 HTML 字符串，相同则跳过赋值（DOM 原样保留，滚动位置、
 * 选中态、事件绑定的 DOM 节点都不会丢）。注意：不能改成 diff/patch——那会引入
 * 「局部更新丢状态」的复杂度，而这里只要「完全相同就不动」即可覆盖绝大部分轮次。
 */
/* wb-state */ globalThis.lastHTML = new WeakMap();
function setHTML(el, html) {
  if (!el) return;
  if (lastHTML.get(el) === html) return;
  lastHTML.set(el, html);
  el.innerHTML = html;
}
globalThis.setHTML = setHTML; /* wb-export */
function ago(iso) {
  if (!iso || iso.startsWith('0001-')) return '—';
  const s = (Date.now() - new Date(iso)) / 1000;
  if (s < 0) return '刚刚';
  if (s < 60) return Math.floor(s) + ' 秒前';
  if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
  return Math.floor(s / 86400) + ' 天前';
}
globalThis.ago = ago; /* wb-export */
function dur(sec) {
  sec = Math.max(0, Math.round(sec));
  const h = Math.floor(sec / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  return h ? h + '时' + String(m).padStart(2, '0') + '分' : m ? m + '分' + String(s).padStart(2, '0') + '秒' : s + '秒';
}
globalThis.dur = dur; /* wb-export */
function parseAPITime(value) {
  const text = String(value || '');
  if (!text || text.startsWith('0001-')) return 0;
  const ms = Date.parse(text);
  return Number.isFinite(ms) ? ms : 0;
}
globalThis.parseAPITime = parseAPITime; /* wb-export */
function fmtLocalDateTime(ms) {
  const d = new Date(ms);
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
globalThis.fmtLocalDateTime = fmtLocalDateTime; /* wb-export */

/* ── 时间范围控件（用量 / 请求记录共用）────────────────────────────────
   预设项：今天 / 近 24 小时 / 近 3 天 / 近 7 天 / 近 30 天 / 全部历史 / 自定义。

   为什么区间一律由前端算好再发：
     - 「今天」必须是**浏览器本地时区**的 00:00 起。服务端时区未必与浏览器一致
       （容器常挂 TZ=Asia/Shanghai，而浏览器可能在任何时区），让服务端算"今天"
       会在跨时区时切错日子。
     - 「自定义」本来就是用户挑的具体时刻，没有任何服务端推导空间。

   滚动预设（近 N 小时/天）则保留 hours 参数：服务端按整点对齐的滚动窗口与旧
   行为逐位一致，前端自己减 N 小时会多算/少算一个边界桶。 */
const TRANGE_PRESETS = [
  ['today', '今天'],
  ['24', '近 24 小时'],
  ['72', '近 3 天'],
  ['168', '近 7 天'],
  ['720', '近 30 天'],
  ['0', '全部历史'],
  ['custom', '自定义…'],
];
globalThis.TRANGE_PRESETS = TRANGE_PRESETS; /* wb-export */
const TRANGE_DEFAULT = '72';
globalThis.TRANGE_DEFAULT = TRANGE_DEFAULT; /* wb-export */
const trangeStates = new Map();
globalThis.trangeStates = trangeStates; /* wb-export */ // hostId → { preset, from: Date|null, to: Date|null }

// dtLocalValue / dtLocalParse 与 <input type=datetime-local> 的取值格式互转
// （YYYY-MM-DDTHH:mm，本地时区；ES 里"带时间的日期串"按本地解析，正是我们要的）。
function dtLocalValue(d) {
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
globalThis.dtLocalValue = dtLocalValue; /* wb-export */
function dtLocalParse(s) {
  if (!s) return null;
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d;
}
globalThis.dtLocalParse = dtLocalParse; /* wb-export */

// trangeMidnight 今天 00:00（本地时区）。
function trangeMidnight() {
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  return d;
}
globalThis.trangeMidnight = trangeMidnight; /* wb-export */

function trangeState(id) {
  if (!trangeStates.has(id)) {
    // 「自定义」的初始值给一段有意义的默认：今天 00:00 → 现在。
    trangeStates.set(id, { preset: TRANGE_DEFAULT, from: trangeMidnight(), to: new Date() });
  }
  return trangeStates.get(id);
}
globalThis.trangeState = trangeState; /* wb-export */

// trangeRender 画出控件骨架（幂等：重复调用会保留当前状态）。
function trangeRender(id) {
  const host = $(id);
  if (!host) return;
  const st = trangeState(id);
  const custom = st.preset === 'custom';
  host.innerHTML =
    '<select class="tr-preset" aria-label="时间范围">' +
    TRANGE_PRESETS.map(([v, label]) =>
      '<option value="' + v + '"' + (v === st.preset ? ' selected' : '') + '>' + esc(label) + '</option>').join('') +
    '</select>' +
    '<span class="tr-custom"' + (custom ? '' : ' hidden') + '>' +
    '<input type="datetime-local" class="tr-from" value="' + esc(st.from ? dtLocalValue(st.from) : '') + '" aria-label="起始时间">' +
    '<span class="tr-sep">→</span>' +
    '<input type="datetime-local" class="tr-to" value="' + esc(st.to ? dtLocalValue(st.to) : '') + '" aria-label="结束时间">' +
    '</span>';
  const preset = host.querySelector('.tr-preset');
  if (preset) preset.onchange = () => {
    st.preset = preset.value;
    // 从别的预设切到自定义时，把区间重置为"今天 00:00 → 现在"，
    // 免得用户上次留下的半年区间被无声沿用。
    if (st.preset === 'custom' && (!st.from || !st.to)) { st.from = trangeMidnight(); st.to = new Date(); }
    trangeRender(id);
    trangeEmit(id);
  };
  const fromEl = host.querySelector('.tr-from');
  const toEl = host.querySelector('.tr-to');
  const readCustom = () => {
    st.from = dtLocalParse(fromEl.value);
    st.to = dtLocalParse(toEl.value);
    // 起止颠倒就地标红（不静默纠正：用户可能正输到一半）。
    const bad = st.from && st.to && st.from > st.to;
    fromEl.classList.toggle('tr-bad', !!bad);
    toEl.classList.toggle('tr-bad', !!bad);
    if (bad) return;
    trangeEmit(id);
  };
  if (fromEl) fromEl.onchange = readCustom;
  if (toEl) toEl.onchange = readCustom;
}
globalThis.trangeRender = trangeRender; /* wb-export */

const trangeHandlers = new Map();
globalThis.trangeHandlers = trangeHandlers; /* wb-export */
// trangeBind 渲染控件并登记变化回调。**不**在绑定时触发回调：各视图的首次加载
// 由 go() 统一驱动，这里再触发一次会让打开页面时打两遍接口。
function trangeBind(id, onChange, preset) {
  trangeHandlers.set(id, onChange);
  if (preset) trangeState(id).preset = preset;
  trangeRender(id);
}
globalThis.trangeBind = trangeBind; /* wb-export */
function trangeEmit(id) {
  const fn = trangeHandlers.get(id);
  if (fn) fn();
}
globalThis.trangeEmit = trangeEmit; /* wb-export */

// trangeQuery 把当前选择翻译成查询参数。
//   rolling=true  → 滚动预设发 hours（服务端整点对齐），今天/自定义发 from/to
//   rolling=false → 一律发 from/to（归档是线性日志，前端算区间更直观）。
// 「全部历史」：**用量**必须显式发 hours=0 —— 服务端「不给参数」的默认是 72 小时，
// 空查询会让「全部历史」静默变成「近 3 天」（issue #121 的形态：全部历史 8903 次请求
// 与近 3 天一模一样，而真全部历史是 24817 次）。归档接口不认 hours，保持空查询
// （它的默认是「最近 N 条」，本身就是全量日志的最新一段）。
function trangeQuery(id, rolling) {
  const st = trangeState(id);
  const q = new URLSearchParams();
  const sec = d => Math.floor(d.getTime() / 1000);
  if (st.preset === 'custom') {
    if (st.from) q.set('from', sec(st.from));
    if (st.to) q.set('to', sec(st.to));
    return q;
  }
  if (st.preset === 'today') {
    q.set('from', sec(trangeMidnight()));
    return q;
  }
  if (st.preset === '0') {
    if (rolling) q.set('hours', '0');
    return q;
  }
  if (rolling) { q.set('hours', st.preset); return q; }
  q.set('from', sec(new Date(Date.now() - Number(st.preset) * 3600 * 1000)));
  return q;
}
globalThis.trangeQuery = trangeQuery; /* wb-export */

// trangeLabel 人读口径，用于「用量总览」右上角这类需要回显区间的位置。
function trangeLabel(id) {
  const st = trangeState(id);
  const found = TRANGE_PRESETS.find(p => p[0] === st.preset);
  if (st.preset !== 'custom') return found ? found[1] : '';
  if (!st.from && !st.to) return '自定义';
  const f = d => d ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0') + ' ' +
    String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') : '…';
  return f(st.from) + ' → ' + f(st.to);
}
globalThis.trangeLabel = trangeLabel; /* wb-export */
function rateLimitMeta(row, now) {
  const model = String(row && row.model || '未知模型');
  const kind = String(row && row.kind || 'rate_limit');
  const resetAt = parseAPITime(row && row.reset_at); // 上游文案时间（仅被 soft_rate_max 截断时才与 until 不同）
  const until = parseAPITime(row && row.until);      // 网关实际解锁时刻（黄框消失即它）
  // 倒计时与「剩余」一律跟 until：跟上游文案走会出现「显示还剩 50 分钟却已经掉框」，
  // 再发一次请求黄框又弹回来的错觉（issue #171-2）。模型与档位页的锁池表也是 until 口径。
  const deadline = until || resetAt;
  const remaining = deadline > now ? Math.round((deadline - now) / 1000) : 0;
  if (kind === 'model_unavailable') {
    return {
      model,
      kind,
      detail: remaining ? '预计 ' + dur(remaining) + ' 后重试' : '等待重新探测',
      title: model + '\n模型当前不可用' + (deadline ? '\n最早重试：' + fmtLocalDateTime(deadline) : ''),
    };
  }
  let detail;
  if (resetAt && until && resetAt > until) {
    // 双口径：上游文案晚于网关封顶解锁时刻——两个都写出来，剩余跟网关口径。
    detail = '上游称 ' + fmtLocalDateTime(resetAt) + ' 恢复 · 网关 ' + fmtLocalDateTime(until) +
      ' 起重试' + (remaining ? '（剩余 ' + dur(remaining) + '）' : '');
  } else if (resetAt) {
    detail = '预计 ' + fmtLocalDateTime(resetAt) + ' 解封' + (remaining ? '（剩余 ' + dur(remaining) + '）' : '');
  } else if (until) {
    detail = '预计 ' + fmtLocalDateTime(until) + ' 恢复' + (remaining ? '（剩余 ' + dur(remaining) + '）' : '');
  } else {
    detail = '预计解封时间未知';
  }
  const title = [model, resetAt ? '上游重置：' + fmtLocalDateTime(resetAt) : '上游重置：时间未知'];
  if (until && (!resetAt || until !== resetAt)) {
    title.push('网关最早重试：' + fmtLocalDateTime(until));
  }
  return { model, kind, detail, title: title.join('\n') };
}
globalThis.rateLimitMeta = rateLimitMeta; /* wb-export */
// disabledKind 把禁用 reason 归成「类别 + 语气 + 建议动作」。
//
// 为什么要分类而不是直接显示 reason：四种禁用成因的**处置方式完全不同** ——
// 上游封禁要申诉、登录失效要重登、手动禁用要人来判断、12153 也是重登。
// 只甩一行原始文本，运维得先读懂才敢动手；分成标签后「该做什么」一眼可见。
// 判据按**优先级**匹配：11140/封禁类先判（最严重且处置唯一），再判登录失效。
function disabledKind(reason) {
  const r = String(reason || '').toLowerCase();
  if (/11140|banned|restricted|request illegal/.test(r)) {
    return { label: '上游封禁', tone: 'bad', action: '需在官方申诉，revive 无效' };
  }
  if (/refresh.*失败|refresh 验证失败/.test(r)) {
    return { label: '登录失效', tone: 'bad', action: '需重新登录' };
  }
  if (/12153/.test(r)) {
    return { label: '登录失效', tone: 'bad', action: '需重新登录' };
  }
  if (/401/.test(r)) {
    return { label: '鉴权失败', tone: 'warn', action: '确认后重登或恢复' };
  }
  if (/manual|手动/.test(r)) {
    return { label: '手动禁用', tone: 'warn', action: '随时可恢复' };
  }
  return { label: '已禁用', tone: 'warn', action: '' };
}
globalThis.disabledKind = disabledKind; /* wb-export */

// acctStateOf 按 uid 从 overview 快照里取账号状态（禁用/暂停）。
//
// 为什么余额趋势要标：这张表每一行是一条**历史余额曲线**，它不会因为账号被封
// 而消失——但读者不知道「这条线为什么从某天起不再更新」，会把「号被封了」误读成
// 「这段时间没怎么用」。标出来才对得上。
// bhColorOf 余额趋势统一取色：失效账号一律用灰线，且**不占色板序号**。
//
// 两个要点：
//  1. 失效号用灰 —— 与表格里 bh-dead 行的去色一致，图上也不能让死号的颜色
//     和活号一样鲜；它已经不再更新，艳丽的线会误导人以为「还在跑」。
//  2. 灰线**不参与色板轮转** —— 否则某个健康号会因前面多了一个死号而换色，
//     同一账号在不同时间/不同域下颜色飘移，读者对不上。

// bhIsDead 该账号当前是否已失效（禁用）。暂停**不算** —— 暂停号照常保号、
// 余额仍在更新，只是暂不接流量，图上应按活号正常着色。
function bhIsDead(s) {
  const a = acctStateOf(s && s.uid);
  return !!(a && a.disabled);
}
globalThis.bhIsDead = bhIsDead; /* wb-export */

function bhColorOf(uid, colorIndex, isDead) {
  if (isDead) return 'var(--ink-3)';
  return BH_COLORS[colorIndex % BH_COLORS.length];
}
globalThis.bhColorOf = bhColorOf; /* wb-export */
function acctStateOf(uid) {
  const list = (overviewData && overviewData.accounts) || [];
  return list.find(a => a && a.uid === uid) || null;
}
globalThis.acctStateOf = acctStateOf; /* wb-export */

// disabledAge 禁用时长（「刚禁”和「禁了一周」处置优先级差很远）。
function disabledAge(at) {
  if (!at) return '';
  const t = Date.parse(at);
  if (!Number.isFinite(t)) return '';
  const sec = Math.max(0, (Date.now() - t) / 1000);
  if (sec < 60) return '刚刚';
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前';
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前';
  return Math.floor(sec / 86400) + ' 天前';
}
globalThis.disabledAge = disabledAge; /* wb-export */

function rateLimitRowsHtml(rows, now, realm) {
  const list = Array.isArray(rows) ? rows.filter(row => row && row.model) : [];
  if (!list.length) return '';
  // 降级路由表（overview 的 model_fallback）：限流的模型若配了等价模型，标注
  // 「⤳ 已路由至 X」—— 否则用户看到「v4.1 限流」会以为服务断了，实际请求已被
  // 自动改道到等价模型继续服务。这条是用户实测反馈要求可见的。
  return '<div class="rate-limits">' + list.map(row => {
    const m = rateLimitMeta(row, now);
    const alt = fallbackTargetFor(m.model, realm);
    const route = alt ? '<span class="fb">⤳ 已路由至 ' + esc(alt) + '</span>' : '';
    const title = alt ? m.title + '；已自动改道到 ' + alt : m.title;
    return '<div class="rate-limit ' + (m.kind === 'model_unavailable' ? 'model-unavailable' : '') +
      '" title="' + esc(title) + '"><b>' + esc(m.model) + '</b><span>' + esc(m.detail) + '</span>' +
      route + '</div>';
  }).join('') + '</div>';
}
globalThis.rateLimitRowsHtml = rateLimitRowsHtml; /* wb-export */

function formatTokenCount(tokens) {
  if (tokens == null || tokens === '') return '—';
  const n = Number(tokens);
  if (!Number.isFinite(n) || n < 0) return '—';
  if (n < 1000) return String(Math.round(n));
  const units = [['k', 1e3], ['m', 1e6], ['b', 1e9]];
  let unit = units[0];
  for (const candidate of units) {
    if (n >= candidate[1]) unit = candidate;
  }
  let value = n / unit[1];
  let rounded = Number(value.toFixed(1));
  // 999999 → 1m，而不是 1000k；四舍五入后自动升级单位。
  const next = units[units.indexOf(unit) + 1];
  if (next && rounded >= 1000) {
    unit = next;
    value = n / unit[1];
    rounded = Number(value.toFixed(1));
  }
  return rounded + unit[0];
}
globalThis.formatTokenCount = formatTokenCount; /* wb-export */

function formatLatency(ms) {
  if (ms == null || ms === '') return '—';
  const n = Number(ms);
  if (!Number.isFinite(n) || n <= 0) return '—';
  return n < 1000 ? Math.round(n) + 'ms' : (n / 1000).toFixed(1).replace(/\.0$/, '') + 's';
}
globalThis.formatLatency = formatLatency; /* wb-export */
function formatRate(rate) {
  if (rate == null || rate === '') return '—';
  const n = Number(rate);
  if (!Number.isFinite(n) || n < 0) return '—';
  return n.toFixed(1) + 'tok/s';
}
globalThis.formatRate = formatRate; /* wb-export */

/* ── 密钥门 ───────────────────────────────────────────────────────── */
function openKey() { $('keyVeil').classList.add('on'); setTimeout(() => $('keyInput').focus(), 60); }
globalThis.openKey = openKey; /* wb-export */
// keyErrText 按状态分支给密钥门提示：429 是「已被限流」（带服务端给的 Retry-After），
// 不是「密钥不正确」——后者会诱导运维继续试，封禁时长翻倍。
function keyErrText(e) {
  if (e && e.status === 429) {
    return '登录已被限流' + (e.retryAfter > 0 ? '，约 ' + e.retryAfter + ' 秒后重试' : '') + '。';
  }
  return '密钥不正确，请重试。';
}
globalThis.keyErrText = keyErrText; /* wb-export */
$('btnKey').onclick = async () => {
  const v = $('keyInput').value.trim();
  if (!v) return;
  localStorage.setItem(LS_KEY, v);
  try {
    await api('overview');
    $('keyErr').hidden = true;
    $('keyVeil').classList.remove('on');
    start();
  } catch (e) { $('keyErr').textContent = keyErrText(e); $('keyErr').hidden = false; }
};
$('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') $('btnKey').click(); });
// 输入框包在 <form> 里：不拦 submit 的话回车会触发浏览器原生提交（整页刷新），
// 把刚输入的密钥和正在加载的面板状态一起丢掉。内联 onsubmit 在 CSP 下会被拦，
// 所以在这里统一拦截。
const keyForm = $('keyInput').form;
globalThis.keyForm = keyForm; /* wb-export */
if (keyForm) keyForm.addEventListener('submit', e => e.preventDefault());

// 登出：api_key 是唯一凭据（服务端只做 VerifyBearer 比对，无会话无 cookie 可失效），
// 所以"登出"= 清掉本机保存的密钥并重载——重载把内存里的定时器与已渲染数据一并清空，
// 无密钥时 start() 的首次请求 401 会自动弹回密钥门（data-lock="1"，不可绕过）。
$('btnLogout').onclick = () => {
  if (!confirm('登出将清空本机保存的 API 密钥，需要重新输入才能进入面板。确认登出？')) return;
  localStorage.removeItem(LS_KEY);
  location.reload();
};

/* ── 路由 ─────────────────────────────────────────────────────────── */
const TITLES = { accounts: '账号池', proxies: '代理池', usage: '用量', packages: '积分构成', balhist: '余额趋势', quotascan: '额度扫描', taskscenter: '任务中心', models: '模型与档位', agents: '客户端接入', config: '配置', events: '运行日志', logs: '运行日志', modelrules: '模型规则', modellimits: '模型限流映射' };
globalThis.TITLES = TITLES; /* wb-export */
function go(v) {
  if (v === 'events') {
    v = 'logs';
    if (typeof setLogTab === 'function') setLogTab('events', false);
  }
  navSet(false);
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  // 备注来自 overview 快照：深链直接进非账号池页时先补一次，否则账号名要等 5 秒轮询
  // 才带上备注。已加载过就不重复请求。
  if (!overviewData && v !== 'accounts') loadOverview(true);
  if (v === 'models' && !$('mdBody').children.length) loadModels();
  if (v === 'modelrules') loadModelRules();
  if (v === 'modellimits') loadModelLimits();
  if (v === 'config') loadConfig();
  if (v === 'proxies') loadProxies();
  // 切到日志视图：本地窗口为空（首次）时全量拉一次；已有窗口则继续增量。
  // 注意**不要**在每次切视图时 resetLogWindow()——那会把增量游标清掉，下一轮
  // 又变成全量拉，白白丢掉增量带来的收益。
  if (v === 'logs') { if (logTab === 'sys' && !logRows.length) resetLogWindow(); loadLogs(); }
  if (v === 'usage') loadUsage();
  if (v === 'packages') loadPackages();
  if (v === 'balhist') loadBalance();
  if (v === 'quotascan') loadQuotaScan();
  if (v === 'agents') loadAgentConfig();
  if (v === 'taskscenter') {
    reattachQueueView();
    // 实时任务卡只在「进入本页」时启动一次；reattachQueueView 还会被 5s 全局轮询反复调用，
    // 挂在那里会让用户选的刷新间隔与「关」全部失效（见 startLiveTasks）。
    startLiveTasks();
  }
}
globalThis.go = go; /* wb-export */
document.querySelectorAll('.nav a').forEach(a => a.onclick = e => { e.preventDefault(); go(a.dataset.view); history.replaceState(null, '', '#' + a.dataset.view); });
/* 首次进入延到本轮脚本求值之后再 go()。
   原因：go() 会同步触发视图的数据加载（loadUsage/loadLogs/loadPackages…），而这些
   函数读到的模块级 let/const（usageRateWarmAt、PK_* 等）在文件后半段才初始化——
   直接深链 #usage / #packages 打开页面时会踩 TDZ（"Cannot access 'x' before
   initialization"），表现为该页永远显示"读取失败"，而点导航进去一切正常。
   延迟 0ms 让整份脚本先求值完，是修这一类问题最省事也最不容易再犯的办法。 */
setTimeout(() => {
  const hash = (location.hash || '#accounts').slice(1);
  go(hash in TITLES ? hash : 'accounts');
}, 0);