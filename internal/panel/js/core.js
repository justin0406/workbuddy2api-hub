/* core.js — 基础：全局状态、主题、导航、请求(api/toast/esc/setHTML)、时间范围控件、密钥门、路由 go()
 *
 * 拆自 internal/panel/app.js。模块之间用显式 import/export 协作（依赖来自 `./模块.js`）；
 * 共享状态是各模块导出的 `export let`，入口 app.js 按顺序 import 各模块完成加载。
 */

/* 视图加载钩子：显式 ESM 下 core 不能静态 import 视图模块（会形成 core ↔ 视图循环，
   求值期踩 TDZ 且顺序不再由 app.js 决定）；由 wire.js 在全部模块求值完成后注册。 */
const viewHooks = {};
export function registerViewHooks(h) { Object.assign(viewHooks, h); }

/* ── 状态 ─────────────────────────────────────────────────────────── */
export const LS_KEY = 'wb2api.key', LS_THEME = 'wb2api.theme';
/* 账号备注的本机键（模块级声明放顶部，避开 TDZ）。 */
export const LS_REMARKS = 'wb2api.remarks.v1';
/* 下拉框记忆（issue #160）的单一键：日志范围、模型排序这类纯 UI 偏好存一份 JSON。
   写不进去（隐私模式 / 配额满）就当没设过——偏好丢了不影响功能，不能因此抛异常。 */
export const LS_PREF = 'wb2api.pref.v1';
export function prefGet(k) {
  try { return (JSON.parse(localStorage.getItem(LS_PREF)) || {})[k] || ''; } catch (e) { return ''; }
}
export function prefSet(k, v) {
  try {
    const m = JSON.parse(localStorage.getItem(LS_PREF)) || {};
    if (v) m[k] = v; else delete m[k];
    localStorage.setItem(LS_PREF, JSON.stringify(m));
  } catch (e) { /* 偏好丢失可接受 */ }
}
export let remarksCache = null;
export function setRemarksCache(v) { remarksCache = v; }
export let proxyData = null;
export function setProxyData(v) { proxyData = v; }
export let accountProxyMeta = {};
export function setAccountProxyMeta(v) { accountProxyMeta = v; }
export let proxyPage = 1;
export function setProxyPage(v) { proxyPage = v; }
export let proxyLoading = false;
export function setProxyLoading(v) { proxyLoading = v; }
export let proxyEditID = null;
export function setProxyEditID(v) { proxyEditID = v; }
export let proxySettingsDirty = false;
export function setProxySettingsDirty(v) { proxySettingsDirty = v; }
export let proxyRegion = '';
export function setProxyRegion(v) { proxyRegion = v; }
export let theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
export let view = 'accounts';
export let overviewData = null;
export function setOverviewData(v) { overviewData = v; }
export let cfgLoaded = null;
export function setCfgLoaded(v) { cfgLoaded = v; }
export let updateData = null;
export function setUpdateData(v) { updateData = v; }
export let updateBusy = false;
export function setUpdateBusy(v) { updateBusy = v; }
export let logPin = true;
export function setLogPin(v) { logPin = v; }
export let loginState = null;
export function setLoginState(v) { loginState = v; }
export let loginTimer = null;
export function setLoginTimer(v) { loginTimer = v; }
export let loginStartAt = 0;
export function setLoginStartAt(v) { loginStartAt = v; }
export let refTimer = null;
export function setRefTimer(v) { refTimer = v; }
/* 视图级筛选状态（模块级声明放在文件顶部，避免顶层 go() 早于声明执行时踩 TDZ）。 */
export let mdFilter = { q: '', realm: '', cap: '', effort: '', promo: '', sort: prefGet('mdSort') || 'default' };
export function setMdFilter(v) { mdFilter = v; }
/* 收纳行（「其余 N 个账号，展开」）的展开状态。必须存在 DOM 之外：账号池/任务中心视图
   每 5s 轮询重建 tbody，只把状态放在 aria-expanded / hidden 里会被下一轮渲染收回
   （表现为点「展开」后什么都不点又自动收起）。键 = tbody id。 */
export const restOpen = Object.create(null);
export let mdAll = [];
export function setMdAll(v) { mdAll = v; }
export let mdProbes = {};
export function setMdProbes(v) { mdProbes = v; }
export let mdProbeOf = () => undefined;
export function setMdProbeOf(v) { mdProbeOf = v; }
export let mdLocks = [];
export function setMdLocks(v) { mdLocks = v; }
export let mdRecent = [];
export function setMdRecent(v) { mdRecent = v; }
export let reqFilter = { q: '', outcome: '' };
export let logTab = 'events';
export function setLogTabState(v) { logTab = v; }
export let usDim = 'account';
export function setUsDim(v) { usDim = v; }
export let usCreditDim = 'account';
export function setUsCreditDim(v) { usCreditDim = v; }
export let usSort = 'total';
export function setUsSort(v) { usSort = v; }
export let usageData = null;
export function setUsageData(v) { usageData = v; }
export let reqRangeState = null; // 请求记录的时间范围（用量页的见 trangeState）

export const $ = id => document.getElementById(id);

/* ── 主题 ─────────────────────────────────────────────────────────── */
/* 三态循环：跟随系统 → 浅色 → 深色 → 跟随系统（issue #389：按钮文案写着三态、
   实际只做两态翻转，且系统换色后页面不跟）。标题必须报出当前态，否则没人发现
   「再点一下就回到跟随系统」。 */
export const LIGHT_MQ = matchMedia('(prefers-color-scheme: light)');
export function effTheme() {
  return theme === 'auto' ? (LIGHT_MQ.matches ? 'light' : 'dark') : theme;
}
export function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  $('icoTheme').innerHTML = eff === 'light'
    ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
    : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  $('btnTheme').title = theme === 'auto'
    ? '跟随系统（当前' + (eff === 'light' ? '浅色' : '深色') + '），点击切到浅色'
    : theme === 'light' ? '浅色，点击切到深色' : '深色，点击切回跟随系统';
}
/* 显式浅/深色下，系统换色不该抢走用户的选择；只有 auto 才跟着变。 */
LIGHT_MQ.addEventListener('change', () => { if (theme === 'auto') applyTheme(); });
$('btnTheme').onclick = () => {
  theme = theme === 'auto' ? 'light' : theme === 'light' ? 'dark' : 'auto';
  localStorage.setItem(LS_THEME, theme);
  applyTheme();
};
applyTheme();

/* ── 手机抽屉导航（≤760px；桌面按钮隐藏、类名无副作用） ─────────────── */
export const navEl = document.querySelector('.nav'), navScrim = $('navScrim'), btnNav = $('btnNav');
export function navSet(open) {
  if (!navEl || !navScrim) return;
  navEl.classList.toggle('open', open);
  navScrim.classList.toggle('on', open);
  document.body.classList.toggle('nav-open', open);
  if (btnNav) btnNav.setAttribute('aria-expanded', String(open));
}
if (btnNav && navScrim) {
  btnNav.onclick = () => navSet(!navEl.classList.contains('open'));
  navScrim.onclick = () => navSet(false);
}
addEventListener('keydown', e => { if (e.key === 'Escape') navSet(false); });

/* ── 请求 ─────────────────────────────────────────────────────────── */
export async function api(path, opts = {}) {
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
export function toast(msg, cls) {
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 3600);
}
// esc 文本/属性双安全转义。不能只用 div.innerHTML（它转义 <>& 但不转义引号），
// 否则字符串拼进 HTML 属性（如 title="uid: ..."）时引号可闭合属性并注入事件处理器。
// 显式替换 5 个字符：& < > " '（& 必须最先，避免二次转义）。
export function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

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
export let lastHTML = new WeakMap();
export function setHTML(el, html) {
  if (!el) return;
  if (lastHTML.get(el) === html) return;
  lastHTML.set(el, html);
  el.innerHTML = html;
}
export function ago(iso) {
  if (!iso || iso.startsWith('0001-')) return '—';
  const s = (Date.now() - new Date(iso)) / 1000;
  if (s < 0) return '刚刚';
  if (s < 60) return Math.floor(s) + ' 秒前';
  if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
  return Math.floor(s / 86400) + ' 天前';
}
export function dur(sec) {
  sec = Math.max(0, Math.round(sec));
  const h = Math.floor(sec / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  return h ? h + '时' + String(m).padStart(2, '0') + '分' : m ? m + '分' + String(s).padStart(2, '0') + '秒' : s + '秒';
}
export function parseAPITime(value) {
  const text = String(value || '');
  if (!text || text.startsWith('0001-')) return 0;
  const ms = Date.parse(text);
  return Number.isFinite(ms) ? ms : 0;
}
export function fmtLocalDateTime(ms) {
  const d = new Date(ms);
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}

/* ── 时间范围控件（用量 / 请求记录共用）────────────────────────────────
   预设项：今天 / 近 24 小时 / 近 3 天 / 近 7 天 / 近 30 天 / 全部历史 / 自定义。

   为什么区间一律由前端算好再发：
     - 「今天」必须是**浏览器本地时区**的 00:00 起。服务端时区未必与浏览器一致
       （容器常挂 TZ=Asia/Shanghai，而浏览器可能在任何时区），让服务端算"今天"
       会在跨时区时切错日子。
     - 「自定义」本来就是用户挑的具体时刻，没有任何服务端推导空间。

   滚动预设（近 N 小时/天）则保留 hours 参数：服务端按整点对齐的滚动窗口与旧
   行为逐位一致，前端自己减 N 小时会多算/少算一个边界桶。 */
export const TRANGE_PRESETS = [
  ['today', '今天'],
  ['24', '近 24 小时'],
  ['72', '近 3 天'],
  ['168', '近 7 天'],
  ['720', '近 30 天'],
  ['0', '全部历史'],
  ['custom', '自定义…'],
];
export const TRANGE_DEFAULT = '72';
export const trangeStates = new Map();
// hostId → { preset, from: Date|null, to: Date|null }

// dtLocalValue / dtLocalParse 与 <input type=datetime-local> 的取值格式互转
// （YYYY-MM-DDTHH:mm，本地时区；ES 里"带时间的日期串"按本地解析，正是我们要的）。
export function dtLocalValue(d) {
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
export function dtLocalParse(s) {
  if (!s) return null;
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d;
}

// trangeMidnight 今天 00:00（本地时区）。
export function trangeMidnight() {
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  return d;
}

export function trangeState(id) {
  if (!trangeStates.has(id)) {
    // 「自定义」的初始值给一段有意义的默认：今天 00:00 → 现在。
    trangeStates.set(id, { preset: TRANGE_DEFAULT, from: trangeMidnight(), to: new Date() });
  }
  return trangeStates.get(id);
}

// trangeRender 画出控件骨架（幂等：重复调用会保留当前状态）。
export function trangeRender(id) {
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

export const trangeHandlers = new Map();
// trangeBind 渲染控件并登记变化回调。**不**在绑定时触发回调：各视图的首次加载
// 由 go() 统一驱动，这里再触发一次会让打开页面时打两遍接口。
export function trangeBind(id, onChange, preset) {
  trangeHandlers.set(id, onChange);
  if (preset) trangeState(id).preset = preset;
  trangeRender(id);
}
export function trangeEmit(id) {
  const fn = trangeHandlers.get(id);
  if (fn) fn();
}

// trangeQuery 把当前选择翻译成查询参数。
//   rolling=true  → 滚动预设发 hours（服务端整点对齐），今天/自定义发 from/to
//   rolling=false → 一律发 from/to（归档是线性日志，前端算区间更直观）。
// 「全部历史」：**用量**必须显式发 hours=0 —— 服务端「不给参数」的默认是 72 小时，
// 空查询会让「全部历史」静默变成「近 3 天」（issue #121 的形态：全部历史 8903 次请求
// 与近 3 天一模一样，而真全部历史是 24817 次）。归档接口不认 hours，保持空查询
// （它的默认是「最近 N 条」，本身就是全量日志的最新一段）。
export function trangeQuery(id, rolling) {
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

// trangeLabel 人读口径，用于「用量总览」右上角这类需要回显区间的位置。
export function trangeLabel(id) {
  const st = trangeState(id);
  const found = TRANGE_PRESETS.find(p => p[0] === st.preset);
  if (st.preset !== 'custom') return found ? found[1] : '';
  if (!st.from && !st.to) return '自定义';
  const f = d => d ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0') + ' ' +
    String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') : '…';
  return f(st.from) + ' → ' + f(st.to);
}
export function rateLimitMeta(row, now) {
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
// disabledKind 把禁用 reason 归成「类别 + 语气 + 建议动作」。
//
// 为什么要分类而不是直接显示 reason：四种禁用成因的**处置方式完全不同** ——
// 上游封禁要申诉、登录失效要重登、手动禁用要人来判断、12153 也是重登。
// 只甩一行原始文本，运维得先读懂才敢动手；分成标签后「该做什么」一眼可见。
// 判据按**优先级**匹配：11140/封禁类先判（最严重且处置唯一），再判登录失效。
export function disabledKind(reason) {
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
export const BH_COLORS = [
  'var(--accent)', 'var(--bh-1)', 'var(--bh-2)', 'var(--bh-3)',
  'var(--bh-4)', 'var(--bh-5)', 'var(--bh-6)', 'var(--bh-7)',
];

/* fallbackTargetFor 查该 (域, 模型) 配置的降级目标（未配置 → 空串）。
   配置键既可能是裸名，也可能带 cn:/global: 前缀，查找顺序必须与网关侧
   lookupFallback 一致：带域前缀的键优先，再回退裸名——只查裸名会让按域
   配置的键整表失效，限流的模型看不到「已路由至」。限流行（rateLimitRowsHtml）
   与锁池表（renderModelLocks）共用；函数声明提升，两处调用均可用。 */
// fallbackTargetFor 与 core 的 rateLimitRowsHtml 共用（原在 accounts.js）。
export function fallbackTargetFor(model, realm) {
  if (!model) return '';
  const bare = String(model).replace(/^[a-z]+:/, '');
  const t = (overviewData && overviewData.model_fallback) || {};
  return (realm ? t[realm + ':' + bare] : '') || t[model] || t[bare] || '';
}

// bhIsDead 该账号当前是否已失效（禁用）。暂停**不算** —— 暂停号照常保号、
// 余额仍在更新，只是暂不接流量，图上应按活号正常着色。
export function bhIsDead(s) {
  const a = acctStateOf(s && s.uid);
  return !!(a && a.disabled);
}

export function bhColorOf(uid, colorIndex, isDead) {
  if (isDead) return 'var(--ink-3)';
  return BH_COLORS[colorIndex % BH_COLORS.length];
}
export function acctStateOf(uid) {
  const list = (overviewData && overviewData.accounts) || [];
  return list.find(a => a && a.uid === uid) || null;
}

// disabledAge 禁用时长（「刚禁”和「禁了一周」处置优先级差很远）。
export function disabledAge(at) {
  if (!at) return '';
  const t = Date.parse(at);
  if (!Number.isFinite(t)) return '';
  const sec = Math.max(0, (Date.now() - t) / 1000);
  if (sec < 60) return '刚刚';
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前';
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前';
  return Math.floor(sec / 86400) + ' 天前';
}

export function rateLimitRowsHtml(rows, now, realm) {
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

/* ── 统一数值 / 结果文案格式化（实现只此一份；各页历史显示口径由 style 保留）── */
export function formatTokensBy(value, style) {
  if (style === 'si') {
    const n = Number(value || 0);
    if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
    if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
    if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
    return String(n);
  }
  if (style === 'wan') {
    const n = Number(value) || 0;
    if (n >= 1e8) return (n / 1e8).toFixed(2) + ' 亿';
    if (n >= 1e4) return (n / 1e4).toFixed(1) + ' 万';
    return String(n);
  }
  if (style === 'event') {
    if (!value || value < 0) return '0';
    if (value >= 1000000) return (value / 1000000).toFixed(2) + 'M';
    if (value >= 1000) return (value / 1000).toFixed(2) + 'K';
    return String(value);
  }
  // compact（账号/模型页）：k/m/b 一位小数，四舍五入越界自动进位，非法 → '—'。
  if (value == null || value === '') return '—';
  const n = Number(value);
  if (!Number.isFinite(n) || n < 0) return '—';
  if (n < 1000) return String(Math.round(n));
  const units = [['k', 1e3], ['m', 1e6], ['b', 1e9]];
  let unit = units[0];
  for (const candidate of units) {
    if (n >= candidate[1]) unit = candidate;
  }
  let value2 = n / unit[1];
  let rounded = Number(value2.toFixed(1));
  const next = units[units.indexOf(unit) + 1];
  if (next && rounded >= 1000) {
    unit = next;
    value2 = n / unit[1];
    rounded = Number(value2.toFixed(1));
  }
  return rounded + unit[0];
}
export function formatLatencyBy(ms, style) {
  if (style === 'usage') {
    const n = Number(ms || 0);
    if (!n) return '—';
    if (n >= 1000) return (n / 1000).toFixed(2) + 's';
    return Math.round(n) + 'ms';
  }
  if (ms == null || ms === '') return '—';
  const n = Number(ms);
  if (!Number.isFinite(n) || n <= 0) return '—';
  return n < 1000 ? Math.round(n) + 'ms' : (n / 1000).toFixed(1).replace(/\.0$/, '') + 's';
}
export function formatRateBy(rate, style) {
  if (style === 'usage') return rate ? Number(rate).toFixed(1) + ' tok/s' : '—';
  if (rate == null || rate === '') return '—';
  const n = Number(rate);
  if (!Number.isFinite(n) || n < 0) return '—';
  return n.toFixed(1) + 'tok/s';
}
// outcomeLabel 请求结果的标准中文标签（未知 outcome 返回空串，由调用方决定兜底）。
export function outcomeLabel(outcome) {
  return ({ success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' })[outcome] || '';
}

export function formatTokenCount(tokens) { return formatTokensBy(tokens, 'compact'); }
export function formatLatency(ms) { return formatLatencyBy(ms, 'compact'); }
export function formatRate(rate) { return formatRateBy(rate, 'compact'); }

/* ── 密钥门 ───────────────────────────────────────────────────────── */
export function openKey() { $('keyVeil').classList.add('on'); setTimeout(() => $('keyInput').focus(), 60); }
// keyErrText 按状态分支给密钥门提示：429 是「已被限流」（带服务端给的 Retry-After），
// 不是「密钥不正确」——后者会诱导运维继续试，封禁时长翻倍。
export function keyErrText(e) {
  if (e && e.status === 429) {
    return '登录已被限流' + (e.retryAfter > 0 ? '，约 ' + e.retryAfter + ' 秒后重试' : '') + '。';
  }
  return '密钥不正确，请重试。';
}
$('btnKey').onclick = async () => {
  const v = $('keyInput').value.trim();
  if (!v) return;
  localStorage.setItem(LS_KEY, v);
  try {
    await api('overview');
    $('keyErr').hidden = true;
    $('keyVeil').classList.remove('on');
    viewHooks.start();
  } catch (e) { $('keyErr').textContent = keyErrText(e); $('keyErr').hidden = false; }
};
$('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') $('btnKey').click(); });
// 输入框包在 <form> 里：不拦 submit 的话回车会触发浏览器原生提交（整页刷新），
// 把刚输入的密钥和正在加载的面板状态一起丢掉。内联 onsubmit 在 CSP 下会被拦，
// 所以在这里统一拦截。
export const keyForm = $('keyInput').form;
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
export const TITLES = { accounts: '账号池', proxies: '代理池', usage: '用量', packages: '积分构成', balhist: '余额趋势', quotascan: '额度扫描', taskscenter: '任务中心', models: '模型与档位', agents: '客户端接入', config: '配置', events: '运行日志', logs: '运行日志', modelrules: '模型规则', modellimits: '模型限流映射' };
export function go(v) {
  if (v === 'events') {
    v = 'logs';
    if (typeof viewHooks.setLogTab === 'function') viewHooks.setLogTab('events', false);
  }
  navSet(false);
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  // 备注来自 overview 快照：深链直接进非账号池页时先补一次，否则账号名要等 5 秒轮询
  // 才带上备注。已加载过就不重复请求。
  if (!overviewData && v !== 'accounts') viewHooks.loadOverview(true);
  if (v === 'models' && !$('mdBody').children.length) viewHooks.loadModels();
  if (v === 'modelrules') viewHooks.loadModelRules();
  if (v === 'modellimits') viewHooks.loadModelLimits();
  if (v === 'config') viewHooks.loadConfig();
  if (v === 'proxies') viewHooks.loadProxies();
  // 切到日志视图：本地窗口为空（首次）时全量拉一次；已有窗口则继续增量。
  // 注意**不要**在每次切视图时 resetLogWindow()——那会把增量游标清掉，下一轮
  // 又变成全量拉，白白丢掉增量带来的收益。
  if (v === 'logs') { if (logTab === 'sys' && !viewHooks.logRowsLen()) viewHooks.resetLogWindow(); viewHooks.loadLogs(); }
  if (v === 'usage') viewHooks.loadUsage();
  if (v === 'packages') viewHooks.loadPackages();
  if (v === 'balhist') viewHooks.loadBalance();
  if (v === 'quotascan') viewHooks.loadQuotaScan();
  if (v === 'agents') viewHooks.loadAgentConfig();
  if (v === 'taskscenter') {
    viewHooks.reattachQueueView();
    // 实时任务卡只在「进入本页」时启动一次；reattachQueueView 还会被 5s 全局轮询反复调用，
    // 挂在那里会让用户选的刷新间隔与「关」全部失效（见 startLiveTasks）。
    viewHooks.startLiveTasks();
  }
}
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