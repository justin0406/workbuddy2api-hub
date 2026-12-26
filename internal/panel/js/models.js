/* models.js — 模型与档位：模型列表、筛选、探测与档位保存
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 模型 ─────────────────────────────────────────────────────────── */
/* 实测上限标注：scripts/probe_max_tokens.py --panel-out 写入探测结果，
   /panel/api/model_probes 只读透传。探测键带域前缀（cn:glm-5.2），模型表
   显示裸名，按「精确命中或 :后缀」关联。无数据时本列退回上游声称值。 */
function fmtK(n) { n = Number(n || 0); return n >= 1000 ? Math.round(n / 1000) + 'K' : String(n); }
globalThis.fmtK = fmtK; /* wb-export */
function probeDays(ts) {
  if (!ts) return null;
  const t = new Date(String(ts).replace(' ', 'T'));
  const d = (Date.now() - t.getTime()) / 86400000;
  return isNaN(d) ? null : Math.floor(d);
}
globalThis.probeDays = probeDays; /* wb-export */
function outCell(m, pr) {
  if (!pr) return '<td class="num">' + (m.max_output_tokens ? fmtK(m.max_output_tokens) : '—') + '</td>';
  const tip = '声称 ' + (pr.claimed ? fmtK(pr.claimed) : '?') + ' · 实测 ' + (pr.measured ? fmtK(pr.measured) : '?') +
    (pr.note ? ' · ' + pr.note : '') + (pr.tested_at ? ' · 探测于 ' + pr.tested_at : '');
  const days = probeDays(pr.tested_at);
  const stale = days !== null && days > 30 ? ' · ' + days + ' 天前' : '';
  if (pr.verdict === 'clamped' && pr.measured) {
    if (pr.claimed && pr.measured < pr.claimed) {
      const x = pr.claimed / pr.measured;
      const xs = (x >= 10 ? Math.round(x) : Math.round(x * 10) / 10) + '×';
      return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--warn);font-weight:600">' +
        fmtK(pr.measured) + ' ⚠</span><div class="note">钳制 ' + xs + stale + '</div></td>';
    }
    return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ok)">' + fmtK(pr.measured) +
      (pr.claimed && pr.measured > pr.claimed ? ' ↑' : ' ✓') + '</span></td>';
  }
  if (pr.verdict === 'at_least' && pr.measured)
    return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ink-3)">≥' + fmtK(pr.measured) + '</span></td>';
  return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ink-3)">?</span><div class="note">未测出' + stale + '</div></td>';
}
globalThis.outCell = outCell; /* wb-export */

/* rateCell 倍率列：牌价 vs 生效价。上游 credits 是牌价（转正后基准倍率），
   modelPromotions 给当前生效折扣（限时免费 factor=0 / 夜间五折 0.5 等）——
   WorkBuddy 客户端显示的正是生效价。有折扣：生效价大字 + 标签 + 划线牌价，
   悬停带时段说明；无 factor 只有标签（错峰类）：牌价 + 标签。

   出图模型单独一套口径（2026-10-22 复测，见 /panel/api/models 的 credit_source）：
   目录对出图模型已不报 credits（CN 混元条目只剩 id/name/tags），这一列基本只剩
   「实测」一种来源：
   - CN hunyuan-image-alpha：实扣每张固定 5.71，回执 output_image_coefficient=1，
     与 size/quality/n 全无关（1024/768/512 + n=2 恒等）；
   - global hy-image-3.5：实扣每张固定 0.27，回执恒 15000 output_image_tokens，
     但 low/medium/high 与 512/1024/1536 六档实测同价——token 数不代表单价，
     按 token 反推价格是错的，只能如实显示回执 credit。 */
function rateCell(m) {
  const tip = m.promo_note ? ' title="' + esc(m.promo_note) + '"' : '';
  if (m.promo_factor != null && m.promo_credits) {
    const base = m.credits ? ' <s style="color:var(--ink-3);font-size:11.5px">' + esc(m.credits) + '</s>' : '';
    const label = m.promo_label ? ' <span class="tag ok">' + esc(m.promo_label) + '</span>' : '';
    return '<span' + tip + ' style="cursor:help"><b>' + esc(m.promo_credits) + '</b>' + label + base + '</span>';
  }
  if (m.promo_label) {
    return '<span' + tip + ' style="cursor:help">' + (m.credits ? esc(m.credits) : '—') +
      ' <span class="tag warn">' + esc(m.promo_label) + '</span></span>';
  }
  if (m.image_generation) return imageRateCell(m);
  if (!m.credits && m.measured_credit) {
    return '<span title="上游未报倍率；此值来自本网关的实际扣费记录（credits/张）" style="cursor:help;color:var(--ink-2)">实测 ' +
      esc(m.measured_credit) + '/张</span>';
  }
  return m.credits ? esc(m.credits) : '—';
}
globalThis.rateCell = rateCell; /* wb-export */

/* imageRateCell 出图模型倍率格：牌价与实扣并列，档位取自 charge_variants。
   数据来源：credits = 上游目录牌价；measured_credit = 账本均值（落盘）；
   charge_last / charge_variants = 上游回执 usage.credit（本次运行，按尺寸×画质分档）。 */
function imageRateCell(m) {
  const last = m.charge_last;
  const per = last && last.credit != null ? last.credit : null;
  const avg = m.measured_credit;
  const tier = last ? [last.size, last.quality].filter(Boolean).join(' ') : '';
  const used = per != null ? per : (avg != null ? Number(avg) : null);
  if (used == null) {
    // 还没出过图：有牌价就显示牌价并说明「实扣未知」，没牌价就明说「未观测」。
    if (m.credits) {
      return '<span title="上游目录牌价；本网关还没有出图记录，实扣未知" style="cursor:help;color:var(--ink-2)">' +
        esc(m.credits) + ' <span class="note">牌价</span></span>';
    }
    return '<span title="上游目录不报倍率；本网关还没有出图记录，实扣未知" style="cursor:help;color:var(--ink-3)">未观测</span>';
  }
  let tip;
  if (m.credits) {
    // 有牌价（CN 混元）：说明牌价与实扣的关系，别让运维以为牌价就是账单。
    tip = '上游目录牌价 ' + m.credits + '；实扣取上游出图回执 usage.credit' +
      (tier ? '（' + tier + '）' : '') + '。两者不一致时以实扣为准。';
  } else {
    // 无牌价（global）：按 token 计费，单张价随画质变——把 token 也报出来便于复核。
    tip = '上游目录不报倍率；此值为上游出图回执 usage.credit' +
      (tier ? '（' + tier + '）' : '') +
      (last && last.output_image_tokens ? '，输出图像 ' + last.output_image_tokens + ' token' : '') +
      (last && last.output_image_coefficient ? '，回执倍率 ' + last.output_image_coefficient + 'x' : '') +
      '。实测该模型按张固定计价，画质/尺寸不影响价格。';
  }
  const shown = Number(used).toFixed(2);
  const base = m.credits ? ' <s style="color:var(--ink-3);font-size:11.5px">' + esc(m.credits) + '</s>' : '';
  const tierNote = tier ? '<div class="note">' + esc(tier) + '</div>' : '';
  return '<span title="' + esc(tip) + '" style="cursor:help;color:var(--ink)">实扣 ' +
    esc(shown) + '/张' + base + tierNote + '</span>';
}
globalThis.imageRateCell = imageRateCell; /* wb-export */

async function loadModels(force) {
  const tb = $('mdBody');
  tb.innerHTML = '<tr><td colspan="9"><div class="empty">正在向上游查询…</div></td></tr>';
  try {
    // 探测、模型锁与最近请求都是本地可选增强：任一失败不影响模型目录本身。
    // 可用性标签不额外发推理请求，只用模型锁和最近真实请求结果合成。
    // force=true（「重新获取」按钮）：带 refresh=1 让后端清掉 global 目录 1h 缓存，
    // 真正重新问一次上游，否则点多少次都是同一份缓存（issue #216 现象 3）。
    const [d, pr, st, rm] = await Promise.all([
      api('models' + (force ? '?refresh=1' : '')),
      api('model_probes').catch(() => ({})),
      api('overview').catch(() => ({})),
      api('request_metrics').catch(() => ({})),
    ]);
    mdAll = d.models || [];
    mdProbes = pr.probes || {};
    mdLocks = Array.isArray(st.model_locks) ? st.model_locks : [];
    mdRecent = Array.isArray(rm.recent) ? rm.recent : [];
    if (!mdAll.length) {
      tb.innerHTML = '<tr><td colspan="9"><div class="empty">上游未返回模型</div></td></tr>';
      $('mdCount').textContent = '';
      $('mdNote').textContent = '上游未返回模型';
      return;
    }
    // 探测键带域前缀（cn:glm-5.2），模型表显示裸名，按「精确命中或 :后缀」关联。
    const probeKeys = Object.keys(mdProbes);
    mdProbeOf = id => mdProbes[id] || mdProbes[probeKeys.find(k => k.endsWith(':' + id))];
    const hit = mdAll.filter(m => mdProbeOf(m.id)).length;
    // 目录来源：桌面端族是官方 picker 口径；union/enterprise 说明 v3 探测部分或全部失败，
    // 拿到的是回落目录（数量偏少、倍率可能是旧值），必须在界面上说清楚。
    const srcNote = { 'v3-desktop': '', 'v3-union': ' · ⚠ 国际版目录来自回落（IDE+CLI 并集）', 'enterprise': ' · ⚠ 国际版目录已降级到企业端点（窄目录/旧倍率）' }[d.global_source] || '';
    // 分域取数失败告警（fetch_errors，2026-10-25）：此前某域失败被后端静默吞掉——
    // global 探测失败（如 DNS 抖动 → 5min 负缓存）时页面只剩 CN 模型，无从知道原因。
    const errs = Array.isArray(d.fetch_errors) ? d.fetch_errors.filter(Boolean) : [];
    const errNote = errs.length ? ' · ⚠ ' + errs.join('；') : '';
    $('mdNote').textContent = mdAll.length + ' 个模型 · 已刷新降级缓存' + (hit ? ' · ' + hit + ' 个有实测上限' : '') + srcNote + errNote;
    renderModels();
    refreshEffortDowngradeNote(); // 模型目录到位后才知道哪些档位会降级
  } catch (e) {
    mdAll = [];
    tb.innerHTML = '<tr><td colspan="9"><div class="empty">' + esc(e.message) + '</div></td></tr>';
    $('mdCount').textContent = '';
  }
}
globalThis.loadModels = loadModels; /* wb-export */

/* ── 模型筛选（按条件查询）───────────────────────────────────────────
   模型目录一次拉全（几十条），筛选与排序全部在前端完成：改条件零延迟，且不会
   因为调一次筛选就打一次上游——/panel/api/models 是直连上游的实时查询，很贵。
   条件之间是 AND；每个条件为空即不参与判定。 */
// mdRateValue 当前生效的积分倍率数值：优先促销价（限时免费 = 0），无倍率记为
// Infinity 排到最后（排序时"没有价格"不该冒充最便宜）。
function mdRateValue(m) {
  const raw = (m.promo_credits != null && m.promo_credits !== '') ? m.promo_credits : m.credits;
  const n = parseFloat(String(raw == null ? '' : raw).replace(/[^\d.]/g, ''));
  return Number.isFinite(n) ? n : Infinity;
}
globalThis.mdRateValue = mdRateValue; /* wb-export */

// mdSearchText 参与关键字搜索的字段（ID / 展示名 / 厂商 / 描述 / 标签）。
function mdSearchText(m) {
  return [m.id, m.name, m.vendor, m.description, (m.tags || []).join(' ')]
    .filter(Boolean).join(' ').toLowerCase();
}
globalThis.mdSearchText = mdSearchText; /* wb-export */

// mdMatch 单个模型是否满足全部筛选条件。
function mdMatch(m, f) {
  f = f || mdFilter;
  if (f.q) {
    const text = mdSearchText(m);
    // 空格分词后逐个匹配：多关键词是 AND，便于"cn 视觉"这类组合查询。
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  if (f.realm && !String(m.id || '').startsWith(f.realm + ':')) return false;
  if (f.cap === 'tool' && !m.supports_tool_call) return false;
  if (f.cap === 'vision' && !m.supports_images) return false;
  if (f.cap === 'reasoning' && !m.supports_reasoning) return false;
  if (f.cap === 'default' && !m.is_default) return false;
  if (f.effort === 'off') {
    if (!m.can_disable_thinking) return false;
  } else if (f.effort && !(m.supported_efforts || []).includes(f.effort)) {
    return false;
  }
  const factor = m.promo_factor == null ? null : Number(m.promo_factor);
  if (f.promo === 'promo' && factor == null && !m.promo_label) return false;
  if (f.promo === 'free' && !(factor === 0)) return false;
  if (f.promo === 'discount' && !(factor != null && factor > 0)) return false;
  return true;
}
globalThis.mdMatch = mdMatch; /* wb-export */

// mdSortList 按当前排序条件返回新数组（不改动入参，保持上游原始顺序可回溯）。
function mdSortList(list, f) {
  f = f || mdFilter;
  const out = list.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  if (f.sort === 'rate') out.sort((a, b) => mdRateValue(a) - mdRateValue(b));
  else if (f.sort === 'context') out.sort((a, b) => num(b.context_length) - num(a.context_length));
  else if (f.sort === 'output') out.sort((a, b) => num(b.max_output_tokens) - num(a.max_output_tokens));
  else if (f.sort === 'name') out.sort((a, b) => String(a.id || '').localeCompare(String(b.id || '')));
  return out;
}
globalThis.mdSortList = mdSortList; /* wb-export */

// mdAvailabilityOf 合成 Global 模型当前可用性：模型锁优先于最近请求结果。
// 只返回有真实本地证据的状态；目录中存在但从未请求过的模型标为“待验证”，
// 避免把“上游列出了模型”误当成“当前账号有权限”。
function mdAvailabilityOf(m, locks, recent) {
  const id = String((m && m.id) || '');
  if (!id.startsWith('global:')) return null;
  locks = Array.isArray(locks) ? locks : mdLocks;
  recent = Array.isArray(recent) ? recent : mdRecent;
  const bare = id.slice('global:'.length);
  const lock = locks.find(r => r && r.realm === 'global' && r.model === bare);
  if (lock) {
    const reason = String(lock.reason || '').trim();
    const lower = reason.toLowerCase();
    if (lock.state === 'partial') {
      return { key: 'partial', label: '部分可用', cls: 'warn',
        tip: '仍有 ' + Number(lock.servable || 0) + ' 个 global 账号可服务；已锁 ' + Number(lock.locked || 0) + ' 个' + (reason ? '；' + reason : '') };
    }
    if (lock.state === 'starved') {
      return { key: 'starved', label: '账号暂不可用', cls: 'mute',
        tip: '没有账号能服务该模型，但并非该模型自身被锁；请检查账号冷却/在途占用' };
    }
    if (lower.startsWith('11158') || lower.includes('not allowed for user type')) {
      return { key: 'denied', label: '无权限', cls: 'bad',
        tip: '当前 global 账号类型不支持该模型' + (reason ? '；' + reason : '') };
    }
    if (lower.startsWith('11102') || lower.includes('service info not found')) {
      return { key: 'missing', label: '上游无此模型', cls: 'bad',
        tip: '上游目录残留，实际请求返回模型不存在' + (reason ? '；' + reason : '') };
    }
    return { key: 'limited', label: '限流/不可用', cls: 'warn',
      tip: '模型级冷却中' + (reason ? '；' + reason : '') };
  }
  // 同时匹配请求模型与降级后实际模型（model_eff）：请求 A 实际用 B 成功时，
  // B 的「可用」标注也要由这条真实流量合成（2026-10-25 链路补齐）。
  // model_eff 记的是出站线协议原值（通常是裸名），而这里的 id 带域前缀，
  // 两种形态都要认——只比 id 会让 global 域的降级流量完全命中不了。
  // 裸名必须限定在 global 域的事件上：cn 与 global 有同名模型，不限域会把 cn 的流量
  // 算成 global 模型的可用证据（事件的 realm 由网关按实际选中的账号写入）。
  // 降级了的事件（model_eff 非空且与 model 不同）实际服务它的是 model_eff：只按 model_eff 认，
  // 否则「请求 A 降级到 B 成功」会把根本没被服务的 A 标成可用（A 正是被限流才降级的）。
  const hits = (e, name) => name === id || (e.realm === 'global' && name === bare);
  const ev = recent.find(e => {
    if (!e) return false;
    if (e.model_eff && e.model_eff !== e.model) return hits(e, e.model_eff);
    return hits(e, e.model);
  });
  if (ev) {
    const status = Number(ev.status || 0);
    const when = ev.time ? new Date(ev.time).toLocaleString('zh-CN', { hour12: false }) : '';
    // 与事件表 eventOK 同口径：outcome 优先，旧归档回退 status（该函数在此切片外，不能直调）
    if (ev.outcome ? ev.outcome === 'success' : (status >= 200 && status < 300)) {
      return { key: 'ok', label: '可用', cls: 'ok',
        tip: '最近一次真实请求成功' + (when ? ' · ' + when : '') };
    }
    if (status === 429) {
      return { key: 'rate', label: '限流', cls: 'warn',
        tip: '最近一次请求被限流' + (when ? ' · ' + when : '') };
    }
    if (status >= 500) {
      return { key: 'upstream', label: '上游错误', cls: 'bad',
        tip: '最近一次请求上游错误 HTTP ' + status + (when ? ' · ' + when : '') };
    }
    return { key: 'failed', label: '最近失败', cls: 'bad',
      tip: '最近一次请求失败 HTTP ' + (status || '—') + (when ? ' · ' + when : '') };
  }
  return { key: 'unknown', label: '待验证', cls: 'mute',
    tip: '尚无模型锁或近期真实请求记录；目录存在不代表当前账号有权限' };
}
globalThis.mdAvailabilityOf = mdAvailabilityOf; /* wb-export */

function mdAvailabilityTag(m) {
  const av = mdAvailabilityOf(m);
  if (!av) return '';
  return ' <span class="tag ' + av.cls + ' md-avail" title="' + esc(av.tip) + '">' + esc(av.label) + '</span>';
}
globalThis.mdAvailabilityTag = mdAvailabilityTag; /* wb-export */

// mdRowHtml 单个模型行（纯渲染，便于独立测试）。
// 上游模型繁忙度（/v2/chat/busy）文案：只标需要避让的三档，idle/normal 不打扰。
const BUSY_WORDS = { busy: '繁忙', congested: '拥堵', unavailable: '不可用' };
globalThis.BUSY_WORDS = BUSY_WORDS; /* wb-export */

function mdRowHtml(m, pr) {
  const eff = (m.supported_efforts || []).slice();
  if (m.can_disable_thinking && eff.length && !eff.includes('off')) eff.push('off（可关）');
  // 出图模型没有思考档位（上游目录里它本就不带 reasoning 字段）：显示 —，不写"不支持思考"。
  const effs = m.image_generation ? '<span style="color:var(--ink-3)">—</span>'
    : eff.length ? eff.map(e => '<span class="tag warn">' + esc(e) + '</span>').join(' ')
    : '<span style="color:var(--ink-3);font-size:12.5px">' + (m.supports_reasoning ? (m.default_effort ? '固定档 · 默认 ' + esc(m.default_effort) : '固定档 · 默认档上游未报') : '不支持思考') + '</span>';
  // 能力徽标：默认模型 / 工具调用 / 视觉 / 纯推理（上游目录全字段透出，缺失不显示）
  const caps = [];
  if (m.tier) caps.push('<span class="tag warn" title="上游付费层级（' + esc(m.tier) + '）：切换模型前留意，免费账号可能调不通或排队靠后">' + esc(m.tier) + '</span>');
  if (m.image_generation) caps.push('<span class="tag ok">出图</span>');
  // 付费变体（上游 ModelRateLimitCap.paidId，#310）：官方客户端把它并进免费那一行，
  // 免费额度撞顶后按积分继续跑；/v1/models 不列它，这里必须让人看得见。
  if (m.paid_variant_of) caps.push('<span class="tag warn" title="付费变体：' + esc(m.paid_variant_of) + ' 的免费额度撞顶后用它按积分继续跑（上游 ModelRateLimitCap 下发，官方客户端并进免费那一行）。不在 /v1/models 里，调用时直接点名这个 id">付费变体</span>');
  if (m.is_default) caps.push('<span class="tag ok">默认</span>');
  if (m.supports_tool_call) caps.push('<span class="tag warn">工具</span>');
  if (m.supports_images) caps.push('<span class="tag warn">视觉</span>');
  if (m.supports_reasoning && !m.can_disable_thinking) caps.push('<span class="tag warn">思考常开</span>');
  if (BUSY_WORDS[m.busy]) {
    const bad = m.busy === 'congested' || m.busy === 'unavailable';
    caps.push('<span class="tag ' + (bad ? 'bad' : 'warn') + '" title="上游繁忙度 ' + esc(m.busy) + '（/v2/chat/busy 实时；服务端偶发无数据，同一批重查可能变）">' + BUSY_WORDS[m.busy] + '</span>');
  }
  const capHtml = caps.length ? '<div class="id" style="margin-top:2px">' + caps.join(' ') + '</div>' : '';
  const tip = m.description ? ' title="' + esc(m.description) + '"' : '';
  // 网关档位：选项原样取该模型「支持的思考档位」（可关思考的模型再补 off），
  // 不合成"最高档（x）"之类的文案；默认选中支持的最高档（缺省 default_effort=max
  // 的语义）。上游固定档的模型（没有 supported_efforts）也给一个单选项，表示网关
  // 只会跟随该档；出图模型与完全没有档位声明的模型仍渲染 —。
  const EFFORT_RANK = { off: 0, minimal: 1, low: 2, medium: 3, high: 4, xhigh: 5, max: 6 };
  const gwOpts = [];
  for (const e of (m.supported_efforts || [])) {
    const v = String(e).trim().toLowerCase();
    if (v && !gwOpts.includes(v)) gwOpts.push(v);
  }
  const fixedTier = !gwOpts.length && m.supports_reasoning && m.default_effort
    ? String(m.default_effort).trim().toLowerCase() : '';
  if (fixedTier) gwOpts.push(fixedTier);
  if (m.can_disable_thinking && gwOpts.length && !gwOpts.includes('off')) gwOpts.push('off');
  const gwTop = gwOpts.filter(t => t !== 'off')
    .sort((a, b) => (EFFORT_RANK[b] || 0) - (EFFORT_RANK[a] || 0))[0] || '';
  const gwPicked = gwOpts.includes(m.gateway_effort) ? m.gateway_effort : gwTop;
  let gw;
  if (m.image_generation || !gwOpts.length) {
    gw = '<td class="gw"><span style="color:var(--ink-3)">—</span></td>';
  } else {
    const gwFixed = !!fixedTier && !m.can_disable_thinking;
    const gwDisabled = m.gateway_policy_enabled === false || gwFixed;
    const gwTitle = m.gateway_policy_enabled === false
      ? ' title="思考档位策略已关闭，网关不会注入档位；到「配置 → 思考档位」打开"'
      : (gwFixed ? ' title="上游固定档，网关只需跟随，不可调"' : '');
    gw = '<td class="gw"><select data-effort-id="' + esc(m.id) + '"' +
      (gwDisabled ? ' disabled' : '') + gwTitle + '>' +
      gwOpts.map(t => '<option value="' + esc(t) + '"' + (t === gwPicked ? ' selected' : '') + '>' + esc(t) + '</option>').join('') +
      '</select></td>';
  }
  // 下游可见：关掉 = 进 models.hidden（/v1/models 不列、点名调用直接拒绝），
  // 保存即热生效；行整体降透明并把开关留在原列，方便再打开。
  const vis = '<td class="vis"><label title="' + (m.hidden
      ? '当前不对下游暴露：客户端列表里看不到且点名调用会被拒绝；打开即恢复'
      : '当前对下游暴露：关闭后 /v1/models 不再列出该模型，点名调用直接拒绝') + '">' +
    '<input type="checkbox" data-model-id="' + esc(m.id) + '"' + (m.hidden ? '' : ' checked') + '>可见</label>' +
    // 单模型测试（issue #334）：钉在一个指定账号上发一条最小对话。
    '<div style="margin-top:4px">' + (mdTestResults[m.id] || '') +
    '<button class="xs ghost" type="button" data-test-id="' + esc(m.id) +
    '" title="用指定账号发一条最小对话：只看这一次能不能通，不动选号/冷却/权重">测</button></div></td>';
  return '<tr' + (m.hidden ? ' class="md-off"' : '') + '><td class="mark" aria-hidden="true"><i></i></td><td class="who"' + tip + '><div class="nm"><span class="mid">' + esc(m.id) + '</span>' + mdAvailabilityTag(m) + '</div><div class="id">' + esc(m.name || '') + '</div>' + capHtml + '</td>' +
    '<td class="num">' + rateCell(m) + '</td>' + gw +
    '<td>' + (m.default_effort && !m.image_generation ? '<span class="tag ok">' + esc(m.default_effort) + '</span>' : '<span style="color:var(--ink-3)">—</span>') + '</td>' +
    '<td class="efs" style="white-space:normal">' + effs + '</td>' +
    '<td class="num">' + (m.context_length ? Math.round(m.context_length / 1000) + 'K' : '—') + '</td>' +
    outCell(m, pr) + vis + '</tr>';
}
globalThis.mdRowHtml = mdRowHtml; /* wb-export */

// mdTestResults 单模型测试的最近结果（模型 id → 一小段 HTML）。放在渲染数据里而不是
// 直接改 DOM：表格每轮刷新都会重建行，直接写 DOM 的结果会被冲掉。
/* wb-state */ globalThis.mdTestResults = {};

function renderModels() {
  const tb = $('mdBody');
  const sorted = mdSortList(mdAll.filter(m => mdMatch(m)));
  // 下游已隐藏的模型统一排到末尾（各自保持当前排序规则内的相对顺序）；重新打开
  // 即回到排序规则给出的原位置——不额外记忆旧下标，避免两套顺序互相漂移。
  const list = sorted.filter(m => !m.hidden).concat(sorted.filter(m => m.hidden));
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="9"><div class="empty">没有符合当前筛选条件的模型</div></td></tr>';
  } else {
    tb.innerHTML = list.map(m => mdRowHtml(m, mdProbeOf(m.id))).join('');
  }
  const filtered = list.length !== mdAll.length;
  $('mdCount').textContent = !mdAll.length ? ''
    : filtered ? '命中 ' + list.length + ' / ' + mdAll.length + ' 个模型'
    : mdAll.length + ' 个模型';
  $('mdCount').className = filtered ? 'note src-off' : 'note';
}
globalThis.renderModels = renderModels; /* wb-export */

// 行内「下游可见」开关：POST 写 models.hidden（保存即热生效），成功后本地更新
// 并重排——隐藏行落到末尾，重新打开回到排序规则给出的原位置。失败回滚勾选态。
// 行内「网关档位」下拉同表：POST 写 thinking.model_defaults 的精确键。
$('mdBody').addEventListener('change', async ev => {
  const sel = ev.target.closest('select[data-effort-id]');
  if (sel) return saveGatewayEffort(sel);
  const cb = ev.target.closest('input[data-model-id]');
  if (!cb) return;
  const id = cb.dataset.modelId, hidden = !cb.checked;
  cb.disabled = true;
  try {
    await api('model_hidden', { method: 'POST', body: JSON.stringify({ id, hidden }) });
    const m = mdAll.find(x => x.id === id);
    if (m) m.hidden = hidden;
    renderModels();
    toast((hidden ? '已隐藏 ' : '已恢复 ') + id + (hidden ? '（下游不可见）' : '（下游可见）'), 'ok');
  } catch (e) {
    cb.checked = !cb.checked;
    toast('切换失败：' + e.message, 'err');
  } finally { cb.disabled = false; }
});

// saveGatewayEffort 行内「网关档位」：选项即模型支持的档位（含 off），选中即写
// thinking.model_defaults 的「域:模型」精确键并热生效；失败直接重渲染回滚到
// 服务端实际值（比手工还原选中的 option 可靠）。
async function saveGatewayEffort(sel) {
  const id = sel.dataset.effortId, effort = sel.value;
  sel.disabled = true;
  try {
    await api('model_effort', { method: 'POST', body: JSON.stringify({ id, effort }) });
    const m = mdAll.find(x => x.id === id);
    if (m) m.gateway_effort = effort;
    toast('已设置 ' + id + ' 的网关档位 = ' + effort, 'ok');
  } catch (e) {
    toast('设置失败：' + e.message, 'err');
    renderModels();
  } finally { sel.disabled = false; }
}
globalThis.saveGatewayEffort = saveGatewayEffort; /* wb-export */

// 行内「测」（issue #334）：点一下出「账号下拉 + 发」，选中的账号发一条最小对话。
// 服务端是旁路观测——不动选号、冷却、权重，所以这次失败不会影响真实流量。
$('mdBody').addEventListener('click', async ev => {
  const btn = ev.target.closest('button[data-test-id]');
  if (!btn) return;
  const id = btn.dataset.testId;
  const cell = btn.closest('td.vis');
  if (!cell || cell.querySelector('[data-test-pick]')) return;
  let list = lastAccountsList || [];
  if (!list.length) {
    try { const o = await api('overview'); list = Array.isArray(o.accounts) ? o.accounts : []; }
    catch (e) { toast('读取账号列表失败：' + e.message, 'err'); return; }
    if (!list.length) { toast('号池为空，没有可测的账号', 'err'); return; }
  }
  const opts = list.map(s => '<option value="' + esc(s.uid) + '">' +
    esc(remarkText(s.uid, s.nickname || String(s.uid).slice(0, 8))) +
    '（' + (s.realm === 'global' ? '国际版' : '国内版') + (s.disabled ? '·停用' : '') + '）</option>').join('');
  const box = document.createElement('div');
  box.setAttribute('data-test-pick', '1');
  box.style.marginTop = '4px';
  box.innerHTML = '<select style="max-width:150px">' + opts + '</select> ' +
    '<button class="xs primary" type="button" data-go="1">发</button> ' +
    '<button class="xs ghost" type="button" data-cancel="1">取消</button>';
  cell.insertBefore(box, btn);
  const sel = box.querySelector('select');
  box.querySelector('[data-cancel]').addEventListener('click', () => box.remove());
  const go = box.querySelector('[data-go]');
  go.addEventListener('click', async () => {
    const who = sel.selectedOptions[0] ? sel.selectedOptions[0].textContent : sel.value;
    go.disabled = true; go.textContent = '测试中…';
    let r;
    try {
      r = await api('models/test', { method: 'POST', body: JSON.stringify({ uid: sel.value, model: id }) });
    } catch (e) {
      box.remove();
      mdTestResults[id] = '<span class="id" style="color:var(--err)">✗ ' + esc(e.message || String(e)) + '</span>';
      renderModels();
      return;
    }
    box.remove();
    // 结论直接用服务端给的三态：通了 / 额度满（给了重置时刻）/ 其它错误带原始回执。
    const head = r.ok ? '✓ ' : (r.limited ? '⏳ 额度满 ' : '✗ ');
    const bits = [(r.elapsed_ms / 1000).toFixed(1) + 's'];
    if (r.reset_at) bits.push('重置 ' + fmtLocalDateTime(r.reset_at));
    if (!r.ok && r.detail) bits.push(String(r.detail).slice(0, 60));
    // 点了国际站的模型却选了国内站的号：上游必然 11102/11158，先点名，别让人以为是号坏了。
    if (r.realm_mismatch) bits.push('号在' + (r.account_realm === 'global' ? '国际站' : '国内站'));
    mdTestResults[id] = '<div class="id" style="color:' + (r.ok ? 'var(--ok)' : 'var(--err)') + '">' +
      esc(head + bits.join(' · ')) + '</div><div class="id" style="color:var(--ink-3)">' + esc(who) + '</div>';
    renderModels();
    toast(r.ok ? '可用：' + id : '不可用：' + id + (r.detail ? '（' + r.detail + '）' : ''), r.ok ? 'ok' : 'err');
  });
});

function resetModelFilter() {
  mdFilter = { q: '', realm: '', cap: '', effort: '', promo: '', sort: 'default' };
  $('mdQ').value = ''; $('mdRealm').value = ''; $('mdCap').value = '';
  $('mdEffort').value = ''; $('mdPromo').value = ''; $('mdSort').value = 'default';
  prefSet('mdSort', '');
  renderModels();
}
globalThis.resetModelFilter = resetModelFilter; /* wb-export */

// 筛选控件：输入框防抖 120ms（长列表逐字符重排不必每键一次），下拉即时。
/* wb-state */ globalThis.mdQTimer = null;
$('mdQ').oninput = () => {
  clearTimeout(mdQTimer);
  mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
};
for (const [id, key] of [['mdRealm', 'realm'], ['mdCap', 'cap'], ['mdEffort', 'effort'], ['mdPromo', 'promo'], ['mdSort', 'sort']]) {
  const el = $(id);
  if (!el) continue;
  // 排序方式记住上次选择（issue #160）：其余筛选项是一次性查询，排序是长期偏好。
  if (key === 'sort' && mdFilter.sort) el.value = mdFilter.sort;
  el.onchange = () => {
    mdFilter[key] = el.value;
    if (key === 'sort') prefSet('mdSort', el.value === 'default' ? '' : el.value);
    renderModels();
  };
}
$('mdReset').onclick = resetModelFilter;
$('btnModels').onclick = () => loadModels(true);