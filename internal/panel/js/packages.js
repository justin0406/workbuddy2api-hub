/* packages.js — 积分构成与余额趋势：套餐明细、过期分布、余额曲线
 *
 * 拆自 internal/panel/app.js。模块之间用显式 import/export 协作（依赖来自 `./模块.js`）；
 * 共享状态是各模块导出的 `export let`，入口 app.js 按顺序 import 各模块完成加载。
 */
import { $, api, esc, restOpen } from './core.js';
import { fmtTok } from './usage.js';
import { remarkName, remarkText } from './remarks.js';
/* ── 积分构成 ─────────────────────────────────────────────────────── */
// 套餐标签（后端 pool.ClassifyPlan 判定，unknown 不显示）：一眼看出该指望哪个号。
export const PLAN_LABELS = { free: '免费版', trial: '体验版', activity: '活动号', standard: '标准版' };
/* 一个账号的余额是若干积分包之和。包按来源命名（「国内运营裂变包」「拉新权益包」
   「个人体验版」…），面额从 6 到 1500 不等，且**按次发放**。所以两个任务完成度
   完全一致的账号，余额可能差上千——差别只在包里。这里把逐包明细摊开，并给每个
   包名一个稳定配色，跨账号对比时同色即同类。 */

export const PK_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6', '#e2607a',
                   '#5aa9e6', '#8fbf3f', '#b58b5a', '#7d8fa8', '#d4785c'];
export const PK_ACCOUNT_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6',
                           '#e2607a', '#20a4a4', '#8fbf3f', '#d4785c',
                           '#7c83db', '#c48a2f', '#b45f8c', '#5aa9e6'];

export function pkColor(i) { return PK_COLORS[i % PK_COLORS.length]; }


// pkAccountColorMap 按 UID 稳定分配颜色：排序后分配，账号刷新/重排不会换色。
export function pkAccountColorMap(list) {
  const uids = (list || [])
    .filter(a => a && !a.error && a.uid)
    .map(a => String(a.uid))
    .sort();
  const colors = new Map();
  uids.forEach((uid, i) => colors.set(uid, PK_ACCOUNT_COLORS[i % PK_ACCOUNT_COLORS.length]));
  return colors;
}

/* pkBySource 把包按名称归并，得到「来源 → 面额/余额/个数」。这是对比的关键视图：
   两个号的差异一定体现在某几个来源的面额上。 */
export function pkBySource(packs) {
  const m = new Map();
  for (const p of packs) {
    // 分组键用 code + name，而不是只 name：上游给「首登赠送」和普通活动包用了
    // **同一个 PackageName 和同一个 PackageCode**，只按 name 会把两类混成一类，
    // 那正是当初「两个号为何差 1500」看不出来的原因。这里至少把 code 带进键里，
    // 并在卡片上显示最早的发放时间。
    const k = (p.package_code || '') + '|' + (p.name || '(未命名)');
    const e = m.get(k) || {
      key: k, name: p.name || '(未命名)', code: p.package_code || '',
      n: 0, remain: 0, size: 0, used: 0, minEnd: '', minCreated: '',
    };
    e.n += 1;
    e.remain += Number(p.remain || 0);
    e.size += Number(p.size || 0);
    e.used += Number(p.used || 0);
    const t = (p.end_time || '').slice(0, 10);
    if (t && (!e.minEnd || t < e.minEnd)) e.minEnd = t;
    const c = (p.created_at || '').slice(0, 10);
    if (c && (!e.minCreated || c < e.minCreated)) e.minCreated = c;
    m.set(k, e);
  }
  return [...m.values()].sort((a, b) => b.size - a.size);
}

export const PK_DAY_MS = 24 * 3600 * 1000;

export const PK_DEFAULT_DETAIL_LIMIT = 5;

export function pkDetailLimitValue(raw) {
  const n = Number(raw);
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : PK_DEFAULT_DETAIL_LIMIT;
}

export function pkDetailLimit(cfg) {
  return pkDetailLimitValue(cfg && cfg.panel && cfg.panel.package_detail_limit);
}

// pkExpiryMs 包到期毫秒时间戳：到期分布（#59）与明细排序（#61）共用这一份。
export function pkExpiryMs(p) {
  const raw = Number(p && p.expires_at);
  if (Number.isFinite(raw) && raw > 0) return raw;
  const text = String((p && p.end_time) || '').trim();
  if (!text) return null;
  let iso = text.includes('T') ? text : text.replace(' ', 'T');
  if (!/(?:Z|[+-]\d\d:\d\d)$/.test(iso)) iso += '+08:00';
  const parsed = Date.parse(iso);
  return Number.isFinite(parsed) ? parsed : null;
}

export function pkCreditOpacity(days) {
  if (days == null || !Number.isFinite(Number(days))) return 1;
  return 0.25 + 0.75 * Math.max(0, Math.min(29, Number(days) - 1)) / 29;
}

export function pkExpiryText(expiresAt) {
  if (!expiresAt) return '无到期时间';
  const diff = expiresAt - Date.now();
  if (diff <= 0) return '已到期';
  const minutes = Math.max(1, Math.ceil(diff / 60000));
  if (minutes < 60) return '剩余 ' + minutes + ' 分钟';
  const hours = Math.ceil(diff / 3600000);
  if (hours < 24) return '剩余 ' + hours + ' 小时';
  return '剩余 ' + Math.ceil(diff / PK_DAY_MS) + ' 天';
}

export function pkExpiryDateTime(expiresAt) {
  if (!expiresAt) return '—';
  return new Date(expiresAt).toLocaleString('zh-CN', {
    timeZone: 'Asia/Shanghai', hour12: false,
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', second: '2-digit',
  });
}

export function pkAccountSegments(a, now) {
  let balance = Math.max(0, Number(a.remain || 0));
  const out = [];
  for (const p of a.packages || []) {
    const remain = Number(p.remain || 0);
    if (!Number.isFinite(remain) || remain <= 0 || balance <= 0) continue;
    const amount = Math.min(balance, remain);
    const expiresAt = pkExpiryMs(p);
    out.push({
      amount,
      expiresAt,
      days: expiresAt == null ? null : Math.max(0, Math.ceil((expiresAt - now) / PK_DAY_MS)),
      source: p.name || '积分',
      uid: String(a.uid || ''),
      accountName: a.nickname || String(a.uid || '').slice(0, 8) || '未命名账号',
    });
    balance -= amount;
  }
  return out.sort((x, y) => {
    if (x.expiresAt == null && y.expiresAt != null) return 1;
    if (x.expiresAt != null && y.expiresAt == null) return -1;
    return (x.expiresAt || 0) - (y.expiresAt || 0);
  });
}

// summarizeCreditDays 对齐 WorkDaddy：按精确剩余天数逐行聚合，无有效到期时间的余额
// 不进入图表，也不猜测到期日。账号内先按总余额约束逐包金额，避免上游重复记录膨胀。
export function summarizeCreditDays(list, now) {
  const buckets = new Map();
  let unavailable = 0;
  for (const a of list || []) {
    if (a.error || !Number.isFinite(Number(a.remain))) {
      unavailable++;
      continue;
    }
    for (const segment of pkAccountSegments(a, now)) {
      if (segment.days == null) continue;
      let row = buckets.get(segment.days);
      if (!row) {
        row = { days: segment.days, credits: 0, segments: [] };
        buckets.set(segment.days, row);
      }
      row.credits += segment.amount;
      row.segments.push(segment);
    }
  }
  const rows = [...buckets.values()].sort((a, b) => a.days - b.days);
  for (const row of rows) {
    row.segments.sort((a, b) =>
      (a.expiresAt || Infinity) - (b.expiresAt || Infinity) ||
      a.accountName.localeCompare(b.accountName) ||
      a.source.localeCompare(b.source));
  }
  return { rows, accountCount: (list || []).length, unavailable };
}

export function renderExpiryDistribution(list, now) {
  const summary = summarizeCreditDays(list, now);
  const colors = pkAccountColorMap(list);
  const rows = summary.rows.map(row => {
    const total = row.credits || 1;
    const nodes = row.segments.map(segment => {
      const color = colors.get(segment.uid) || 'var(--accent)';
      const title = segment.source + '\n' + fmtTok(segment.amount) + ' 积分\n到期时间 ' +
        pkExpiryDateTime(segment.expiresAt) + '（' + pkExpiryText(segment.expiresAt) + '）\n' +
        remarkText(segment.uid, segment.accountName);
      return '<span class="pk-expiry-seg" style="--seg-color:' + color +
        ';opacity:' + pkCreditOpacity(segment.days).toFixed(5) +
        ';flex:' + Math.max(0.008, segment.amount / total).toFixed(4) +
        ' 1 0" title="' + esc(title) + '" aria-label="' + esc(title) + '"></span>';
    }).join('');
    // 每段金额默认只在 hover 的 title 里，行尾只有该日合计（issue #294：段宽接近时
    // 27 和 30 分不出）。9px 高的色条塞不下常驻文字，故把行做成 <details>：点开
    // 该行就给全部段落的账号/来源/金额/到期，一次点击替代逐段悬停；不加按钮、不加
    // 状态，summary 由浏览器自带开关。
    const detail = row.segments.map(segment => {
      const color = colors.get(segment.uid) || 'var(--accent)';
      return '<div><i style="background:' + color + '"></i><b>' + esc(fmtTok(segment.amount)) +
        '</b><span>' + remarkName(segment.uid, esc(segment.accountName)) + ' · ' + esc(segment.source) + ' · ' +
        esc(pkExpiryDateTime(segment.expiresAt)) + '</span></div>';
    }).join('');
    return '<details class="pk-expiry-row">' +
      '<summary><span>' + esc(row.days === 0 ? '已到期' : row.days + ' 天') + '</span>' +
      '<div class="pk-expiry-track">' + nodes + '</div><b>' + esc(fmtTok(row.credits)) + '</b></summary>' +
      '<div class="pk-expiry-detail">' + detail + '</div></details>';
  }).join('');
  const foot = summary.accountCount + ' 个账号' +
    (summary.unavailable ? ' · ' + summary.unavailable + ' 个未获取余额' : '');
  const legend = (list || []).filter(a =>
    a && !a.error && a.uid && pkAccountSegments(a, now).some(s => s.days != null)
  ).map(a => '<span><i style="background:' + (colors.get(String(a.uid)) || 'var(--accent)') +
    '"></i>' + remarkName(String(a.uid), esc(a.nickname || String(a.uid).slice(0, 8))) + '</span>').join('');
  const hdr = '<div class="pk-expiry-hdr"><span>剩余天数</span><span style="text-align:center">各账号该批剩余</span><b>剩余积分</b></div>';
  $('pkExpiry').innerHTML = (rows
    ? hdr + '<div class="pk-expiry-chart">' + rows + '</div>'
    : '<div class="pk-expiry-empty">暂无可汇总积分</div>') +
    (legend ? '<div class="pk-expiry-legend">' + legend + '</div>' : '') +
    '<div class="pk-expiry-foot">' + esc(foot) + '</div>';
}

// pkDetailGroups 只服务单账号逐包明细：正余额包先按到期时间挑选默认展示项，
// 其余正余额包与已用完包分别折叠；同一到期时间按面额降序。
export function pkDetailCompare(a, b) {
  const sizeOf = p => {
    const n = Number(p && p.size);
    return Number.isFinite(n) ? n : 0;
  };
  const ea = pkExpiryMs(a), eb = pkExpiryMs(b);
  if (ea == null && eb != null) return 1;
  if (ea != null && eb == null) return -1;
  if (ea != null && eb != null && ea !== eb) return ea - eb;
  return sizeOf(b) - sizeOf(a);
}

export function pkDetailGroups(packs, limit) {
  const active = [], used = [];
  let usedSize = 0, restSize = 0, restRemain = 0;
  for (const p of packs || []) {
    const remain = Number(p && p.remain);
    if (remain > 0) {
      active.push(p);
      continue;
    }
    used.push(p);
    const size = Number(p && p.size);
    if (Number.isFinite(size)) usedSize += size;
  }
  active.sort(pkDetailCompare);
  used.sort(pkDetailCompare);
  const visible = active.slice(0, pkDetailLimitValue(limit));
  const rest = active.slice(visible.length);
  for (const p of rest) {
    const size = Number(p && p.size);
    if (Number.isFinite(size)) restSize += size;
    const remain = Number(p && p.remain);
    if (Number.isFinite(remain)) restRemain += remain;
  }
  return { visible, rest, used, restSize, restRemain, usedSize };
}

export function renderPackages(d, detailLimit) {
  const list = (d.accounts || []);
  const now = Date.now();
  renderExpiryDistribution(list, now);
  if (!list.length) {
    $('pkSummary').innerHTML = '<div class="empty">没有账号</div>';
    return;
  }

  // 包名 → 稳定色号（跨账号一致，方便肉眼对齐）
  const names = [];
  for (const a of list) for (const s of pkBySource(a.packages || [])) {
    if (!names.includes(s.key)) names.push(s.key);
  }
  names.sort((x, y) => {
    const sz = n => Math.max(...list.map(a => {
      const f = pkBySource(a.packages || []).find(s => s.key === n);
      return f ? f.size : 0;
    }));
    return sz(y) - sz(x);
  });
  const colorOf = n => pkColor(names.indexOf(n));
  // 键 → 展示名，供卡片与明细表共用（同一来源必然同色同名）。
  const labelOf = {};
  for (const a of list) for (const s of pkBySource(a.packages || [])) labelOf[s.key] = s;

  const maxRemain = Math.max(1, ...list.map(a => Number(a.remain || 0)));

  $('pkSummary').innerHTML = list.map(a => {
    if (a.error) {
      return '<div class="pk-card"><div class="who"><span class="nm">' +
        remarkName(a.uid, esc((a.nickname || a.uid.slice(0, 8)))) + '</span>' +
        '<span class="realm">' + esc(a.realm || '') + '</span></div>' +
        '<div class="err">查询失败：' + esc(a.error) + '</div></div>';
    }
    const srcs = pkBySource(a.packages || []);
    const total = Math.max(1, Number(a.size || 0));
    const bar = srcs.map(s =>
      '<i style="width:' + (s.size / total * 100).toFixed(2) + '%;background:' +
      colorOf(s.key) + '" title="' + esc(s.name) + ' ' + fmtTok(s.size) + '"></i>'
    ).join('');
    const legend = srcs.map(s =>
      '<span><i style="background:' + colorOf(s.key) + '"></i>' +
      esc(s.name.replace(/^CodeBuddy/, '')) + ' x' + s.n + ' · ' + fmtTok(s.size) +
      (s.minCreated ? ' · 首发 ' + esc(s.minCreated.slice(5)) : '') + '</span>'
    ).join('');
    return '<div class="pk-card">' +
      '<div class="who"><span class="nm">' + remarkName(a.uid, esc(a.nickname || a.uid.slice(0, 8))) + '</span>' +
      '<span class="realm">' + esc(a.realm || '') + '</span></div>' +
      '<div class="big">' + fmtTok(a.remain) + '</div>' +
      '<div class="sub">共 ' + fmtTok(a.size) + ' · ' + (a.packages || []).length +
      ' 个包 · 占最高 ' + (Number(a.remain || 0) / maxRemain * 100).toFixed(0) + '%' +
      (PLAN_LABELS[a.plan] ? ' · ' + PLAN_LABELS[a.plan] : '') + '</div>' +
      '<div class="mixbar">' + bar + '</div>' +
      '<div class="pk-legend">' + legend + '</div>' +
      '</div>';
  }).join('');

  $('pkNote').textContent = list.length + ' 个账号 · 实时查询上游';

  // 逐包明细：每个账号一个表，包的**面额**列是重点
  $('pkDetail').innerHTML = list.map(a => {
    if (a.error) return '';
    const groups = pkDetailGroups(a.packages || [], detailLimit);
    const rowOf = (p, rowGroup) => {
      const k = (p.package_code || '') + '|' + (p.name || '(未命名)');
      const sub = (p.sub_product_code || '').replace(/^sp_tcaca_codebuddyide_?/, '') ||
                  (p.package_code || '').replace(/^TCACA_/, '');
      return '<tr' + (rowGroup ? ' class="pk-hidden-row pk-' + rowGroup +
        '-row" data-pk-row="' + rowGroup + '" hidden' : '') +
        '><td class="mark" aria-hidden="true"><i style="background:' +
        colorOf(k) + '"></i></td>' +
      '<td>' + esc(p.name || '(未命名)') +
        (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
      '<td class="num">' + fmtTok(p.size) + '</td>' +
      '<td class="num">' + fmtTok(p.remain) + '</td>' +
      '<td class="num">' + fmtTok(p.used) + '</td>' +
      '<td class="num">' + esc((p.created_at || '').slice(0, 16).replace('T', ' ') || '—') + '</td>' +
      '<td class="num">' + esc((p.end_time || '').slice(0, 10) || '—') + '</td>' +
      '</tr>';
    };
    const groupSummary = (group, label, count, size, remain) =>
      '<tr class="pk-group-summary"><td colspan="7"><button type="button" class="pk-group-toggle"' +
      ' data-pk-group="' + group + '" data-count="' + count + '" data-size="' + size +
      '" data-remain="' + remain + '" aria-expanded="false">' + label + '，展开</button></td></tr>';
    const rows = groups.visible.map(p => rowOf(p, '')).join('');
    const restSummary = groups.rest.length
      ? groupSummary('rest', '其余未用完 ' + groups.rest.length + ' 个包（面额合计 ' +
          fmtTok(groups.restSize) + ' · 剩余 ' + fmtTok(groups.restRemain) + '）',
          groups.rest.length, groups.restSize, groups.restRemain) +
        groups.rest.map(p => rowOf(p, 'rest')).join('')
      : '';
    const usedSummary = groups.used.length
      ? groupSummary('used', '已用完 ' + groups.used.length + ' 个包（面额合计 ' +
          fmtTok(groups.usedSize) + '）', groups.used.length, groups.usedSize, 0) +
        groups.used.map(p => rowOf(p, 'used')).join('')
      : '';
    return '<div class="box"><header><h3>' +
      remarkName(a.uid, esc(a.nickname || a.uid.slice(0, 8))) + ' · ' + esc(a.realm || '') +
      '</h3><span class="grow"></span><span class="note">余额 ' + fmtTok(a.remain) +
      ' / 总额 ' + fmtTok(a.size) + ' · 可用 ' + (groups.visible.length + groups.rest.length) + ' 个包' +
      (groups.used.length ? ' / 已用完 ' + groups.used.length + ' 个' : '') +
      ' · 默认展示最早到期 ' + pkDetailLimitValue(detailLimit) + ' 条</span>' +
      '</header><div class="tbl-wrap"><table class="acc"><thead><tr>' +
      '<th class="mark" aria-hidden="true"></th><th>包名 / 来源</th>' +
      '<th class="num">面额</th><th class="num">剩余</th><th class="num">已用</th>' +
      '<th class="num">发放</th><th class="num">到期</th>' +
      '</tr></thead><tbody>' + rows + restSummary + usedSummary + '</tbody></table></div></div>';
  }).join('');
}

if ($('pkDetail')) $('pkDetail').addEventListener('click', ev => {
  const btn = ev.target.closest('button[data-pk-group]');
  if (!btn) return;
  const body = btn.closest('tbody');
  if (!body) return;
  const group = btn.dataset.pkGroup;
  const expanded = btn.getAttribute('aria-expanded') === 'true';
  body.querySelectorAll('tr[data-pk-row="' + group + '"]').forEach(row => { row.hidden = expanded; });
  const count = btn.dataset.count || '0';
  const size = btn.dataset.size || '0';
  const remain = btn.dataset.remain || '0';
  btn.setAttribute('aria-expanded', String(!expanded));
  if (group === 'rest') {
    btn.textContent = expanded
      ? '其余未用完 ' + count + ' 个包（面额合计 ' + fmtTok(size) + ' · 剩余 ' +
        fmtTok(remain) + '），展开'
      : '收起其余未用完 ' + count + ' 个包';
  } else {
    btn.textContent = expanded
      ? '已用完 ' + count + ' 个包（面额合计 ' + fmtTok(size) + '），展开'
      : '收起已用完 ' + count + ' 个包';
  }
});

/* 到期提醒快照（零上游请求）：吃 /overview 里已有的 credits_expiry_buckets ——
   由签到与余额后台刷新按自然日聚合后写进 state.json，随首页统计一起到。
   此前快照只有「最早一批」，同一天多个包会被少算，扣穿第一批后整行消失；
   现在批次由后端聚合（date/expires_at/remain），与「积分构成」的逐包按日汇总同口径。

   旧 state（升级后尚未跑过一轮余额刷新，或 Redis 快照来自旧版本）没有 buckets，
   退回 credits_earliest_expiry / credits_earliest_remaining 只显示最早一批，保证卡片
   不空白；下一轮刷新后自动变成完整视图。

   剩余天数按自然日算（不再对精确时间戳 ceil——后者会把明天/今天多算一天，
   日均需耗随之偏小）。默认只展开最近到期的 3 个账号，其余收纳。 */
// expCSTDate 把时间戳格式化成 UTC+8 的自然日（YYYY-MM-DD）。上游到期字段与后端
// credits_expiry_buckets.date 都是 +08 口径，前端不能拿浏览器本地时区去截日期。
export function expCSTDate(value) {
  const d = value instanceof Date ? value : new Date(value);
  if (isNaN(d.getTime())) return '';
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  }).formatToParts(d);
  const part = t => (parts.find(x => x.type === t) || {}).value || '';
  return part('year') + '-' + part('month') + '-' + part('day');
}

export function expBucketList(a) {
  const raw = Array.isArray(a && a.credits_expiry_buckets) ? a.credits_expiry_buckets : [];
  const out = [];
  for (const b of raw) {
    const date = String((b && b.date) || '').slice(0, 10);
    const remain = Number((b && b.remain) || 0);
    if (date && remain > 0) out.push({ date, remain, estimated: !!(b && b.estimated) });
  }
  if (out.length) {
    out.sort((x, y) => (x.date < y.date ? -1 : x.date > y.date ? 1 : 0));
    return out;
  }
  // 旧 state 兜底：只有最早一批。
  const ms = a && a.credits_earliest_expiry ? new Date(a.credits_earliest_expiry).getTime() : NaN;
  const remain = Number((a && a.credits_earliest_remaining) || 0);
  if (Number.isFinite(ms) && remain > 0) {
    return [{ date: expCSTDate(ms), remain }];
  }
  return [];
}

// expDayDiff 按 UTC+8 自然日算剩余天数：今天=0、明天=1。不拿精确时间戳 ceil——
// 那会把明天/今天多算一天，日均需耗随之偏小（旧快照的口径问题）。
export function expDayDiff(dateStr) {
  const ms = Date.parse(dateStr + 'T00:00:00+08:00');
  const base = Date.parse(expCSTDate(Date.now()) + 'T00:00:00+08:00');
  if (!Number.isFinite(ms) || !Number.isFinite(base)) return null;
  return Math.round((ms - base) / PK_DAY_MS);
}

export function renderExpirySnapshot(d) {
  /* 三档：可用（顶部）/ 已暂停（中间）/ 已禁用（底部）。
     - 已禁用：不参与选号、积分无法消耗；余额后台刷新还会跳过它
       （schedule.include_disabled_in_tasks=false），数据停在最后一次成功刷新，日期一过又会被
       days>=0 静默丢掉、看起来像「被消耗了」。→ 单列在底部、不进合计、日均需耗留 —。
     - 已暂停：暂停只影响派发，签到 / 活跃上报 / 保活 / 余额刷新照常跑（pool entry.go 的
       Paused 注释），数据是新的；恢复选号后积分仍可在到期前使用，到期日是真实压力。
       → 单列在中间、照常计入合计与日均。
     两档都保留行内的日期与金额：到期前重登 / 恢复选号是真实的行动信号，不能藏。 */
  const rows = [];
  for (const a of (d && d.accounts) || []) {
    const bs = expBucketList(a).filter(b => {
      const days = expDayDiff(b.date);
      return days !== null && days >= 0;
    });
    if (!bs.length) continue;  // 无未来批次（长期包/已清空）不入表
    rows.push({ a, bs, tier: a.disabled ? 'off' : (a.paused ? 'paused' : 'ok') });
  }
  // 按最早到期日升序；同一天按昵称/uid 兜底，保证多次刷新顺序稳定。
  rows.sort((x, y) => {
    if (x.bs[0].date !== y.bs[0].date) return x.bs[0].date < y.bs[0].date ? -1 : 1;
    const ax = String(x.a.nickname || x.a.uid || '');
    const ay = String(y.a.nickname || y.a.uid || '');
    return ax < ay ? -1 : ax > ay ? 1 : 0;
  });
  // 排序后再分组：组内仍按到期日升序；可用在前、已暂停居中、已禁用垫底。
  const usableRows = rows.filter(r => r.tier === 'ok');
  const pausedRows = rows.filter(r => r.tier === 'paused');
  const offRows = rows.filter(r => r.tier === 'off');
  const EXP_HEAD = 3;  // 默认只展开最近到期的 3 个账号，其余收纳成一行
  /* 「最近到期」这一格分两层（用户反馈：旧版日期 / 随后 N 批 / 7 天内合计 三行
     同字号同颜色，主次分不出来）：
       第一行 = 日期（加大加粗）+「（明天到期）」+「7 天内合计 N」，
       第二行 = 后续批次索引，只给日期与剩余量，弱化到 --ink-3 / 12px。
     该批积分与日均需耗本来就有独立列，这里不再重复一遍；紧急性依旧只由
     「距到期」列着色，不额外加色点。 */
  const rowOf = ({ a, bs, tier }, hidden) => {
    const first = bs[0];
    const days = expDayDiff(first.date);
    const daily = Math.ceil(first.remain / Math.max(1, days));
    const week = bs.filter(b => expDayDiff(b.date) <= 7).reduce((s, b) => s + b.remain, 0);
    // 已禁用号没有「消耗」可言：距到期与金额弱化，日均需耗留 —；日期照常显示（重登截止）。
    // 已暂停号余额是新的、到期日照常计入，所以不弱化，只加标签说明它暂时不参与派发。
    const off = tier === 'off';
    const color = off ? 'var(--ink-3)' : days <= 3 ? 'var(--bad)' : days <= 7 ? 'var(--warn)' : 'var(--ok)';
    const when = days === 0 ? '今天到期' : days === 1 ? '明天到期' : days + ' 天后到期';
    const badge = off
      ? '<span class="tag mute" style="margin-left:6px" title="不参与选号，积分无法消耗；重新登录 / 解禁后可在到期前使用">已禁用·不可消耗</span>'
      : tier === 'paused'
        ? '<span class="tag warn" style="margin-left:6px" title="暂停只影响派发：余额仍在刷新，到期日照常计入合计；恢复选号后可在到期前使用">已暂停 · 暂不消耗</span>'
        : '';
    const head = '<div class="exp-first">' +
      '<span class="exp-date">' + esc(first.date) + '</span>' +
      '<span class="exp-days">（' + when + '）</span>' +
      (week > first.remain ? '<span class="exp-week">7 天内合计 <b>' + fmtTok(week) + '</b></span>' : '') +
      (first.estimated ? '<span class="exp-est" title="该日期是按计量周期（CycleEndTime）推算的，不是上游给出的真实扣费截止">按计量周期推算</span>' : '') +
      '</div>';
    const rest = bs.slice(1, 4).map(b => '<span>随后 ' + esc(b.date.slice(5)) + ' · ' +
      fmtTok(b.remain) + '</span>').join('');
    const more = bs.length > 4 ? '<span>等 ' + bs.length + ' 批</span>' : '';
    return '<tr' + (hidden ? ' data-exp-row="' + (off ? 'off' : (tier === 'paused' ? 'paused' : 'rest')) + '" hidden' : '') + '>' +
      '<td>' + remarkName(a.uid, esc(a.nickname || String(a.uid || '').slice(0, 8))) + badge + '</td>' +
      '<td>' + head +
        (rest ? '<div class="exp-batches">' + rest + more + '</div>' : '') + '</td>' +
      '<td class="num" style="color:' + color + '">' +
        (days === 0 ? '今天' : days === 1 ? '明天' : days + ' 天') + '</td>' +
      '<td class="num">' +
        (off ? '<span style="color:var(--ink-3)">' + fmtTok(first.remain) + '</span>' : fmtTok(first.remain)) + '</td>' +
      '<td class="num">' + (off ? '—' : fmtTok(daily)) + '</td>' +
      '</tr>';
  };
  // 跨账号合计（issue #102）：可用 + 已暂停都算——暂停号余额是新的、恢复选号后积分能用，
  // 到期日是真实压力；已禁用号不计入（数据停在最后一次成功刷新，花不出去，计入只会造假压力）。
  // 按 UTC+8 自然日累加「该日到期」。cn/global 的积分不同源，混用时按域分开合计。
  const expRealm = a => (a.realm === 'global' ? 'global' : 'cn');
  const countedRows = usableRows.concat(pausedRows);
  const splitRealm = new Set(countedRows.map(r => expRealm(r.a))).size > 1;
  const dayMap = new Map();
  for (const { a, bs } of countedRows) {
    for (const b of bs) {
      const key = (splitRealm ? expRealm(a) + '|' : '') + b.date;
      let t = dayMap.get(key);
      if (!t) dayMap.set(key, t = { date: b.date, realm: expRealm(a), remain: 0, uids: new Set() });
      t.remain += b.remain;
      t.uids.add(String(a.uid || ''));  // 同一账号同日多批只算一个号
    }
  }
  const dayTotals = [...dayMap.values()].sort((x, y) =>
    (x.date < y.date ? -1 : x.date > y.date ? 1 : 0) || (x.realm < y.realm ? -1 : 1));
  if ($('expTotalNote')) {
    $('expTotalNote').textContent = dayTotals.length
      ? dayTotals.length + ' 个到期日' + (offRows.length ? '（不含已禁用账号）' : '')
      : '暂无';
  }
  $('expTotalBody').innerHTML = dayTotals.map(t => {
    const days = expDayDiff(t.date);
    return '<tr><td>' + esc(t.date) +
      (splitRealm ? ' <span class="tag mute">' + (t.realm === 'global' ? '国际版' : '国内版') + '</span>' : '') +
      '</td>' +
      '<td class="num" style="color:' + (days <= 3 ? 'var(--bad)' : days <= 7 ? 'var(--warn)' : 'var(--ok)') + '">' +
        (days === 0 ? '今天' : days === 1 ? '明天' : days + ' 天') + '</td>' +
      '<td class="num">' + fmtTok(t.remain) + '</td>' +
      '<td class="num">' + t.uids.size + '</td></tr>';
  }).join('');
  // 收纳行沿用「积分构成」页的分组行样式（pk-group-summary / pk-group-toggle）。
  const rest = usableRows.slice(EXP_HEAD);
  const usableHtml = usableRows.length
    ? usableRows.slice(0, EXP_HEAD).map(r => rowOf(r, false)).join('') +
      (rest.length ? '<tr class="pk-group-summary"><td colspan="5">' +
        '<button type="button" class="pk-group-toggle" data-exp-rest data-exp-n="' + rest.length +
        '" aria-expanded="false">其余 ' + rest.length + ' 个账号，展开</button></td></tr>' +
        rest.map(r => rowOf(r, true)).join('') : '')
    : '<tr><td colspan="5">可用账号暂无未来到期批次</td></tr>';
  // 已暂停组单列在中间，默认收起：余额是新的、到期日真实，所以照常计入合计与日均。
  // .exp-est 的样式只挂在 .exp-first 下，分组行里颜色与字号得自带（维护者 #380 合并时补的）。
  const groupRow = (key, n, label, hint, tip) =>
    '<tr class="pk-group-summary"><td colspan="5">' +
    '<div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap">' +
    '<button type="button" class="pk-group-toggle" style="width:auto" data-exp-' + key +
    ' data-exp-n="' + n + '" aria-expanded="false"><span data-exp-lb>' + label + '</span></button>' +
    '<span class="exp-est" style="font-size:11px;color:var(--ink-3);cursor:default" title="' + tip + '">' +
    hint + '</span></div></td></tr>';
  const pausedHtml = pausedRows.length
    ? groupRow('paused', pausedRows.length,
        '已暂停 ' + pausedRows.length + ' 个（不参与选号，仍计入合计），展开',
        '恢复选号后可在到期前使用；到期日照常计入合计与日均',
        '暂停只影响派发：签到 / 活跃上报 / 保活 / 余额刷新照常跑，余额是新的') +
      pausedRows.map(r => rowOf(r, true)).join('')
    : '';
  // 已禁用组垫底，默认收起：数据停在最后一次成功刷新，不进合计、日均留 —。
  const offHtml = offRows.length
    ? groupRow('off', offRows.length,
        '另有 ' + offRows.length + ' 个已禁用账号（不可消耗），展开',
        '积分无法消耗，不计入合计与日均；重新登录 / 解禁后可在到期前使用',
        '余额后台刷新会跳过禁用账号，这些行停在最后一次成功刷新') +
      offRows.map(r => rowOf(r, true)).join('')
    : '';
  $('expBody').innerHTML = usableHtml + pausedHtml + offHtml;
  // 重建 tbody 后恢复用户上次的展开选择（否则下一轮 5s 轮询会把展开收回）。
  applyGroupToggle($('expBody'), 'rest', restOpen.rest);
  applyGroupToggle($('expBody'), 'paused', restOpen.paused);
  applyGroupToggle($('expBody'), 'off', restOpen.off);
  // 数据节奏透明化：界面 5 秒轮询，但卡片只随余额后台刷新更新（默认每 5 分钟）。
  const iv = Number(d && d.balance_refresh_sec) || 0;
  const at = d && d.balance_refreshed_at ? new Date(d.balance_refreshed_at).getTime() : 0;
  let cadence = '未开启后台刷新';
  if (iv > 0) {
    cadence = '每 ' + (iv % 60 === 0 ? iv / 60 + ' 分钟' : iv + ' 秒') + '后台刷新';
    if (Number.isFinite(at) && at > 0) {
      const min = Math.floor((Date.now() - at) / 60000);
      cadence += '，' + (min < 1 ? '刚刚更新' : min + ' 分钟前更新');
    }
  }
  const noteParts = [];
  if (usableRows.length) noteParts.push(usableRows.length + ' 个可用账号有未到期批次');
  if (pausedRows.length) noteParts.push(pausedRows.length + ' 个已暂停（仍计入合计）');
  if (offRows.length) noteParts.push(offRows.length + ' 个已禁用（不计入合计）已单列');
  $('expNote').textContent = noteParts.length
    ? noteParts.join(' · ') + ' · ' + cadence + ' · 明细见「积分构成」'
    : '暂无未来到期批次';
}

/* 到期提醒三档的收起行文案：{n} 由按钮上的 data-exp-n 填。rest = 「其余账号」收纳，
   paused = 已暂停（中间一档），off = 已禁用（底部一档）。三档各存各的展开态，互不牵连。 */
export const EXP_GROUP_LABEL = {
  rest: ['其余 {n} 个账号，展开', '收起其余 {n} 个账号'],
  paused: ['已暂停 {n} 个（不参与选号，仍计入合计），展开', '收起已暂停 {n} 个'],
  off: ['另有 {n} 个已禁用账号（不可消耗），展开', '收起 {n} 个已禁用账号'],
};

// 按 restOpen 把指定 tbody 的某个收纳分组落到「展开/收起」状态。渲染重建 innerHTML 后必须
// 调用一次，否则用户上一次的展开选择会丢（5s 轮询每次都会重建）。
export function applyGroupToggle(body, key, expanded) {
  if (!body) return;
  const btn = body.querySelector('button[data-exp-' + key + ']');
  if (!btn) return;
  body.querySelectorAll('tr[data-exp-row="' + key + '"]').forEach(row => { row.hidden = !expanded; });
  btn.setAttribute('aria-expanded', String(!!expanded));
  const tpl = (EXP_GROUP_LABEL[key] || EXP_GROUP_LABEL.rest)[expanded ? 1 : 0];
  const text = tpl.replace('{n}', btn.dataset.expN);
  const lb = btn.querySelector('[data-exp-lb]');
  if (lb) lb.textContent = text; else btn.textContent = text;
}

// 收纳行展开/收起（与「积分构成」页 pkDetail 同款：查 data 行 + aria-expanded + 改按钮文案）。
// 监听挂在 tbody 上（渲染替换 innerHTML 不会丢）；到期提醒用本函数。
// 用户选择写进 restOpen[键]，渲染函数重建 tbody 后调 applyGroupToggle 恢复。
export function bindGroupToggle(id) {
  const body = $(id);
  if (!body) return;
  body.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-exp-rest],button[data-exp-paused],button[data-exp-off]');
    if (!btn) return;
    const key = btn.hasAttribute('data-exp-rest') ? 'rest'
      : (btn.hasAttribute('data-exp-paused') ? 'paused' : 'off');
    const next = btn.getAttribute('aria-expanded') !== 'true';
    restOpen[key] = next;
    applyGroupToggle(body, key, next);
  });
}

bindGroupToggle('expBody');

/* ── 积分构成缓存与按需拉取（原 vouchers.js；WB-C-20 收拢到 packages.js）────── */
// 按需拉取（移植上游 8391a05）：packages 是**逐账号实时查上游**，切进本视图就打一次，
// 账号一多既慢又压上游。有缓存先直接渲染（标注数据年龄），只有首次进入或显式刷新生效。
export let lastPackages = null;
export let lastPackagesAt = 0;
export let lastPkLimit = 0;

// invalidatePackages 账号/凭据/余额变更后作废积分构成与到期明细缓存。
// 缓存没有 TTL，不加这一处会把旧 401 行一直顶到用户手点刷新——重新登录后
// 「点检查还是 401」的观感就是这么来的。
export function invalidatePackages() { lastPackages = null; lastPackagesAt = 0; }

export async function loadPackages(force) {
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

// 「刷新」始终实时查：必须显式 force —— 直接 `onclick = loadPackages` 会把事件对象当真值传进去，恒等于强刷。
if ($('btnPk')) $('btnPk').onclick = () => loadPackages(true);
