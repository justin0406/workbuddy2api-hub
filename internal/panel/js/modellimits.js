/* modellimits.js — 模型限流映射：配额、降级链、覆盖、导入导出
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
// <<< modelrules-app

// >>> modellimits-app
/* ── 模型限流映射（配额 + 降级链） ───────────────────────────────────────────
   运营要一眼看出「哪个域哪个模型还剩多少、吃紧时降到哪」。
   数字全部来自后端 internal/ratelimit 的 View；面板只做筛选、展开与编辑，
   只碰 internal/ratelimit/README.md 里的四个端点：
   GET model_limits、POST model_limits/policy|preview|export。 */
/* wb-state */ globalThis.mrlView = null;           // 最近一次拿到的 ratelimit.View
/* wb-state */ globalThis.mrlRows = [];             // 当前渲染的行（筛选后）
/* wb-state */ globalThis.mrlExpanded = new Set();  // 展开了账号明细的行 key
/* wb-state */ globalThis.mrlShowAll = new Set();   // 明细里点过「展开全部」的行 key
/* wb-state */ globalThis.mrlRealm = 'all';         // 域过滤
/* wb-state */ globalThis.mrlQ = '';                // 搜索词
/* wb-state */ globalThis.mrlTightOnly = false;     // 仅看吃紧
/* wb-state */ globalThis.mrlManualOnly = false;    // 仅看手动
/* wb-state */ globalThis.mrlEditing = null;        // 弹窗正在编辑的行（null = 新增）
/* wb-state */ globalThis.mrlFallback = {};         // GET model_limits 返回的 fallback 路由表
/* wb-state */ globalThis.mrlEvents = [];           // 最近的真实限流事件快照
/* wb-state */ globalThis.mrlLoadSeq = 0;           // 轮询世代号：只认最新一次响应

// 与 Go 侧 ratelimit.LimitSource* 常量保持同一组 JSON 值；前端只在渲染时映射标签。
const MRL_EVENT_SOURCE = Object.freeze({
  upstream6004: 'upstream_6004',
  upstream429: 'upstream_429',
  localQuota: 'local_quota',
  localHold: 'local_hold',
  poolCredit: 'pool_credit',
});
globalThis.MRL_EVENT_SOURCE = MRL_EVENT_SOURCE; /* wb-export */


// >>> modellimits-pure
/* 纯渲染函数（不碰页面状态，node+vm 可以单独跑）：
   limitRowHtml / limitDetailHtml / chainHtml / policyPayload。 */
function mrlKey(row) {
  return String((row && row.realm) || '') + '|' + String((row && row.model) || '');
}
globalThis.mrlKey = mrlKey; /* wb-export */

function mrlRealmLabel(realm) {
  if (realm === 'cn') return '国内版';
  if (realm === 'global') return '国际版';
  return realm ? String(realm) : '全部';
}
globalThis.mrlRealmLabel = mrlRealmLabel; /* wb-export */

function mrlWindowLabel(sec) {
  const s = Number(sec || 0);
  if (!s) return '—';
  if (s % 86400 === 0) return String(s / 86400) + ' 天';
  if (s % 3600 === 0) return String(s / 3600) + ' 小时';
  return String(s) + ' 秒';
}
globalThis.mrlWindowLabel = mrlWindowLabel; /* wb-export */

/* 占用比例是 0..1 的小数（见 internal/ratelimit/README.md 的 pool.pct）：
   文本如实显示真实占比（超额就写 157.0%），进度条视觉封顶 100%；
   超过 80% 转黄、超过 95% 转红（用真实值判，超额必红）。 */
function mrlPctRaw(pct) {
  const v = Number(pct || 0);
  return Number.isFinite(v) && v > 0 ? v * 100 : 0;
}
globalThis.mrlPctRaw = mrlPctRaw; /* wb-export */

function mrlPct(pct) {
  return Math.min(100, mrlPctRaw(pct));
}
globalThis.mrlPct = mrlPct; /* wb-export */

function mrlPctClass(pct) {
  const p = mrlPctRaw(pct);
  if (p > 95) return 'bad';
  if (p > 80) return 'warn';
  return '';
}
globalThis.mrlPctClass = mrlPctClass; /* wb-export */

function mrlBarHtml(pct) {
  const p = mrlPct(pct);
  const cls = mrlPctClass(pct);
  return '<div class="ml-bar' + (cls ? ' ' + cls : '') + '"><i style="width:' + p.toFixed(1) + '%"></i></div>';
}
globalThis.mrlBarHtml = mrlBarHtml; /* wb-export */

function mrlStateTag(state, observe) {
  if (observe) return '<span class="tag mute">仅观察</span>';
  if (state === 'locked') return '<span class="tag bad">全部号满</span>';
  if (state === 'partial') return '<span class="tag warn">部分号满</span>';
  return '<span class="tag ok">正常</span>';
}
globalThis.mrlStateTag = mrlStateTag; /* wb-export */

function mrlAvailabilityTag(pv, observe) {
  if (observe) return '<span class="tag mute">仅观察</span>';
  const total = Number(pv.routable_accounts || 0);
  const limited = Math.min(total, Math.max(0, Number(pv.limited_accounts || 0)));
  if (!total) return '<span class="tag bad">无可用账号</span>';
  const avail = Math.max(0, total - limited);
  if (!avail) return '<span class="tag bad">0/' + total + ' 可用</span>';
  if (limited > 0) return '<span class="tag warn">' + avail + '/' + total + ' 可用（' + limited + ' 满）</span>';
  return '<span class="tag ok">' + avail + '/' + total + ' 可用</span>';
}
globalThis.mrlAvailabilityTag = mrlAvailabilityTag; /* wb-export */

function mrlChainSourceLabel(src) {
  if (src === 'manual') return '自定义链';
  if (src === 'fallback') return '路由表';
  if (src === 'auto-zero') return '免费优先';
  if (src === 'auto-cheap') return '智能兜底';
  return '直接 429';
}
globalThis.mrlChainSourceLabel = mrlChainSourceLabel; /* wb-export */

function mrlChainModeLabel(mode) {
  if (mode === 'fallback') return '用路由表兜底';
  if (mode === 'zero') return '优先免费模型';
  if (mode === 'auto') return '自动挑选';
  return '不使用备用模型';
}
globalThis.mrlChainModeLabel = mrlChainModeLabel; /* wb-export */

function mrlChainStepHtml(step) {
  const st = step || {};
  const free = !!st.zero_rate;
  const rate = free ? '免费' : (st.has_rate && st.rate !== '' && st.rate != null ? '×' + String(st.rate) : '');
  const tip = st.reason ? ' title="' + esc(String(st.reason)) + '"' : '';
  return '<span class="st' + (free ? ' free' : '') + '"' + tip + '>' + esc(String(st.model || '?')) +
    (rate ? '<b>' + esc(rate) + '</b>' : '') + '</span>';
}
globalThis.mrlChainStepHtml = mrlChainStepHtml; /* wb-export */

/* 全满后兜底：直接 429，或一条带箭头的备用模型链；末尾标来源。 */
function chainHtml(chain, source) {
  const list = Array.isArray(chain) ? chain.filter(Boolean) : [];
  const tag = source && source !== 'none' ? '<span class="src">' + esc(mrlChainSourceLabel(source)) + '</span>' : '';
  if (!list.length) return '<span class="ml-chain"><span class="tag mute">直接返回 429</span>' + tag + '</span>';
  return '<span class="ml-chain"><span class="ar">→</span>' +
    list.map(mrlChainStepHtml).join('<span class="ar">→</span>') + tag + '</span>';
}
globalThis.chainHtml = chainHtml; /* wb-export */

/* 冷却时间按本机时区显示（后端给的是 RFC3339）。 */
function mrlUntilLabel(iso) {
  const s = String(iso || '');
  if (!s) return '—';
  const d = new Date(s);
  const t = d.getTime();
  if (!Number.isFinite(t)) return esc(s);
  const p = n => String(n).padStart(2, '0');
  return p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
}
globalThis.mrlUntilLabel = mrlUntilLabel; /* wb-export */

/* 窗口边界这类可选时间：空就不显示；有值就转本机 HH:MM（不甩 RFC3339 原文）。 */
function mrlClockLabel(iso) {
  const s = String(iso || '');
  if (!s) return '';
  const d = new Date(s);
  const t = d.getTime();
  if (!Number.isFinite(t)) return '';
  const p = n => String(n).padStart(2, '0');
  return p(d.getHours()) + ':' + p(d.getMinutes());
}
globalThis.mrlClockLabel = mrlClockLabel; /* wb-export */

/* 建议重试秒数 → 人话（后端只在已吃紧时才给这个值，0 表示没建议）。 */
function mrlRetryLabel(sec) {
  const n = Math.round(Number(sec || 0));
  if (!Number.isFinite(n) || n <= 0) return '';
  if (n < 60) return '建议 ' + String(n) + ' 秒后重试';
  if (n < 3600) {
    const m = Math.floor(n / 60);
    const s = n % 60;
    return '建议 ' + String(m) + ' 分' + (s ? ' ' + String(s) + ' 秒' : '') + '后重试';
  }
  const h = Math.floor(n / 3600);
  const m = Math.floor((n % 3600) / 60);
  return '建议 ' + String(h) + ' 小时' + (m ? ' ' + String(m) + ' 分' : '') + '后重试';
}
globalThis.mrlRetryLabel = mrlRetryLabel; /* wb-export */

function limitRowHtml(row) {
  const r = row || {};
  const observe = !!(typeof mrlView !== 'undefined' && mrlView && mrlView.policy && mrlView.policy.only_observe);
  const free = !!r.zero_rate;
  const rateCell = free
    ? '<span class="tag ok">免费</span>'
    : (r.has_rate && r.rate !== '' && r.rate != null ? '×' + esc(String(r.rate)) : '<span class="ml-dim">未知</span>');
  const srcCell = (r.source === 'manual'
    ? '<span class="tag warn">手动</span>'
    : '<span class="tag mute" title="跟随上游只观测：额度到线也不拦截、不改道；只有上游 6004 且配了备用模型才会降级">跟随上游·不拦截</span>') +
    (observe ? ' <span class="tag mute">仅观察</span>' : '');
  const q = r.quota || {};
  const pool = r.pool || {};
  const quotaCell = '<span>' + esc(formatTokenCount(q.token_per_account)) + '</span>' +
    (q.inferred ? ' <span class="tag mute">推算</span>' : '');
  const poolCell = '<span>' + esc(formatTokenCount(pool.quota_tokens)) + '</span>' +
    mrlBarHtml(pool.pct) +
    '<div class="ml-bar-k">已用 ' + esc(formatTokenCount(pool.used_tokens)) +
      ' · 剩 ' + esc(formatTokenCount(pool.remaining_tokens)) +
      ' · ' + mrlPctRaw(pool.pct).toFixed(1) + '%</div>';
  const routable = Number(r.routable_accounts || 0);
  const limited = Math.min(routable, Number(r.limited_accounts || 0));
  const upLimited = Math.min(limited, Number(r.upstream_limited_accounts || 0));
  const localLimited = Math.min(limited, Number(r.local_limited_accounts || 0));
  const avail = Math.max(0, routable - limited);
  const full = routable > 0 && avail === 0;
  const state = observe ? '<span class="tag mute">仅观察</span>'
    : full ? '<span class="tag bad">全部号满</span>'
    : (limited > 0 || r.limit_state === 'partial') ? '<span class="tag warn">部分号满</span>'
    : '<span class="tag ok">正常</span>';
  const qReset = mrlClockLabel(r.quota_reset_at);
  const retry = mrlRetryLabel(r.retry_after_sec);
  const orderLabel = r.limit_order === 'model_first' ? '先换模型' : '先换号';
  const accCell = '<div class="ml-avail"><b>' + String(avail) + '/' + String(routable) + '</b> 可用' +
      (limited ? ' <span class="tag warn">' + String(limited) + ' 满</span>' : '') + '</div>' +
    '<div class="ml-sub">' + state + '</div>' +
    ((upLimited || localLimited)
      ? '<div class="ml-sub">上游 ' + String(upLimited) + ' · 本地 ' + String(localLimited) + '</div>'
      : '') +
    '<div class="ml-sub">模型限流：' + esc(orderLabel) + '</div>' +
    (qReset ? '<div class="ml-sub">最早滚出 ' + esc(qReset) + '</div>' : '') +
    (retry ? '<div class="ml-sub warn">' + esc(retry) + '</div>' : '');
  return '<tr data-key="' + esc(mrlKey(r)) + '">' +
    '<td><span class="realm-tag">' + esc(mrlRealmLabel(r.realm)) + '</span></td>' +
    '<td><div class="ml-nm">' + esc(String(r.model || '(整域)')) + '</div>' +
      (r.note ? '<div class="ml-dim">' + esc(String(r.note)) + '</div>' : '') + '</td>' +
    '<td class="num">' + rateCell + '</td>' +
    '<td>' + srcCell + '</td>' +
    '<td class="num">' + esc(mrlWindowLabel(r.window_sec || q.window_sec)) + '</td>' +
    '<td class="num">' + quotaCell + '</td>' +
    '<td>' + poolCell + '</td>' +
    '<td>' + accCell + '</td>' +
    '<td>' + chainHtml(r.chain, r.chain_source) +
      (r.degrading ? ' <span class="tag mute">降级中</span>' : '') + '</td>' +
    '<td class="c-acts"><button class="xs" data-act="edit">设限</button></td>' +
  '</tr>';
}
globalThis.limitRowHtml = limitRowHtml; /* wb-export */

/* 账号行的限流来源：上游 6004 / 上游 429 / 本地配额，不能都揉成「吃紧」。 */
function mrlAccountLimitTag(acc) {
  const a = acc || {};
  const src = String(a.limit_source || '');
  const upstream = !!a.upstream_limited || src.indexOf('upstream_') === 0;
  const local = !!a.local_limited;
  const out = [];
  if (upstream) {
    out.push('<span class="tag bad">' + (src === 'upstream_6004' ? '上游 6004' : '上游 429') + '</span>');
  }
  if (local) out.push('<span class="tag warn">本地配额</span>');
  return out.length ? out.join(' ') : '<span class="tag ok">正常</span>';
}
globalThis.mrlAccountLimitTag = mrlAccountLimitTag; /* wb-export */

/* 展开行：账号明细。超过 8 个默认只给前 8 个，后面点「展开全部」。 */
function limitDetailHtml(row, showAll) {
  const r = row || {};
  const list = Array.isArray(r.accounts) ? r.accounts : [];
  const cut = showAll ? list.length : Math.min(list.length, 8);
  const cells = list.slice(0, cut).map(a => {
    const acc = a || {};
    const limited = mrlAccountLimitTag(acc);
    const routable = acc.routable ? '' : ' <span class="tag mute">不可路由</span>';
    const why = acc.reason ? '<div class="ml-why">' + esc(String(acc.reason)) + '</div>' : '';
    const accReset = mrlClockLabel(acc.quota_reset_at);
    const usedCredit = Number(acc.credit_samples || 0) > 0 ? fmtCredit(acc.credits) : '—';
    return '<tr>' +
      '<td>' + remarkName(acc.uid, esc(String(acc.uid || '')) +
        (acc.nickname ? ' ' + esc(String(acc.nickname)) : '')) + routable + '</td>' +
      '<td class="num">' + esc(formatTokenCount(acc.tokens)) + '</td>' +
      '<td class="num">' + esc(formatTokenCount(acc.remaining_tokens)) + '</td>' +
      '<td class="num">' + mrlPctRaw(acc.pct).toFixed(1) + '%</td>' +
      '<td>' + limited + why + '</td>' +
      '<td>' + esc(mrlUntilLabel(acc.until)) +
        (accReset ? '<div class="ml-sub">额度滚出 ' + esc(accReset) + '</div>' : '') + '</td>' +
      '<td class="num">' + esc(usedCredit) + '</td>' +
      '<td class="num">' + esc(acc.credits_left == null ? '—' : String(acc.credits_left)) + '</td>' +
    '</tr>';
  }).join('');
  const table = list.length
    ? '<table class="ml-acct"><thead><tr><th>账号</th><th class="num">已用</th><th class="num">剩余</th>' +
      '<th class="num">占比</th><th>状态</th><th>冷却至</th><th class="num">已用积分</th><th class="num">剩余积分</th></tr></thead><tbody>' +
      cells + '</tbody></table>'
    : '<div class="hint">这个模型当前没有账号明细</div>';
  const more = list.length > 8
    ? (showAll
      ? '<button class="xs" data-acc="less">收起</button>'
      : '<button class="xs" data-acc="more">展开全部 ' + String(list.length) + ' 个</button>')
    : '';
  return '<tr class="ml-det" data-det="' + esc(mrlKey(r)) + '"><td colspan="10">' + table +
    '<div class="ml-det-foot"><span class="hint">共 ' + String(list.length) + ' 个账号，其中吃紧 ' +
    String(Number(r.limited_accounts || 0)) + ' 个</span><span class="grow"></span>' + more +
    '</div></td></tr>';
}
globalThis.limitDetailHtml = limitDetailHtml; /* wb-export */

/* 单号例外：每行 uid=token，忽略空行与注释；非法行直接丢弃，由后端校验兜底。 */
function mrlAccountOverrides(text) {
  const out = [];
  String(text || '').split(/[\n,，]+/).forEach(line => {
    const s = String(line || '').trim();
    if (!s || s.startsWith('#')) return;
    const i = s.indexOf('=');
    if (i <= 0 || i === s.length - 1) return;
    const uid = s.slice(0, i).trim();
    const tok = Math.round(Number(s.slice(i + 1).trim()));
    if (!uid || !Number.isFinite(tok) || tok <= 0) return;
    out.push({ uid: uid, token_quota: tok });
  });
  return out;
}
globalThis.mrlAccountOverrides = mrlAccountOverrides; /* wb-export */

/* 该行是否显式覆盖了 6004 顺序；没有覆盖时，弹窗显示「跟随全局」而不是把
   当前生效值写成显式值（否则一次保存会把全局默认冻结在这一个模型上）。 */
function mrlExplicitOrder(row) {
  const p = (mrlView && mrlView.policy) || {};
  const realm = String((row && row.realm) || '').toLowerCase();
  const model = String((row && row.model) || '').toLowerCase();
  for (const o of (p.overrides || [])) {
    if (String(o.realm || '').toLowerCase() === realm && String(o.model || '').toLowerCase() === model) {
      return o.limit_order || '';
    }
  }
  return '';
}
globalThis.mrlExplicitOrder = mrlExplicitOrder; /* wb-export */

/* 表单 → policy upsert 的 limit 体（预览与保存共用同一份口径）。 */
function policyPayload(f) {
  const src = f || {};
  const chain = String(src.chain || '').split(/[\n,，]+/).map(s => s.trim()).filter(Boolean);
  const num = (v, min) => {
    const n = Number(v || 0);
    if (!Number.isFinite(n)) return min;
    return n < min ? min : n;
  };
  const tok = Math.round(num(src.token_quota_per_account, 0));
  const pct = Math.min(100, Math.round(num(src.token_quota_pct, 0)));
  return {
    realm: String(src.realm || '').trim(),
    model: String(src.model || '').trim(),
    source: src.source === 'manual' ? 'manual' : 'follow',
    window_sec: Math.round(num(src.window_sec, 0)),
    token_quota_per_account: tok,
    token_quota_pct: pct,
    credit_quota_per_account: num(src.credit_quota_per_account, 0),
    credit_quota_per_pool: num(src.credit_quota_per_pool, 0),
    on_hit: src.on_hit || 'degrade',
    limit_order: src.limit_order || '',
    account_overrides: mrlAccountOverrides(src.account_overrides),
    chain_mode: src.chain_mode || 'off',
    chain: chain,
    note: String(src.note || '').trim(),
  };
}
globalThis.policyPayload = policyPayload; /* wb-export */
/* 行排序：池级已用额度降序优先（一眼看到谁在烧钱），已用相同按剩余可用额度升序
   （与后端 sortRows 同口径）。 */
function mrlSortRows(rows) {
  return rows.slice().sort((a, b) => {
    const pa = a && a.pool || {}, pb = b && b.pool || {};
    if (Number(pa.used_tokens || 0) !== Number(pb.used_tokens || 0)) {
      return Number(pb.used_tokens || 0) - Number(pa.used_tokens || 0);
    }
    if (Number(pa.remaining_tokens || 0) !== Number(pb.remaining_tokens || 0)) {
      return Number(pa.remaining_tokens || 0) - Number(pb.remaining_tokens || 0);
    }
    return String((a && a.full_name) || (a && a.model) || '').localeCompare(String((b && b.full_name) || (b && b.model) || ''));
  });
}
globalThis.mrlSortRows = mrlSortRows; /* wb-export */
// <<< modellimits-pure

/* 汇总卡：每域一张（账号 / 可路由 / 剩余积分 / 吃紧模型 / 降级中模型），
   外加一张全局卡（窗口 tokens 与请求数）。 */
function mrlStatCell(k, val, cls) {
  return '<div class="ml-sc-f"><div class="ml-sc-k">' + esc(k) + '</div><div class="ml-sc-v' +
    (cls ? ' ' + cls : '') + '">' + esc(val) + '</div></div>';
}
globalThis.mrlStatCell = mrlStatCell; /* wb-export */

function mrlCredit(v) {
  const n = Number(v || 0);
  if (!Number.isFinite(n)) return '0';
  return n >= 1000 ? formatTokenCount(n) : String(Math.round(n * 10) / 10);
}
globalThis.mrlCredit = mrlCredit; /* wb-export */

function mrlFirstWindow() {
  const rows = (mrlView && mrlView.rows) || [];
  for (let i = 0; i < rows.length; i++) {
    if (rows[i] && rows[i].window_sec) return rows[i].window_sec;
  }
  return 86400;
}
globalThis.mrlFirstWindow = mrlFirstWindow; /* wb-export */

function mrlSummaryCard(realm, s) {
  const sum = s || {};
  const limited = Number(sum.limited_models || 0);
  const degrading = Number(sum.degrading_models || 0);
  return '<div class="ml-sc">' +
    '<div class="ml-sc-hd"><span class="realm-tag">' + esc(mrlRealmLabel(realm)) + '</span>' +
      '<span class="ml-sc-nm">' + String(Number(sum.models || 0)) + ' 个模型</span></div>' +
    '<div class="ml-sc-gd">' +
      mrlStatCell('可用 / 总账号', String(Number(sum.routable || 0)) + ' / ' + String(Number(sum.accounts || 0)), '') +
      mrlStatCell('剩余积分', mrlCredit(sum.credits), '') +
      mrlStatCell('受限模型', String(limited), limited ? 'warn' : '') +
      mrlStatCell('降级中', String(degrading), degrading ? 'warn' : '') +
      mrlStatCell('模型数', String(Number(sum.models || 0)), '') +
    '</div></div>';
}
globalThis.mrlSummaryCard = mrlSummaryCard; /* wb-export */

function mrlTotalsCard(t) {
  const tot = t || {};
  const limited = Number(tot.limited_models || 0);
  const degrading = Number(tot.degrading_models || 0);
  return '<div class="ml-sc">' +
    '<div class="ml-sc-hd"><span class="tag mute">全局</span>' +
      '<span class="ml-sc-nm">窗口 ' + esc(mrlWindowLabel(mrlFirstWindow())) + ' · 共 ' +
      String(Number(tot.models || 0)) + ' 个模型</span></div>' +
    '<div class="ml-sc-gd">' +
      mrlStatCell('窗口 tokens', formatTokenCount(tot.tokens), '') +
      mrlStatCell('窗口请求', String(Number(tot.requests || 0)), '') +
      mrlStatCell('受限模型', String(limited), limited ? 'warn' : '') +
      mrlStatCell('降级中模型', String(degrading), degrading ? 'warn' : '') +
      mrlStatCell('可用 / 总账号', String(Number(tot.routable || 0)) + ' / ' + String(Number(tot.accounts || 0)), '') +
      mrlStatCell('剩余积分', mrlCredit(tot.credits), '') +
    '</div></div>';
}
globalThis.mrlTotalsCard = mrlTotalsCard; /* wb-export */

function renderMrlSummary() {
  const box = $('mrlSummary');
  if (!box) return;
  const v = mrlView;
  if (!v) { setHTML(box, ''); return; }
  const summary = v.summary || {};
  const realms = (v.realms && v.realms.length) ? v.realms.slice() : Object.keys(summary);
  const cards = realms.map(r => mrlSummaryCard(r, summary[r] || {}));
  cards.push(mrlTotalsCard(v.totals || {}));
  setHTML(box, cards.join(''));
}
globalThis.renderMrlSummary = renderMrlSummary; /* wb-export */

/* 工具条：预设下拉与域过滤的选项跟着后端给的 View 走。 */
function syncMrlMode() {
  const box = $('mrlMode');
  if (!box) return;
  const observe = !!((mrlView && mrlView.policy && mrlView.policy.only_observe));
  box.querySelectorAll('button[data-mode]').forEach(btn => {
    const on = (btn.dataset.mode === 'observe') === observe;
    btn.classList.toggle('on', on);
    btn.classList.toggle('observe', on && observe);
  });
}
globalThis.syncMrlMode = syncMrlMode; /* wb-export */

function syncMrlPresets() {
  const sel = $('mrlPreset');
  if (!sel) return;
  const presets = (mrlView && mrlView.presets) || [];
  const cur = String((mrlView && mrlView.policy && mrlView.policy.preset) || 'follow');
  sel.innerHTML = presets.length
    ? presets.map(p => '<option value="' + esc(String(p.id)) + '">' + esc(String(p.name || p.id)) + '</option>').join('')
    : '<option value="follow">跟随上游</option>';
  sel.value = cur;
  const hit = presets.find(p => String(p.id) === cur);
  sel.title = hit && hit.note ? String(hit.note) : '';
}
globalThis.syncMrlPresets = syncMrlPresets; /* wb-export */

function syncMrlOrder() {
  const sel = $('mrlOrder');
  if (!sel) return;
  const def = ((mrlView && mrlView.policy && mrlView.policy.default) || {}).limit_order || 'account_first';
  sel.value = def === 'model_first' ? 'model_first' : 'account_first';
}
globalThis.syncMrlOrder = syncMrlOrder; /* wb-export */

function syncMrlRealmOptions() {
  const sel = $('mrlRealm');
  if (!sel) return;
  const realms = (mrlView && mrlView.realms && mrlView.realms.length) ? mrlView.realms.slice() : ['cn', 'global'];
  sel.innerHTML = ['<option value="all">全部域</option>'].concat(
    realms.map(r => '<option value="' + esc(String(r)) + '">' + esc(mrlRealmLabel(r)) + '</option>')).join('');
  if (mrlRealm !== 'all' && realms.indexOf(mrlRealm) < 0) mrlRealm = 'all';
  sel.value = mrlRealm;
}
globalThis.syncMrlRealmOptions = syncMrlRealmOptions; /* wb-export */

function syncMrlDlgRealms() {
  const sel = $('mrlDlgRealm');
  if (!sel) return;
  const realms = (mrlView && mrlView.realms && mrlView.realms.length) ? mrlView.realms.slice() : ['cn', 'global'];
  sel.innerHTML = realms.map(r => '<option value="' + esc(String(r)) + '">' + esc(mrlRealmLabel(r)) + '</option>').join('');
}
globalThis.syncMrlDlgRealms = syncMrlDlgRealms; /* wb-export */

/* 行的筛选：域 + 搜索词 + 仅看吃紧 + 仅看手动。 */
function mrlFilteredRows() {
  const rows = (mrlView && mrlView.rows) || [];
  const q = String(mrlQ || '').trim().toLowerCase();
  const out = [];
  rows.forEach(row => {
    if (!row) return;
    if (mrlRealm !== 'all' && String(row.realm || '') !== mrlRealm) return;
    if (mrlTightOnly && !(row.degrading || row.limit_state === 'partial' || row.limit_state === 'locked' || Number(row.limited_accounts || 0) > 0)) return;
    if (mrlManualOnly && row.source !== 'manual') return;
    if (q) {
      const hay = (String(row.model || '') + ' ' + String(row.full_name || '') + ' ' + String(row.realm || '')).toLowerCase();
      if (hay.indexOf(q) < 0) return;
    }
    out.push(row);
  });
  return mrlSortRows(out);
}
globalThis.mrlFilteredRows = mrlFilteredRows; /* wb-export */

function renderMrlRows() {
  const tb = $('mrlBody');
  if (!tb) return;
  const total = ((mrlView && mrlView.rows) || []).length;
  if (!mrlView) {
    setHTML(tb, '<tr><td colspan="10"><div class="empty"><div class="big">还没有数据</div>后端还没返回限流视图</div></td></tr>');
    return;
  }
  mrlRows = mrlFilteredRows();
  const gen = mrlView.generated ? fmtLocalDateTime(parseAPITime(mrlView.generated)) : '';
  $('mrlTblNote').textContent = (mrlRows.length === total ? String(total) + ' 个模型' : String(mrlRows.length) + ' / ' + String(total) + ' 个模型') +
    (gen ? ' · 生成于 ' + gen : '');
  if (!mrlRows.length) {
    setHTML(tb, '<tr><td colspan="10"><div class="empty"><div class="big">没有匹配的模型</div>换个筛选条件，或点「刷新」重新取一次</div></td></tr>');
    return;
  }
  setHTML(tb, mrlRows.map(row => {
    const key = mrlKey(row);
    return limitRowHtml(row) + (mrlExpanded.has(key) ? limitDetailHtml(row, mrlShowAll.has(key)) : '');
  }).join(''));
}
globalThis.renderMrlRows = renderMrlRows; /* wb-export */

function renderMrlFoot() {
  const box = $('mrlFoot');
  if (!box) return;
  const parts = [];
  const fb = mrlFallback || {};
  const keys = Object.keys(fb);
  if (keys.length) parts.push('备用模型路由表：' + keys.map(k => k + ' → ' + fb[k]).join('，'));
  const notes = (mrlView && mrlView.notes) || [];
  notes.forEach(n => parts.push(String(n)));
  // 口径说明常驻脚注：窗口边界与额度恢复不是一回事，不写清楚就会被读成「到点就有额度」。
  parts.push('窗口口径：按整点小时桶近似；「最早滚出时间」只表示最早有多少额度离开窗口，不等于到点就恢复（上游从该号该模型第一次请求起算，滚动 24 小时）');
  box.textContent = parts.join(' · ');
}
globalThis.renderMrlFoot = renderMrlFoot; /* wb-export */

function mrlEventSourceLabel(src) {
  switch (String(src || '')) {
    case MRL_EVENT_SOURCE.upstream6004: return '<span class="tag bad">上游 6004</span>';
    case MRL_EVENT_SOURCE.upstream429: return '<span class="tag bad">上游 429</span>';
    case MRL_EVENT_SOURCE.localQuota: return '<span class="tag warn">本地配额</span>';
    case MRL_EVENT_SOURCE.localHold: return '<span class="tag warn">本地拦截</span>';
    case MRL_EVENT_SOURCE.poolCredit: return '<span class="tag warn">池级积分</span>';
    default: return '<span class="tag mute">' + esc(String(src || '未知')) + '</span>';
  }
}
globalThis.mrlEventSourceLabel = mrlEventSourceLabel; /* wb-export */

function mrlEventSuggested(ev) {
  if (String((ev && ev.source) || '') !== MRL_EVENT_SOURCE.upstream6004) return 0;
  const tokens = Number((ev && ev.tokens) || 0);
  return tokens > 0 ? Math.max(1, Math.floor(tokens * 0.95)) : 0;
}
globalThis.mrlEventSuggested = mrlEventSuggested; /* wb-export */

function renderMrlEvents() {
  const tb = $('mrlEventBody');
  if (!tb) return;
  const list = Array.isArray(mrlEvents) ? mrlEvents.slice(0, 30) : [];
  const note = $('mrlEventNote');
  if (note) note.textContent = list.length ? '最近 ' + String(list.length) + ' 条' : '';
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">还没有限流事件</div>' +
      '真实上游 6004 / 429 或本地 429 触发后会记录在这里</div></td></tr>';
    return;
  }
  tb.innerHTML = list.map(ev => {
    const e = ev || {};
    const reset = mrlUntilLabel(e.reset_at);
    const reason = String(e.reason || '');
    const shown = reason.length > 120 ? reason.slice(0, 120) + '…' : reason;
    const sug = mrlEventSuggested(e);
    const cnt = Math.max(1, Math.floor(Number(e.count || 0)));
    const tokText = Number(e.tokens || 0) > 0 ? formatTokenCount(e.tokens) : '—';
    const tokCell = tokText === '—'
      ? '<span class="ml-dim">—</span>'
      : (String(e.scope || '') === 'pool' ? '<span class="ml-dim">池</span> ' : '') + esc(tokText);
    const btn = sug > 0
      ? '<button class="xs" data-mrl-suggest="1" data-realm="' + esc(String(e.realm || '')) +
        '" data-model="' + esc(String(e.model || '')) + '" data-uid="' + esc(String(e.uid || '')) +
        '" data-quota="' + String(sug) + '" title="按触发时已用的 95% 生成单号例外">应用 ' +
        esc(formatTokenCount(sug)) + '</button>'
      : '<span class="ml-dim">—</span>';
    return '<tr>' +
      '<td>' + esc(mrlUntilLabel(e.at)) + '</td>' +
      '<td><span class="realm-tag">' + esc(mrlRealmLabel(e.realm)) + '</span></td>' +
      '<td>' + esc(String(e.model || '')) + '</td>' +
      '<td>' + esc(String(e.uid || '—')) + '</td>' +
      '<td>' + mrlEventSourceLabel(e.source) + '</td>' +
      '<td class="num">' + String(cnt) + '</td>' +
      '<td class="num">' + tokCell + '</td>' +
      '<td class="num">' + esc(Number(e.credit_samples || 0) > 0 ? fmtCredit(e.credits) : '—') + '</td>' +
      '<td>' + esc(reset || '—') + (shown ? '<div class="ml-why" title="' + esc(reason) + '">' + esc(shown) + '</div>' : '') + '</td>' +
      '<td>' + btn + '</td>' +
      '</tr>';
  }).join('');
}
globalThis.renderMrlEvents = renderMrlEvents; /* wb-export */

async function applyMrlSuggestion(btn) {
  const realm = btn.dataset.realm || '';
  const model = btn.dataset.model || '';
  const uid = btn.dataset.uid || '';
  const quota = Number(btn.dataset.quota || 0);
  if (!realm || !model || !uid || !(quota > 0)) return;
  if (!confirm('把 ' + uid + ' 在 ' + model + ' 上的单号配额设为 ' + formatTokenCount(quota) + '？')) return;
  let d;
  try {
    d = await api('model_limits/policy', {
      method: 'POST',
      body: JSON.stringify({ op: 'account_quota', realm, model, uid, token_quota: quota }),
    });
  } catch (e) {
    toast('应用建议配额失败：' + e.message, 'err');
    return;
  }
  toast('已写入单号例外：' + uid + ' = ' + formatTokenCount(quota), 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}
globalThis.applyMrlSuggestion = applyMrlSuggestion; /* wb-export */

function applyMrlView(v) {
  mrlView = v || null;
  syncMrlMode();
  syncMrlPresets();
  syncMrlOrder();
  syncMrlRealmOptions();
  renderMrlSummary();
  renderMrlRows();
  renderMrlFoot();
  renderMrlEvents();
}
globalThis.applyMrlView = applyMrlView; /* wb-export */

/* 轮询时传 quiet=true：失败保留上一屏数字（闪成空态比过期数字更糟）。 */
async function loadModelLimits(quiet) {
  const tb = $('mrlBody');
  const gen = ++mrlLoadSeq;
  if (!quiet && !mrlView && tb) tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">读取中…</div></div></td></tr>';
  let d;
  try {
    d = await api('model_limits' + (quiet ? '' : '?refresh=1'));
  } catch (e) {
    if (gen !== mrlLoadSeq) return;
    if (!quiet && tb) tb.innerHTML = '<tr><td colspan="10"><div class="empty"><div class="big">读取失败</div>' + esc(e.message) + '</div></td></tr>';
    return;
  }
  if (gen !== mrlLoadSeq) return;
  mrlFallback = d.fallback || {};
  mrlEvents = Array.isArray(d.events) ? d.events : [];
  applyMrlView(d.view || null);
}
globalThis.loadModelLimits = loadModelLimits; /* wb-export */

/* 找到这一行当前生效的那层限流设置（域+模型 > 域 > 模型 > 全局默认）。 */
function mrlLimitOf(realm, model) {
  const pol = (mrlView && mrlView.policy) || {};
  const list = pol.overrides || [];
  const pick = (r, m) => list.find(l => String(l.realm || '') === r && String(l.model || '') === m);
  const exact = pick(String(realm || ''), String(model || ''));
  if (exact) return { limit: exact, scope: '域+模型' };
  const byRealm = pick(String(realm || ''), '');
  if (byRealm) return { limit: byRealm, scope: '仅域' };
  const byModel = pick('', String(model || ''));
  if (byModel) return { limit: byModel, scope: '仅模型' };
  return { limit: pol.default || null, scope: '全局默认' };
}
globalThis.mrlLimitOf = mrlLimitOf; /* wb-export */

function openMrlDlg(row) {
  mrlEditing = row || null;
  syncMrlDlgRealms();
  const realm = row ? String(row.realm || '') : (mrlRealm !== 'all' ? mrlRealm : 'cn');
  const model = row ? String(row.model || '') : '';
  const found = mrlLimitOf(realm, model);
  const lim = found.limit || {};
  $('mrlDlgTitle').textContent = row ? '设置额度与降级 · ' + (row.model || '(整域)') : '新增额度与降级';
  $('mrlDlgSub').textContent = '当前继承「' + found.scope + '」；保存后只影响「' +
    realm + (model ? ' + ' + model : ' 整域') + '」这一层。单账号配额 = 每个号各自上限；本模型号池总配额（积分）= 这个模型所有号合计。';
  $('mrlDlgRealm').value = realm;
  $('mrlDlgModel').value = model;
  $('mrlDlgSource').value = lim.source === 'manual' ? 'manual' : 'follow';
  $('mrlDlgOnHit').value = lim.on_hit || 'degrade';
  $('mrlDlgChainMode').value = lim.chain_mode || 'fallback';
  $('mrlDlgOrder').value = mrlExplicitOrder(row);
  $('mrlDlgWindow').value = lim.window_sec ? String(lim.window_sec) : '86400';
  $('mrlDlgTok').value = lim.token_quota_per_account ? String(lim.token_quota_per_account) : '0';
  $('mrlDlgTokPct').value = lim.token_quota_pct ? String(lim.token_quota_pct) : '0';
  $('mrlDlgCreditAcc').value = lim.credit_quota_per_account ? String(lim.credit_quota_per_account) : '0';
  $('mrlDlgCreditPool').value = lim.credit_quota_per_pool ? String(lim.credit_quota_per_pool) : '0';
  $('mrlDlgNote').value = lim.note || '';
  $('mrlDlgChain').value = (lim.chain || []).join('\n');
  $('mrlDlgAccOverrides').value = (lim.account_overrides || []).map(o => String(o.uid || '') + '=' + String(o.token_quota || 0)).join('\n');
  syncMrlDlgLinked();
  renderMrlDraftPreview();
  $('mrlVeil').classList.add('on');
}
globalThis.openMrlDlg = openMrlDlg; /* wb-export */

/* 全满选 429 = 不用备用模型：备用来源和手动链一起置灰，和后端 hold 语义一致。
   6004 顺序仍保留：它决定“单个号被限流时先换号还是先换模型”，不是全满动作。 */
function syncMrlDlgLinked() {
  const chainMode = $('mrlDlgChainMode');
  const chain = $('mrlDlgChain');
  const hold = $('mrlDlgOnHit').value === 'hold';
  const modeField = $('mrlDlgChainModeField');
  const chainField = $('mrlDlgChainField');
  if (hold) {
    if (!chain.disabled) {
      chain.dataset.holdValue = chain.value;
      chain.value = '';
    }
    chain.disabled = true;
    chain.placeholder = '已选 429，不使用备用模型';
    chainMode.disabled = true;
    if (modeField) modeField.classList.add('is-disabled');
    if (chainField) chainField.classList.add('is-disabled');
    const mf = $('mrlDlgOrderModelFirst');
    if (mf) {
      mf.disabled = true;
      if ($('mrlDlgOrder').value === 'model_first') {
        $('mrlDlgOrder').dataset.holdValue = 'model_first';
        $('mrlDlgOrder').value = 'account_first';
      }
    }
    $('mrlDlgChainModeHint').textContent = '已选择直接返回 429，因此不使用备用模型。';
    $('mrlDlgChainHint').textContent = '已选 429，不使用备用模型。';
    $('mrlDlgOrderHint').textContent = '429 不使用备用模型，6004 只能先换号。';
    syncMrlSourceHint();
    return;
  }
  if (chain.disabled && chain.dataset.holdValue != null) {
    chain.value = chain.dataset.holdValue;
    delete chain.dataset.holdValue;
  }
  chain.disabled = false;
  chain.placeholder = '例如：deepseek-v4-flash, hy4flash-free';
  chainMode.disabled = false;
  const mf = $('mrlDlgOrderModelFirst');
  if (mf) {
    mf.disabled = false;
    if ($('mrlDlgOrder').dataset.holdValue) {
      $('mrlDlgOrder').value = $('mrlDlgOrder').dataset.holdValue;
      delete $('mrlDlgOrder').dataset.holdValue;
    }
  }
  if (modeField) modeField.classList.remove('is-disabled');
  if (chainField) chainField.classList.remove('is-disabled');
  $('mrlDlgOrderHint').textContent = '仅上游 6004 生效；本地配额到顶直接跳过该号。';
  if (!chainMode.value || chainMode.value === 'off') chainMode.value = 'fallback';
  syncMrlSourceHint();
  syncMrlChainModeHint();
  syncMrlChainHint();
}
globalThis.syncMrlDlgLinked = syncMrlDlgLinked; /* wb-export */

function syncMrlSourceHint() {
  const hint = $('mrlDlgSourceHint');
  if (!hint) return;
  const source = $('mrlDlgSource').value;
  const pass = $('mrlDlgOnHit').value === 'passthrough';
  if (source !== 'manual') {
    hint.textContent = '只统计，不跳过账号，也不返回本地 429。';
  } else if (pass) {
    hint.textContent = '放行：本地不跳过任何号，也不返回本地 429；右侧「全满动作」不生效。';
  } else {
    hint.textContent = '启用后，超额号在选号前被跳过；所有号都满了，再执行右侧「当所有账号都不可用时」的动作。';
  }
}
globalThis.syncMrlSourceHint = syncMrlSourceHint; /* wb-export */

function syncMrlChainModeHint() {
  const hint = $('mrlDlgChainModeHint');
  if (!hint) return;
  const mode = $('mrlDlgChainMode').value;
  if (mode === 'fallback') {
    hint.textContent = '用 config.json 的 pool.model_fallback 路由表；本页不提供编辑，自定义顺序优先。';
  } else if (mode === 'zero') {
    hint.textContent = '自动按倍率挑：优先 0 倍率（免费）模型，自定义顺序优先。';
  } else if (mode === 'auto') {
    hint.textContent = '自动按倍率挑：优先免费，其次最便宜的付费模型；自定义顺序优先。';
  } else {
    hint.textContent = '不使用备用模型；全满或 6004 无链时直接 429。';
  }
}
globalThis.syncMrlChainModeHint = syncMrlChainModeHint; /* wb-export */

function syncMrlChainHint() {
  const hint = $('mrlDlgChainHint');
  if (!hint) return;
  const chainEl = $('mrlDlgChain');
  if (chainEl.value.trim()) {
    hint.textContent = '当前生效：自定义顺序；上面的「备用模型来源」不生效。';
  } else {
    hint.textContent = '逗号或换行分隔；留空就按上面的「备用模型来源」自动匹配。';
  }
}
globalThis.syncMrlChainHint = syncMrlChainHint; /* wb-export */

/* 本地草稿预览：不调后端，字段一改就更新；点「预览」时再用后端结果覆盖，
   这样用户不用先保存也能看到「保存后会怎样」。 */
function mrlRowOf(realm, model) {
  const rows = (mrlView && mrlView.rows) || [];
  return rows.find(r => String(r.realm || '') === String(realm || '') &&
    String(r.model || '').toLowerCase() === String(model || '').toLowerCase()) || null;
}
globalThis.mrlRowOf = mrlRowOf; /* wb-export */

function mrlDraftPreview() {
  const f = readMrlForm();
  const row = mrlRowOf(f.realm, f.model);
  const routable = row ? Number(row.routable_accounts || 0) : 0;
  const accounts = row && Array.isArray(row.accounts) ? row.accounts : [];
  const tok = Math.max(0, Math.round(Number(f.token_quota_per_account || 0)));
  const inferred = tok <= 0;
  const pctIn = Math.min(100, Math.max(0, Math.round(Number(f.token_quota_pct || 0))));
  let base = inferred
    ? Number((row && row.quota && row.quota.token_per_account) || (f.realm === 'global' ? 100000000 : 200000000))
    : tok;
  const savedPct = Number((row && row.quota && row.quota.token_quota_pct) || 0);
  if (inferred && savedPct > 0) base = Math.round(base * 100 / savedPct);
  const per = pctIn > 0 ? Math.round(base * pctIn / 100) : base;
  const ovs = {};
  mrlAccountOverrides(f.account_overrides).forEach(o => { ovs[o.uid] = Number(o.token_quota || 0); });
  let poolQuota = 0;
  let overCount = 0;
  let excluded = 0;
  const hasOverrides = Object.keys(ovs).length > 0;
  accounts.forEach(a => {
    if (!a || !a.routable) return;
    const q = ovs[a.uid] > 0 ? ovs[a.uid] : per;
    if (ovs[a.uid] > 0) overCount++;
    if (hasOverrides) poolQuota += q;
    if (q > 0 && Number(a.tokens || 0) >= q) excluded++;
  });
  if (!hasOverrides) poolQuota = per * routable;
  if (!poolQuota) poolQuota = per * routable;
  const used = Number((row && row.pool && row.pool.used_tokens) || 0);
  const pct = poolQuota > 0 ? used / poolQuota * 100 : 0;
  const noFallback = f.on_hit === 'hold' || f.chain_mode === 'off';
  const chain = noFallback ? [] : String(f.chain || '').split(/[\n,，]+/).map(s => s.trim()).filter(Boolean);
  let chainSource = chain.length ? 'manual' : 'none';
  let steps = chain.map(m => ({ model: m }));
  if (!noFallback && !chain.length && f.chain_mode === 'fallback') {
    const key = f.realm + ':' + f.model;
    const target = (mrlFallback || {})[key] || (mrlFallback || {})[f.model];
    if (target) { steps = [{ model: target }]; chainSource = 'fallback'; }
  }
  if (!noFallback && !chain.length && (f.chain_mode === 'auto' || f.chain_mode === 'zero') && row &&
      Array.isArray(row.chain) && String(row.chain_source || '').startsWith('auto')) {
    steps = row.chain;
    chainSource = row.chain_source || 'auto';
  }
  let state = 'ok';
  if (routable > 0 && excluded >= routable) state = 'locked';
  else if (excluded > 0) state = 'partial';
  return {
    realm: f.realm, model: f.model, limit: {
      source: f.source, on_hit: f.on_hit, chain_mode: f.chain_mode,
      limit_order: f.limit_order, window_sec: Number(f.window_sec || 0),
      token_quota_per_account: tok, token_quota_pct: pctIn,
      account_overrides: Object.keys(ovs).map(uid => ({ uid: uid, token_quota: ovs[uid] })),
    },
    quota: { token_per_account: per, token_quota_pct: pctIn, inferred: inferred, window_sec: Number(f.window_sec || 0) },
    pool: { quota_tokens: poolQuota, used_tokens: used, pct: pct },
    routable_accounts: routable, limited_accounts: excluded, limit_state: state, limit_order: f.limit_order || 'account_first',
    chain: steps, chain_source: chainSource, degrading: false, _overCount: overCount,
  };
}
globalThis.mrlDraftPreview = mrlDraftPreview; /* wb-export */

function renderMrlDraftPreview() {
  const box = $('mrlPreview');
  if (!box) return;
  renderMrlPreview(mrlDraftPreview());
}
globalThis.renderMrlDraftPreview = renderMrlDraftPreview; /* wb-export */

function readMrlForm() {
  return {
    realm: $('mrlDlgRealm').value,
    model: $('mrlDlgModel').value,
    source: $('mrlDlgSource').value,
    on_hit: $('mrlDlgOnHit').value,
    chain_mode: $('mrlDlgChainMode').value,
    limit_order: $('mrlDlgOrder').value,
    account_overrides: $('mrlDlgAccOverrides').value,
    window_sec: $('mrlDlgWindow').value,
    token_quota_per_account: $('mrlDlgTok').value,
    token_quota_pct: $('mrlDlgTokPct').value,
    credit_quota_per_account: $('mrlDlgCreditAcc').value,
    credit_quota_per_pool: $('mrlDlgCreditPool').value,
    note: $('mrlDlgNote').value,
    chain: $('mrlDlgChain').value,
  };
}
globalThis.readMrlForm = readMrlForm; /* wb-export */

async function saveMrlLimit() {
  const body = policyPayload(readMrlForm());
  if (!body.realm) { toast('先选域', 'err'); return; }
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'upsert', limit: body }) });
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
    return;
  }
  $('mrlVeil').classList.remove('on');
  toast('已保存 ' + (body.model || body.realm + ' 整域') + ' 的限流设置', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}
globalThis.saveMrlLimit = saveMrlLimit; /* wb-export */

/* 恢复默认：把整份策略打回「跟随上游」（后端 op=reset）。
   动的是全部手动覆盖与手动降级链，所以先问一句——问不出来就别动。 */
async function resetMrlPolicy() {
  if (!confirm('恢复默认策略？所有手动限流覆盖与手动降级链都会被清空，回到「跟随上游」。此操作不可撤销。')) return;
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'reset' }) });
  } catch (e) {
    toast('恢复默认失败：' + e.message, 'err');
    return;
  }
  toast('已恢复默认策略', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}
globalThis.resetMrlPolicy = resetMrlPolicy; /* wb-export */

async function deleteMrlLimit() {
  const body = policyPayload(readMrlForm());
  if (!body.realm) { toast('先选域', 'err'); return; }
  if (!confirm('删除 ' + (body.model || body.realm + ' 整域') + ' 这一层的覆盖？删掉后回落到上一层（域 / 全局默认）。')) return;
  let d;
  try {
    d = await api('model_limits/policy', { method: 'POST', body: JSON.stringify({ op: 'delete', realm: body.realm, model: body.model }) });
  } catch (e) {
    toast('删除失败：' + e.message, 'err');
    return;
  }
  $('mrlVeil').classList.remove('on');
  toast('已删除覆盖', 'ok');
  if (d && d.view) applyMrlView(d.view); else loadModelLimits(true);
}
globalThis.deleteMrlLimit = deleteMrlLimit; /* wb-export */

function renderMrlPreview(p) {
  const pv = p || {};
  const lim = pv.limit || {};
  const q = pv.quota || {};
  const pool = pv.pool || {};
  const globalObserve = !!((mrlView && mrlView.policy && mrlView.policy.only_observe));
  const observe = globalObserve || lim.source !== 'manual';
  const routable = Number(pv.routable_accounts || 0);
  const overCount = Number(pv._overCount != null ? pv._overCount : (lim.account_overrides || []).length);
  const per = Number(q.token_per_account || 0);
  const poolQuota = Number(pool.quota_tokens || 0);
  const used = Number(pool.used_tokens || 0);
  const pct = Number(pool.pct || 0);
  const held = lim.on_hit === 'hold';
  const pass = lim.on_hit === 'passthrough';
  const chainSteps = !held && Array.isArray(pv.chain) ? pv.chain.filter(Boolean) : [];
  const orderText = pv.limit_order === 'model_first' ? '先换模型（保持账号）' : '先换号（保持模型）';
  let whenFull;
  if (lim.on_hit === 'hold') whenFull = '直接返回 429';
  else if (lim.on_hit === 'passthrough') whenFull = '放行，不处理';
  else whenFull = chainSteps.length ? '换备用模型' : '没有备用模型，直接返回 429';
  const winSec = Number(q.window_sec || lim.window_sec || 0);
  const period = winSec === 86400 ? '24 小时' : mrlWindowLabel(winSec);
  const quotaPct = Math.round(Number(q.token_quota_pct || 0));
  const perText = '<b>' + esc(formatTokenCount(per)) + '</b> token' +
    (q.inferred
      ? (quotaPct > 0 ? '（上游 ' + String(quotaPct) + '%）' : '（按上游推算）')
      : (quotaPct > 0 ? '（×' + String(quotaPct) + '%）' : ''));
  const quotaLine = overCount
    ? '单号按各自配额合计，本模型号池 <b>' + esc(formatTokenCount(poolQuota)) + '</b>；' +
      String(routable) + ' 个可用号；本周期已用 <b>' + esc(formatTokenCount(used)) + '</b>（' + pct.toFixed(1) + '%）。'
    : '单号 <b>' + perText + '</b> × <b>' + String(routable) + '</b> 个可用号 = 本模型号池 <b>' +
      esc(formatTokenCount(poolQuota)) + '</b>；本周期已用 <b>' + esc(formatTokenCount(used)) + '</b>（' + pct.toFixed(1) + '%）。';
  const localLine = observe
    ? '只统计，不跳过账号，也不触发本地 429。'
    : pass
      ? '放行，不跳过账号，也不触发本地 429；请求按原选号逻辑继续，由上游自行判断。'
      : '单号用到 <b>' + perText + '</b> 后自动跳过；全部 <b>' + String(routable) +
        '</b> 个号都不可用时，<b>' + esc(whenFull) + '</b>。';
  const chainLine = held
    ? '<span class="tag mute">不使用（429 不使用备用模型）</span>'
    : chainSteps.length
      ? chainHtml(chainSteps, pv.chain_source)
      : '<span class="tag mute">无（直接 429）</span>';
  const chainModeLabel = held ? '不使用（429）' : mrlChainModeLabel(lim.chain_mode || 'fallback');
  const sixLine = esc(orderText) + '；备用来源：' + esc(chainModeLabel) + '；备用链：' + chainLine +
    (!held && pv.limit_order === 'model_first' && chainSteps.length ? '；链走完回原模型换下一个号' : '');
  $('mrlPreview').innerHTML =
    '<div class="ml-pv-hd">保存后会怎样 ' + mrlAvailabilityTag(pv, observe) +
      (pv.degrading ? ' <span class="tag mute">会降级</span>' : '') + '</div>' +
    '<div class="ml-pv-box">' +
      '<div class="ml-pv-line"><b>额度核算：</b>' + quotaLine + '</div>' +
      '<div class="ml-pv-line"><b>限流模式：</b>' + localLine + '</div>' +
      '<div class="ml-pv-line"><b>切换与兜底：</b>' + sixLine + '</div></div>' +
    '<ul class="ml-pv-list">' +
      '<li><b>适用：</b>' + esc(String(pv.realm || '') + (pv.model ? ' · ' + pv.model : ' · 全部模型')) + '</li>' +
      '<li><b>单号独立配额：</b>' + (overCount ? String(overCount) + ' 个号有单独上限' : '未填') + '</li>' +
      '<li><b>统计周期：</b>' + esc(period) + '</li>' +
      (held ? '<li><b>429 行为：</b>不调用上游，直接返回限流错误，并带预计恢复时间。</li>' : '') +
      '<li><b>上游模型限流时：</b>' + esc(orderText) + '</li>' +
    '</ul>';
}
globalThis.renderMrlPreview = renderMrlPreview; /* wb-export */

async function previewMrlLimit() {
  const body = policyPayload(readMrlForm());
  if (!body.realm || !body.model) { toast('预览需要域 + 模型', 'err'); return; }
  const box = $('mrlPreview');
  box.innerHTML = '<div class="hint">推算中…</div>';
  let d;
  try {
    d = await api('model_limits/preview', { method: 'POST', body: JSON.stringify({ realm: body.realm, model: body.model, limit: body }) });
  } catch (e) {
    box.innerHTML = '<div class="hint">预览失败：' + esc(e.message) + '</div>';
    return;
  }
  renderMrlPreview(d.preview || {});
}
globalThis.previewMrlLimit = previewMrlLimit; /* wb-export */

/* 导出：Blob + a.download，文件名带时间戳（同一分钟导出两次也不打架）。 */
function mrlStamp() {
  const d = new Date();
  const p = n => String(n).padStart(2, '0');
  return String(d.getFullYear()) + p(d.getMonth() + 1) + p(d.getDate()) + '-' +
    p(d.getHours()) + p(d.getMinutes()) + p(d.getSeconds());
}
globalThis.mrlStamp = mrlStamp; /* wb-export */

function mrlDownload(name, text, type) {
  const blob = new Blob([text], { type: type });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 2000);
}
globalThis.mrlDownload = mrlDownload; /* wb-export */

async function mrlExport(format) {
  let d;
  try {
    d = await api('model_limits/export', { method: 'POST', body: JSON.stringify({ format: format }) });
  } catch (e) {
    toast('导出失败：' + e.message, 'err');
    return;
  }
  const stamp = mrlStamp();
  if (format === 'markdown') {
    mrlDownload('model_limits_' + stamp + '.md', String(d.markdown || ''), 'text/markdown;charset=utf-8');
    toast('已导出 Markdown', 'ok');
    return;
  }
  mrlDownload('model_limits_' + stamp + '.json', JSON.stringify(d.bundle || {}, null, 2), 'application/json');
  toast('已导出 JSON', 'ok');
}
globalThis.mrlExport = mrlExport; /* wb-export */