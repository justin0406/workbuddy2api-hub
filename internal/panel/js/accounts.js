/* accounts.js — 账号池：渲染与筛选、刷新/更新状态、账号操作与分组、导出
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 账号池 ───────────────────────────────────────────────────────── */
/* wb-state */ globalThis.accRealmFilter = 'all';
/* wb-state */ globalThis.lastAccountsList = [];
/* 分组筛选（issue #159）：'' = 全部分组。lastVisibleAccounts 是当前表格真正渲染的行，
   「组内批量」只对它生效——作用域与用户眼前看到的行一致，不会误伤被筛掉的账号。 */
/* wb-state */ globalThis.accGroupFilter = '';
/* wb-state */ globalThis.lastVisibleAccounts = [];

/* 鉴权状态筛选（issue #338）：下拉按 accStateOf 的归类取值，服务端 auth_state 原样保留
   （行内标签与「导出状态清单」仍读它，处置原因不丢）。
   顺序即下拉顺序：先把要动手的排前面，正常号最后。
   选中值按 #160 的本机偏好落盘（LS_PREF 的 accState）：首访仍是「全部状态」，
   用户主动选过一次后刷新/重开保持；选回「全部状态」即删键。 */
const ACC_STATES = [
  ['reauth', '待重登'], ['restricted', '上游封禁'], ['renew_dead', '续期失效'],
  ['session_dead', '疑似登录失效'], ['disabled', '其它禁用'], ['paused', '已暂停选号'],
  ['ok', '正常'],
];
globalThis.ACC_STATES = ACC_STATES; /* wb-export */
/* wb-state */ globalThis.accStateFilter = prefGet('accState');

/* accStateOf 状态下拉的归类（只在前端多一层，不改服务端 auth_state）：
   - 已禁用 → 一律「其它禁用」（服务端按原因给的是 reauth / restricted / disabled，这里不拆）；
   - 未禁用但 RT 已死 / 疑似登录失效 → 保持原枚举（债务优先：别把要处理的号藏进「已暂停」）；
   - 未禁用且暂停选号 → 「已暂停」（新增伪状态：暂停只是临时让位，与禁用不是一回事）；
   - 其余 → 服务端 auth_state（正常）。
   这样「正常」= 真正在选号池里的号，暂停号不再混在里面数。 */
function accStateOf(s) {
  if (s.disabled) return 'disabled';
  const st = s.auth_state || '';
  if (st === 'renew_dead' || st === 'session_dead') return st;
  if (s.paused) return 'paused';
  return st;
}
globalThis.accStateOf = accStateOf; /* wb-export */

/* syncStateFilter 重建状态下拉（数量按全池算，与 realm 页签同口径：筛了国内版也能看到
   全池有 6 个待重登）。选中值在新池里没有就退回「全部状态」，否则会筛出永远空表。
   空池守卫：5s 轮询偶发空快照（lastAccountsList=[]）不能把刚恢复的偏好清掉。 */
function syncStateFilter() {
  const sel = $('accStateFilter');
  if (!sel) return;
  const cnt = {};
  lastAccountsList.forEach(s => { const k = accStateOf(s); cnt[k] = (cnt[k] || 0) + 1; });
  const opts = ACC_STATES.filter(([k]) => cnt[k]);
  if (lastAccountsList.length && accStateFilter && !opts.some(([k]) => k === accStateFilter)) {
    accStateFilter = '';
    prefSet('accState', '');
  }
  setHTML(sel, '<option value="">全部状态</option>' + opts.map(([k, label]) =>
    '<option value="' + k + '">' + esc(label) + ' (' + cnt[k] + ')</option>').join(''));
  sel.value = accStateFilter;
}
globalThis.syncStateFilter = syncStateFilter; /* wb-export */

/* syncGroupFilter 按当前账号列表重建分组下拉（组是自由标签，没有独立的组表可查）。
   选中值不在新列表里就退回「全部分组」——否则筛到一个已清空的组会看到永远空表。
   与 syncStateFilter 同款空池守卫：renderAccounts 会被 5s 轮询用 d.accounts || []
   调用，一次空快照不能把选中值清掉（分组没有持久化，清了就得重选）——吸收上游 #381。 */
function syncGroupFilter() {
  const sel = $('accGroupFilter');
  if (!sel) return;
  const groups = [...new Set(lastAccountsList.map(s => s.group).filter(Boolean))]
    .sort((a, b) => a.localeCompare(b, 'zh'));
  if (lastAccountsList.length && accGroupFilter && !groups.includes(accGroupFilter)) accGroupFilter = '';
  setHTML(sel, '<option value="">全部分组</option>' + groups.map(g =>
    '<option value="' + esc(g) + '">' + esc(g) + ' (' +
    lastAccountsList.filter(s => s.group === g).length + ')</option>').join(''));
  sel.value = accGroupFilter;
}
globalThis.syncGroupFilter = syncGroupFilter; /* wb-export */

function renderAccounts(list) {
  lastAccountsList = Array.isArray(list) ? list : [];
  if (document.activeElement?.matches?.('[data-proxy-uid]')) return;
  const tb = $('accBody');
  const total = lastAccountsList.length;
  const globalCnt = lastAccountsList.filter(s => s.realm === 'global').length;
  const cnCnt = total - globalCnt;

  const elTabs = $('accRealmTabs');
  if (elTabs) {
    const cAll = $('accCntAll'), cCn = $('accCntCn'), cGl = $('accCntGlobal');
    if (cAll) cAll.textContent = total;
    if (cCn) cCn.textContent = cnCnt;
    if (cGl) cGl.textContent = globalCnt;
    elTabs.querySelectorAll('button[data-realm]').forEach(b => {
      b.classList.toggle('on', b.dataset.realm === accRealmFilter);
    });
  }

  let filtered = lastAccountsList;
  if (accRealmFilter === 'cn') {
    filtered = lastAccountsList.filter(s => s.realm !== 'global');
  } else if (accRealmFilter === 'global') {
    filtered = lastAccountsList.filter(s => s.realm === 'global');
  }
  syncGroupFilter();
  if (accGroupFilter) {
    filtered = filtered.filter(s => (s.group || '') === accGroupFilter);
  }
  syncStateFilter();
  // 鉴权状态筛选与 realm/分组是「与」关系：筛了待重登再筛国内版，看的是国内的待重登。
  if (accStateFilter) {
    filtered = filtered.filter(s => accStateOf(s) === accStateFilter);
  }
  lastVisibleAccounts = filtered;
  // 组内批量只在「筛到某一组」时才露出来：全部分组下这几个按钮等于第二个「全部签到」，
  // 白占位还容易点错作用域。
  if ($('accGroupActions')) $('accGroupActions').hidden = !accGroupFilter;

  if (!filtered.length) {
    if (!total) {
      setHTML(tb, '<tr><td colspan="9"><div class="empty"><div class="big">账号池是空的</div>点击右上角「添加账号」，用浏览器登录一个 WorkBuddy 账号</div></td></tr>');
    } else if (accGroupFilter) {
      setHTML(tb, '<tr><td colspan="9"><div class="empty"><div class="big">分组「' + esc(accGroupFilter) + '」下没有账号</div>在「备注」里给账号填上分组后就会出现在这里</div></td></tr>');
    } else if (accStateFilter) {
      setHTML(tb, '<tr><td colspan="9"><div class="empty"><div class="big">当前筛选下没有该鉴权状态的账号</div>换个状态或点「全部状态」看看</div></td></tr>');
    } else if (accRealmFilter === 'cn') {
      setHTML(tb, '<tr><td colspan="9"><div class="empty"><div class="big">暂无国内版账号</div>当前账号池内均为国际版账号（共 ' + globalCnt + ' 个）</div></td></tr>');
    } else if (accRealmFilter === 'global') {
      setHTML(tb, '<tr><td colspan="9"><div class="empty"><div class="big">暂无国际版账号</div>当前账号池内均为国内版账号（共 ' + cnCnt + ' 个）</div></td></tr>');
    }
    return;
  }

  // 「探活」是冻结态专属动作，占独立槽位；整表没有冻结账号时连那一列都不占，
  // 否则中间会空出一条无意义的缝。判定式与行内 cool 同源（只看是否 > 0）。
  const nowF = Date.now();
  const anyFrozen = filtered.some(s => s.disabled || Math.max(s.cool_remaining_sec || 0,
    (new Date(s.until || 0) - nowF) / 1000,
    (new Date(s.breaker_until || 0) - nowF) / 1000, (new Date(s.degrade_until || 0) - nowF) / 1000) > 0);
  setHTML(tb, filtered.map(s => {
    const ul = (new Date(s.until || 0) - Date.now()) / 1000;
    const bl = (new Date(s.breaker_until || 0) - Date.now()) / 1000;
    const dg = (new Date(s.degrade_until || 0) - Date.now()) / 1000;
    const cool = Math.max(s.cool_remaining_sec || 0, ul > 0 ? ul : 0, bl > 0 ? bl : 0, dg > 0 ? dg : 0);
    let cls = '', tag;
    // 标签直接取服务端 auth_state（issue #338）：/healthz 的 reauth_required 与面板 tag
    // 必须同源。此前前端自己判 session_dead_fails>0 打「待重登」，而真正被禁的 reauth 号
    // 只显示「已禁用」——于是 healthz 说 6 个、面板上数不出 6 个。
    if (s.disabled) {
      cls = 'off';
      tag = '<span class="tag bad">' + (ACC_STATES.find(([k]) => k === s.auth_state)?.[1] || '已禁用') + '</span>';
    }
    // 暂停选号：与禁用同属「不可选」，但照常保号（吸收上游 fd835df）
    else if (s.paused) { cls = 'off'; tag = '<span class="tag warn">已暂停选号</span>'; }
    else if (cool > 0) {
      cls = 'cool';
      // 标签按服务端给的 cool_kind 判，不比较秒数：cool_remaining_sec 是服务端
      // 向上取整的整秒，bl 是前端后算的浮点秒，只差几十毫秒 ⇒ bl > cool_remaining_sec
      // 恒为 false，于是「只有熔断」永远显示成「限流冷却」（issue #290）。
      // state.go 已经算出谁截止更晚并写进 cool_kind，前端直接照抄即可。
      const kind = s.cool_kind === 'breaker' ? '熔断'
        : (dg > Math.max(ul, s.cool_remaining_sec || 0) ? '连败降权' : (s.cool_kind === 'hard_credit' ? '积分冷却' : '限流冷却'));
      tag = '<span class="tag warn">' + kind + ' · ' + dur(cool) + '</span>';
    }
    // 保留积分分两档：软线（只停新会话，粘性续轮照跑）/ 硬线（彻底停牌）。
    // 合成一个「保留积分」标签时，运维看不出这个号到底还剩多少余量能用。
    else if (s.reserve_blocked) {
      cls = 'cool';
      tag = '<span class="tag warn">' + (s.reserve_hard_blocked ? '保留积分 · 停牌' : '保留积分 · 停新会话') + '</span>';
    }
    // 会话疑似失效（12153 连续计数已 >0、还没到禁用阈值）：上游已判死、号还留在池里。
    // 此前这种中间态完全不可见，面板照样打「可用」（issue #215 复盘）。
    // 判据走 auth_state（同一枚举），不再自己读 session_dead_fails>0（issue #338）。
    else if (s.auth_state === 'session_dead') { cls = 'cool'; tag = '<span class="tag warn">疑似登录失效 · 待重登</span>'; }
    else tag = '<span class="tag ok">可用</span>' + (s.in_flight ? '' : '');
    // 每日预算（pool.daily_credit_limit）：满额号用警示色标出来——网关已经不给它
    // 派单了，状态列还写「可用」会让人以为池子没毛病。
    const dayLimit = Number(s.daily_credit_limit) || 0;
    const daySpent = Number(s.daily_credit_spent) || 0;
    const dayCapped = s.daily_credit_capped === true;
    if (dayCapped) {
      tag += '<span class="tag bad" style="margin-left:6px" title="今日已满额，网关已停止给它派单，次日 0 点（北京时间）恢复">今日额度已满</span>';
    }
    // 禁用原因分两行：类别+时长（谁来处置、多久了）/ 原始 reason（细节）。
    // 不分行的话「上游封禁 · 3 天前」和一段长 reason 挤在同一行，扫视时读不出重点。
    const dk = s.disabled ? disabledKind(s.reason) : null;
    const dAge = s.disabled ? disabledAge(s.disabled_at) : '';
    const note = s.reason
      ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' +
        (dk ? '<span class="tag ' + dk.tone + '" style="margin-right:6px">' + esc(dk.label) + '</span>' : '') +
        (dAge ? '<span style="margin-right:6px">' + esc(dAge) + '</span>' : '') +
        (dk && dk.action ? '<span>' + esc(dk.action) + '</span>' : '') +
        '<div style="margin-top:2px;opacity:.85">' + esc(s.reason) + '</div></div>'
      : '';
    const rateLimits = rateLimitRowsHtml(s.rate_limited_models, Date.now(), s.realm);
    // 「清冷却」只在真有冷却时出现：放在冷却文案正下方，运维看到「还要等 12m」
    // 的同时就能判断「这是误判」并一键清掉。不占动作列的固定槽位（那里是 7 列
    // grid，多一个按钮整列会错位）。账号级与模型级分两个入口，语义见 pool.ClearCooldown。
    // 「免冷却」是常驻开关（不只在冷却时出现）：它的用途是**预防**——小池/单号部署下
    // 一次抖动就会把所有号一起冷掉。开着时画成 primary，一眼能看出这号不参与冷却惩罚。
    const coolClear = (cool > 0
      ? '<button class="xs ghost" data-a="clear_cool" data-u="' + esc(s.uid) + '" title="清账号级冷却（含软退避计数与模型级独立冷却），不动禁用/暂停/熔断/降权">清冷却</button>'
      : '') +
      ((s.rate_limited_models || []).some(r => r && r.model)
      ? '<button class="xs ghost" data-a="clear_model_cool" data-u="' + esc(s.uid) + '" title="只清模型级独立冷却（6004 限流 / 11102 无此模型），账号级冷却保留">清模型冷却</button>'
      : '') +
      '<button class="xs ' + (s.no_cooldown ? 'primary' : 'ghost') + '" data-a="toggle_no_cool" data-u="' + esc(s.uid) + '" title="' +
        (s.no_cooldown ? '已豁免软冷却（限流 / 模型繁忙）：失败照常记录但不再冷却。点击恢复。'
                       : '豁免软冷却：失败照常记录但不再写冷却。小池/单号部署可避免一次抖动冻住整个池。硬冷却（积分耗尽）不受影响。') +
        '">' + (s.no_cooldown ? '免冷却✓' : '免冷却') + '</button>';
    // 不可续期（issue #296）：上游已判死 refresh token，access token 一到期就再没有
    // 自动续期路径。与冷却/限流不同，它等不回来——必须在那天之前手工重登，所以要把
    // 到期倒计时直接写在行里，而不是让人自己去翻 auths 里的 JWT。
    // 死法（renew_dead_kind，issue #370）也带上：revoked 等窗口过了重登即可，
    // gateway401/12153 往往连重登都救不回来，运维处置不同。
    const renewNote = s.renew_dead
      ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' +
        '<span class="tag bad" style="margin-right:6px">不可续期' +
        (s.renew_dead_kind ? ' · ' + esc(s.renew_dead_kind) : '') + '</span>' +
        (s.access_expires
          ? esc(pkExpiryText(new Date(s.access_expires).getTime())) + '后断服务，需重新登录'
          : 'access token 到期即断服务，需重新登录') +
        '</div>'
      : '';
    const short = s.uid.length > 16 ? s.uid.slice(0, 16) + '…' : s.uid;
    // 企业版不限量：上游 limitNum == -1，网关以 credits_total=-1 透出（见 upstream
    // enterpriseUnlimitedTotal）。此时剩余额度不参与展示，直接标「不限」。
    const unlimited = s.credits_total === -1;
    const cred = unlimited ? '不限'
      : (s.credits == null ? '—' : Number(s.credits).toLocaleString('zh-CN'));
    // 成本台账 tooltip（model_costs）：每模型实测单价（≤0 = 实测免费），运维据此
    // 看「为什么总选它」——免费号垄断 / 单价排序一眼可见。
    let credTip;
    if (unlimited) credTip = '企业版不限量（上游 limitNum=-1）';
    else {
      credTip = (s.enterprise ? '企业版可用额度 ' : '当前可用积分 ')
        + (s.credits == null ? '—' : Number(s.credits).toLocaleString('zh-CN'));
    }
    // 禁用号的 credits 是「当前可用量」= 0（见 pool.activeCredits），真实冻结快照在
    // credits_raw。行内仍显示 0（可用），但把快照放进 tooltip：否则运维看不到死号里
    // 还压着多少积分，误以为余额被清空了。
    if (s.disabled && s.credits_raw > 0) credTip += '\n已禁用：可用 0，冻结快照 ' + s.credits_raw;
    // 保留积分两道阈值（已按 uid 覆盖 → 按域 → 全局 解析后的生效值）。
    // 只画真实配置过的那道：0 = 不保留，写上去反而让人以为「有个 0 的线」。
    if (s.reserve_credits > 0 || s.reserve_credits_soft > 0) {
      credTip += '\n保留积分：硬线 ' + (s.reserve_credits || 0) + '（<= 彻底停牌）· 软线 ' + (s.reserve_credits_soft || 0) + '（<= 只接粘性续轮）';
    }
    if (dayLimit > 0) {
      credTip += '\n今日已用 ' + daySpent + ' / ' + dayLimit +
        (dayCapped ? '（已满额，次日 0 点恢复）' : '');
    }
    const costs = (s.model_costs || []).filter(c => c.model);
    if (costs.length) {
      credTip += '\n实测单价（credits/1K）：\n' + costs.map(c =>
        '  ' + c.model + '：' + (c.cost_per_1k <= 0 ? '免费' : c.cost_per_1k)
        + (c.win_tokens ? '（本窗口 ' + c.win_tokens + ' tok）' : '')).join('\n');
    }
    const frozen = s.disabled || cool > 0;
    // 无个人成长体系的账号（企业版 / 静态 API Key）：签到与成长任务端点在上游对自己
    // 恒失败，按钮点了只会报错，故不渲染；「额度」按钮走企业口径端点照常可用。
    const personal = !(s.enterprise || s.api_key);
    const tu = s.token_usage || {};
    const req = tu.request_count || 0;
    const totalTok = formatTokenCount(tu.total_tokens);
    const totalTokUnit = totalTok === '—' ? '' : '<em>tok</em>';
    const latency = formatLatency(tu.last_latency_ms);
    const rate = formatRate(tu.last_tokens_per_second);
    const usageTitle = '最近一次：' + req + ' 次 / ' + totalTok + ' / 延迟 ' + latency + ' / ' + rate;
    const rawWho = s.nickname || s.uid || '';
    const nameHtml = remarkName(s.uid, s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>');
    const tags = (s.realm === 'global' ? ' <span class="realm-tag">国际版</span>' : '') +
      (s.enterprise ? ' <span class="realm-tag">企业版</span>' : '') +
      (s.api_key ? ' <span class="realm-tag">API Key</span>' : '');
    return '<tr class="' + cls + '" title="uid: ' + esc(s.uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td class="who"><div class="nm"><span class="nm-name" title="' + esc(rawWho) + '">' + nameHtml + '</span>' + tags + '</div><div class="id" title="uid: ' + esc(s.uid) + '">' + esc(short) + '</div>' + accountProxyHTML(s.uid) + '</td>' +
      '<td>' + tag + note + rateLimits + coolClear + renewNote + '</td>' +
      '<td class="cred" title="' + esc(credTip) + '"><div class="n">' + cred + '</div></td>' +
      '<td class="num">' + (s.success_count || 0) + ' <span style="color:var(--ink-3)">/</span> <span style="color:var(--bad)">' + (s.err_total || 0) + '</span></td>' +
      '<td class="num">' + (s.in_flight || 0) + '</td>' +
      '<td class="num usage-cell" title="' + esc(usageTitle) + '"><span class="usage-line" aria-label="' + esc(usageTitle) + '">' +
        '<span class="usage-item usage-count"><b>' + req + '</b><em>次</em></span>' +
        '<span class="usage-item usage-total"><b>' + totalTok + '</b>' + totalTokUnit + '</span>' +
        '<span class="usage-item usage-latency"><b>' + latency + '</b></span>' +
        '<span class="usage-item usage-rate"><b>' + rate + '</b></span>' +
      '</span></td>' +
      '<td class="num" style="color:var(--ink-3)">' + ago(s.last_success) + '</td>' +
      '<td class="acts"><div class="acts-inner' + (anyFrozen ? ' with-probe' : '') + '">' + [
        // 无个人成长体系的账号（企业版 / 静态 API Key）不渲染「签到」「任务」：前者
        // 上游 400「企业账号不支持该操作」，后者 403 growth-only；只留「额度」，点它走
        // /balance，额度由 upstream 的企业口径端点（get-enterprise-user-usage）填充。
        // 八个动作按固定槽位输出，缺位留空 span —— CSS 用 grid 固定列宽，逐行对齐。
        // 「探活」单独占一槽（仅封禁态渲染）：它与「解冻」是两个独立动作，若挤在同一
        // 槽里输出两个按钮，冻结行的列数就与其它行不同，整列又会错位。
        (personal ?
          '<button class="xs ghost" data-a="checkin" data-u="' + esc(s.uid) + '"' + (s.checkin_done ? ' title="今日已签到：重复签发不了积分，点击只是重查状态并刷新余额"' : '') + '>' + (s.checkin_done ? '已签' : '签到') + '</button>' : ''),
        '<button class="xs ghost" data-a="balance" data-u="' + esc(s.uid) + '"' + (s.enterprise ? ' title="刷新企业版已分配额度（上游 get-enterprise-user-usage）"' : '') + '>' + (s.enterprise ? '额度' : '余额') + '</button>',
        (personal ?
          '<button class="xs ghost" data-a="tasks" data-u="' + esc(s.uid) + '">任务</button>' : ''),
        (frozen ? '<button class="xs ghost" data-a="probe_ban" data-u="' + esc(s.uid) + '" title="只读探测上游是否已解封：不 revive、不参与选号、不改任何状态">探活</button>'
                : (anyFrozen ? '' : null)),
        (frozen ? '<button class="xs primary" data-a="revive" data-u="' + esc(s.uid) + '">解冻</button>'
                : (s.paused ? '<button class="xs primary" data-a="resume" data-u="' + esc(s.uid) + '">恢复选号</button>'
                            : '<button class="xs ghost" data-a="pause" data-u="' + esc(s.uid) + '" title="' + (personal ? '退出选号，但照常签到 / 活跃上报 / 保活 / 刷新余额' : '退出选号，但照常保活 / 刷新额度') + '">暂停选号</button>')),
        (s.disabled ? '' : '<button class="xs ghost" data-a="disable" data-u="' + esc(s.uid) + '">禁用</button>'),
        '<button class="xs ghost" data-a="remark" data-u="' + esc(s.uid) + '" title="给这个账号起个备注（存服务端，跨浏览器保留）">备注</button>',
        '<button class="xs ghost danger" data-a="remove" data-u="' + esc(s.uid) + '">移除</button>',
      ].filter(html => html !== null).map(html => html || '<span class="slot" aria-hidden="true"></span>').join('') +
      '</div></td></tr>';
  }).join(''));
}
globalThis.renderAccounts = renderAccounts; /* wb-export */

// renderModelLocks 模型锁池：哪些模型不能用、锁了几个号、还要锁多久。后端已按
// 「整池不可用 → 此刻没号 → 部分限流」排好序，这里只做展示（移植上游 PR #120）。
const ML_STATE = { locked: ['bad', '全池锁定'], starved: ['warn', '此刻无号'], partial: ['ok', '部分限流'] };
globalThis.ML_STATE = ML_STATE; /* wb-export */
/* fallbackTargetFor 查该 (域, 模型) 配置的降级目标（未配置 → 空串）。
   配置键既可能是裸名，也可能带 cn:/global: 前缀，查找顺序必须与网关侧
   lookupFallback 一致：带域前缀的键优先，再回退裸名——只查裸名会让按域
   配置的键整表失效，限流的模型看不到「已路由至」。限流行（rateLimitRowsHtml）
   与锁池表（renderModelLocks）共用；函数声明提升，两处调用均可用。 */
function fallbackTargetFor(model, realm) {
  if (!model) return '';
  const bare = String(model).replace(/^[a-z]+:/, '');
  const t = (overviewData && overviewData.model_fallback) || {};
  return (realm ? t[realm + ':' + bare] : '') || t[model] || t[bare] || '';
}
globalThis.fallbackTargetFor = fallbackTargetFor; /* wb-export */
function renderModelLocks(rows) {
  const tb = $('mlBody');
  const list = Array.isArray(rows) ? rows : [];
  $('mlNote').textContent = list.length ? list.length + ' 个模型受限' : '';
  if (!list.length) {
    setHTML(tb, '<tr><td colspan="8"><div class="empty">当前没有模型级限流 —— 所有模型均可选</div></td></tr>');
    return;
  }
  setHTML(tb, list.map(r => {
    const [cls, label] = ML_STATE[r.state] || ['', r.state || '—'];
    const unlock = r.unlock_at && !/^0001-/.test(r.unlock_at) ? fmtLocalDateTime(r.unlock_at) : '—';
    const fully = r.fully_unlock_at && !/^0001-/.test(r.fully_unlock_at) ? fmtLocalDateTime(r.fully_unlock_at) : '—';
    // 「锁了但请求照样能过」是这张表最容易误读的地方：配了降级路由表时，该模型
    // 在本域不可用，请求已被网关改道到等价模型继续服务。不标出来，会把
    // 「global flash 锁定」直接读成「flash 服务中断」。
    const alt = fallbackTargetFor(r.model, r.realm);
    const route = alt ? '<div class="fb" title="该模型在本域不可用时，请求已自动改道到 ' +
      esc(alt) + '">⤳ 已路由至 ' + esc(alt) + '</div>' : '';
    return '<tr>' +
      '<td><b>' + esc(r.model) + '</b>' + route + '</td>' +
      '<td>' + (r.realm === 'global' ? '国际版' : '国内版') + '</td>' +
      '<td><span class="tag ' + cls + '">' + label + '</span></td>' +
      '<td class="num">' + (r.servable || 0) + ' / ' + (r.total || 0) + '</td>' +
      '<td class="num">' + (r.locked || 0) + '</td>' +
      '<td class="num">' + esc(unlock) + '</td>' +
      '<td class="num">' + esc(fully) + '</td>' +
      '<td title="' + esc(r.reason || '') + '">' + esc(r.reason || '—') + '</td>' +
      '</tr>';
  }).join(''));
}
globalThis.renderModelLocks = renderModelLocks; /* wb-export */

function displayVersion(version) {
  const value = String(version || 'dev').replace(/^v/, '');
  return value === 'dev' ? 'dev' : 'v' + value;
}
globalThis.displayVersion = displayVersion; /* wb-export */

function unknownVersionNote(update) {
  const label = displayVersion(update.current_version) === 'dev' ? '开发构建 · 无法比较版本' : '当前版本无法比较';
  return label + (update.latest_version ? ' · 最新 Release v' + update.latest_version : '');
}
globalThis.unknownVersionNote = unknownVersionNote; /* wb-export */

function renderUpdateStatus(update) {
  if (!update) return;
  updateData = update;
  const unknown = update.current_known === false;
  const local = displayVersion(update.current_version);
  $('navSub').textContent = local;
  $('navVer').textContent = local;
  $('navUpdate').hidden = !update.update_available;
  $('navUpdate').textContent = '有更新';
  $('navUpdate').title = update.update_available ? '发现 v' + update.latest_version + '，点击查看更新操作' : '';
  const note = $('updateNote');
  if (update.installing) {
    note.textContent = '正在准备更新…';
  } else if (update.last_error) {
    note.textContent = '更新失败：' + update.last_error;
  } else if (unknown) {
    note.textContent = unknownVersionNote(update);
  } else if (update.update_available) {
    note.textContent = '发现新版本 v' + update.latest_version + (update.can_install ? '' : ' · 请手动更新');
  } else if (update.latest_version) {
    note.textContent = '已是最新版本 · v' + update.latest_version;
  } else {
    note.textContent = '尚未检查';
  }
  $('btnUpdateInstall').hidden = !update.update_available || !update.can_install;
  $('btnUpdateInstall').disabled = updateBusy || !!update.installing;
  $('btnUpdateRelease').hidden = (!update.update_available && !unknown) || !!update.can_install || !update.release_url;
  $('btnUpdateCheck').disabled = updateBusy || !!update.installing;
  renderUpdateChannel(update);
}
globalThis.renderUpdateStatus = renderUpdateStatus; /* wb-export */

// renderUpdateChannel 展示「更新走哪条通道」与上次失败的归因（issue #198）。
//
// 现场痛点：api.github.com 通、release-assets 被拦时，面板只显示一句原始超时文本，
// 用户既不知道自己有没有走代理，也不知道下一步该配什么。这里把通道名与类目直接
// 摆出来，并把类目翻成一句人话建议。
const UPDATE_CHANNEL_LABEL = {
  'direct': '直连（已关闭环境变量代理）',
  'direct(env)': '直连（跟随环境变量）',
  'proxy': '代理',
  'mirror': '镜像',
  'mirror+proxy': '镜像 + 代理',
};
globalThis.UPDATE_CHANNEL_LABEL = UPDATE_CHANNEL_LABEL; /* wb-export */
const UPDATE_ERROR_ADVICE = {
  'dns': '域名解析失败：检查容器 DNS（可用 dns_servers）与出站策略。',
  'connect': 'TCP 连不上：出站被拦或网络不可达；可配「更新代理」或「镜像前缀」绕行。',
  'tls': 'TLS 握手/证书失败：常见于中间设备劫持或系统 CA 过期；先试镜像。',
  'header-timeout': '等响应头超时：出站到 release-assets 很可能被拦（api.github.com 往往仍通）；配代理或镜像即可。',
  'body-stall': '下载中途停滞：链路抖动或镜像限速；换镜像或配代理。',
  'checksum': '摘要/尺寸不符：下载内容被中间层改写；换回直连或换可信镜像（不要放宽校验）。',
  'http': '对方返回非 200：镜像不可用或前缀路径不对；检查镜像前缀。',
  'proxy-config': '代理地址不合法；只支持 http、https、socks5 三种协议。',
  'mirror-config': '镜像前缀不合法；需要 http 或 https 加主机名加斜杠的形式。',
};
globalThis.UPDATE_ERROR_ADVICE = UPDATE_ERROR_ADVICE; /* wb-export */
function renderUpdateChannel(update) {
  const el = $('updateChannel');
  if (!el) return;
  const bits = ['通道：' + (UPDATE_CHANNEL_LABEL[update.channel] || update.channel || '未知')];
  if (update.proxy_host) bits.push('代理 ' + update.proxy_host);
  if (update.mirror) bits.push('镜像 ' + update.mirror);
  el.textContent = bits.join(' · ');
  const advice = UPDATE_ERROR_ADVICE[update.last_error_kind];
  if (advice) {
    el.textContent += ' ｜ 上次失败[' + update.last_error_kind + ']：' + advice;
    el.style.color = 'var(--warn)';
  } else {
    el.style.color = '';
  }
}
globalThis.renderUpdateChannel = renderUpdateChannel; /* wb-export */

// 测试连通性：分别探「版本元数据」与「资产下载」两条路，把结果逐行摆出来。
// 检查更新只回答「有没有新版本」，通道坏的时候它给不出「坏在哪一段」。
async function probeUpdateChannel() {
  const button = $('btnUpdateProbe');
  const out = $('updateProbeOut');
  button.disabled = true;
  button.textContent = '探测中…';
  out.hidden = false;
  out.textContent = '正在探测…';
  try {
    const r = await api('update/probe', { method: 'POST' });
    const rows = [r.meta, r.asset].filter(Boolean).map(p => {
      const state = p.ok ? '通' : ('失败[' + (p.kind || 'unknown') + ']');
      const extra = p.ok ? ('HTTP ' + p.status) : (p.error || '');
      return p.target + '：' + state + ' · ' + p.elapsed_ms + 'ms · ' + extra;
    });
    out.innerHTML = rows.map(t => '<div>' + esc(t) + '</div>').join('');
    const advice = UPDATE_ERROR_ADVICE[(r.meta && r.meta.kind) || (r.asset && r.asset.kind)];
    if (advice) out.innerHTML += '<div style="color:var(--warn)">' + esc(advice) + '</div>';
    if (r.update) renderUpdateStatus(r.update);
  } catch (e) {
    out.textContent = '探测失败：' + e.message;
  } finally {
    button.disabled = false;
    button.textContent = '测试连通性';
  }
}
globalThis.probeUpdateChannel = probeUpdateChannel; /* wb-export */

async function checkForUpdates() {
  if (updateBusy || updateData?.installing) return;
  updateBusy = true;
  const button = $('btnUpdateCheck');
  button.disabled = true;
  button.textContent = '检查中…';
  try {
    const update = await api('update/check', { method: 'POST' });
    renderUpdateStatus(update);
    let message = '当前已是最新版本';
    if (update.current_known === false) message = unknownVersionNote(update);
    else if (update.update_available) message = '发现新版本 v' + update.latest_version;
    toast(message, update.update_available ? 'ok' : '');
  } catch (e) {
    try { renderUpdateStatus(await api('update')); } catch (_) {}
    toast('检查更新失败：' + e.message, 'err');
  } finally {
    updateBusy = false;
    if (updateData) renderUpdateStatus(updateData);
    button.textContent = '检查更新';
  }
}
globalThis.checkForUpdates = checkForUpdates; /* wb-export */

async function installUpdate() {
  if (updateBusy || !updateData || updateData.installing || !updateData.can_install || !updateData.update_available) return;
  if (!confirm('将安装 v' + updateData.latest_version + ' 并重启服务，期间服务会短暂中断。请避开正在处理的请求，确认继续？')) return;
  const button = $('btnUpdateInstall');
  updateBusy = true;
  button.disabled = true;
  button.textContent = '准备更新…';
  try {
    const result = await api('update/install', { method: 'POST' });
    renderUpdateStatus(result.status);
    toast('更新已准备，服务即将重启', 'ok');
  } catch (e) {
    toast('更新失败：' + e.message, 'err');
  } finally {
    updateBusy = false;
    if (updateData) renderUpdateStatus(updateData);
    button.textContent = '立即更新';
  }
}
globalThis.installUpdate = installUpdate; /* wb-export */

function openLatestRelease() {
  if (updateData && updateData.release_url) open(updateData.release_url, '_blank', 'noopener');
}
globalThis.openLatestRelease = openLatestRelease; /* wb-export */

if ($('btnUpdateCheck')) $('btnUpdateCheck').onclick = checkForUpdates;
if ($('btnUpdateProbe')) $('btnUpdateProbe').onclick = probeUpdateChannel;
if ($('btnUpdateInstall')) $('btnUpdateInstall').onclick = installUpdate;
if ($('btnUpdateRelease')) $('btnUpdateRelease').onclick = openLatestRelease;
if ($('navUpdate')) $('navUpdate').onclick = () => {
  go('config');
  $('updateNote').scrollIntoView({ block: 'center', behavior: 'smooth' });
};

// overviewSig 上一次渲染用的账号+锁池快照（JSON 文本）。轮询每 5 秒一次，内容没变时
// 跳过表格重渲染：重建 innerHTML 会丢掉行内焦点与悬停，29 个号就是每 5 秒抖一次。
/* wb-state */ globalThis.overviewSig = '';
// overviewSeq 世代号：慢响应/后台标签恢复时只认最新一次请求的结果，旧响应丢弃。
/* wb-state */ globalThis.overviewSeq = 0;

async function loadOverview(quiet) {
  const gen = ++overviewSeq;
  try {
    const d = await api('overview');
    if (gen !== overviewSeq) return;
    overviewData = d;
    // 本机旧备注自动上云（只跑一次；不 await，别拖慢首屏渲染）。
    // typeof 守卫：前端用例会把 loadOverview 单独切出来在 vm 里跑，那时这个函数不在作用域内。
    if (typeof autoMigrateRemarks === 'function') autoMigrateRemarks();
    // overview 只带紧凑绑定摘要；全量代理快照由代理页/添加账号按需拉取。
    if (d.account_proxy !== undefined && typeof accountProxyMeta !== 'undefined') accountProxyMeta = d.account_proxy || {};
    // 应用服务端透出的自动刷新间隔（首轮 overview 之后即生效；后续不变则不重建表）。
    if (d.poll_interval_sec !== undefined && d.poll_interval_sec !== null) {
      const sec = Number(d.poll_interval_sec);
      if (Number.isFinite(sec)) {
        const wantAuto = sec >= 0;
        const wantMs = wantAuto ? (sec > 0 ? sec * 1000 : 5000) : pollIntervalMs;
        if (wantAuto !== pollAutoRefresh || wantMs !== pollIntervalMs) {
          pollAutoRefresh = wantAuto;
          pollIntervalMs = wantMs;
          startPolling();
        }
      }
    }
    const previousUpdate = typeof updateData !== 'undefined' ? updateData : null;
    $('sTotal').textContent = d.total;
    $('sHealthy').textContent = d.healthy;
    $('sCooling').textContent = d.cooling;
    $('sDisabled').textContent = d.disabled;
    // 暂停选号单列（issue #125）：它只关选号、照常签到保活，与禁用是两种状态。
    if ($('sPaused')) $('sPaused').textContent = d.paused == null ? '-' : d.paused;
    const creditSum = summarizeRealmCredits(d.accounts || []);
    $('sCredits').textContent = formatRealmCreditVal(creditSum.total, true);
    if ($('sCreditsExpBadge')) {
      const badge = $('sCreditsExpBadge');
      if (creditSum.total.exp7 > 0) {
        badge.textContent = '7日内到期 ' + creditSum.total.exp7.toLocaleString('zh-CN');
        badge.className = 'hero-pct ' + (creditSum.total.earliestDays === 0 ? 'bad' : 'warn');
      } else {
        badge.textContent = '7日内到期 0';
        badge.className = 'hero-pct ok';
      }
    }
    renderRealmCreditTile('sCreditsCn', 'sCreditsCnMeta', 'sCreditsCnExp', creditSum.cn);
    renderRealmCreditTile('sCreditsGlobal', 'sCreditsGlobalMeta', 'sCreditsGlobalExp', creditSum.global);
    $('sSticky').textContent = d.sticky_sessions;
    // 今日救援次数（issue #273）：按类型拼在悬停提示里，卡片上只放合计。
    if ($('sRescue')) {
      const rs = d.rescue_today || {};
      const total = Object.values(rs).reduce((a, n) => a + n, 0);
      $('sRescue').textContent = total;
      const parts = Object.keys(rs).sort().map(k => k + ' ' + rs[k]);
      $('sRescue').title = parts.length ? parts.join(' / ') : 'narration / toolonly / starved';
    }
    if (typeof renderUpdateStatus === 'function') renderUpdateStatus(d.update || { current_version: d.version });
    if (d.update && d.update.update_available &&
      (!previousUpdate || !previousUpdate.update_available || previousUpdate.latest_version !== d.update.latest_version)) {
      toast('发现新版本 v' + d.update.latest_version, 'ok');
    }
    $('navRedis').textContent = d.redis_mode === 'upstash' ? 'Redis 镜像' : '本地内存';
    $('navState').textContent = d.healthy > 0 ? '服务正常' : (d.total ? '无可用账号' : '待添加账号');
    const p = $('navPulse');
    p.className = 'pulse' + (d.healthy > 0 ? '' : (d.total ? ' warn' : ' bad'));
    $('accNote').textContent = d.in_flight_full ? d.in_flight_full + ' 个账号在途占满' : '';
    const up = Math.floor(d.uptime_sec);
    $('subMeta').textContent = '运行 ' + (up >= 86400 ? Math.floor(up / 86400) + ' 天 ' : '') + Math.floor(up % 86400 / 3600) + ' 时 ' + Math.floor(up % 3600 / 60) + ' 分';
    // 只在载荷真变了才重建两张表（见 overviewSig 注释）。cool_remaining_sec 是
    // 服务端按秒递减的倒计时——带进签名会让冷却态下每 5s 必重绘整表；倒计时改由
    // 前端用稳定的 until/breaker_until/degrade_until 本地算。
    const sigAccounts = (d.accounts || []).map(a => {
      if (!a || !a.cool_remaining_sec) return a;
      const c = Object.assign({}, a);
      delete c.cool_remaining_sec;
      return c;
    });
    const sig = JSON.stringify([sigAccounts, d.model_locks || []]);
    if (sig !== overviewSig) {
      overviewSig = sig;
      renderAccounts(d.accounts || []);
      renderModelLocks(d.model_locks);
    }
    // 到期提醒随首页统计一起刷新：只用响应里已有的最早到期快照，零上游请求。
    renderExpirySnapshot(d);
  } catch (e) {
    if (gen !== overviewSeq) return;
    // 轮询（quiet）时也留痕：渲染异常被静默吞掉的表现就是「统计正常、表格空白」
    console.error('[panel] 首页刷新失败', e);
    if (!quiet) toast(e.message, 'err');
  }
}
globalThis.loadOverview = loadOverview; /* wb-export */

/* summarizeRealmCredits 按国内版（cn）与国际版（global）汇总当前可用积分与最近到期总量；
   企业不限量账号（credits_total === -1）单独计数，不虚增数字。 */
function summarizeRealmCredits(accounts, nowMs) {
  const CST_OFF = 8 * 3600 * 1000;
  const DAY_MS = 24 * 3600 * 1000;
  const refMs = Number.isFinite(nowMs) ? nowMs : Date.now();
  const baseDate = new Date(refMs + CST_OFF).toISOString().slice(0, 10);
  const baseMs = Date.parse(baseDate + 'T00:00:00+08:00');
  const dayDiff = dateStr => {
    const ms = Date.parse(dateStr + 'T00:00:00+08:00');
    return Number.isFinite(ms) && Number.isFinite(baseMs) ? Math.round((ms - baseMs) / DAY_MS) : null;
  };
  const accBuckets = a => {
    const raw = Array.isArray(a && a.credits_expiry_buckets) ? a.credits_expiry_buckets : [];
    const out = [];
    for (const b of raw) {
      const date = String((b && b.date) || '').slice(0, 10);
      const remain = Number((b && b.remain) || 0);
      if (date && remain > 0) out.push({ date, remain });
    }
    if (out.length) return out;
    const ms = a && a.credits_earliest_expiry ? Date.parse(a.credits_earliest_expiry) : NaN;
    const remain = Number((a && a.credits_earliest_remaining) || 0);
    if (Number.isFinite(ms) && remain > 0) {
      return [{ date: new Date(ms + CST_OFF).toISOString().slice(0, 10), remain }];
    }
    return [];
  };
  const mk = () => ({ rem: 0, count: 0, unlimited: 0, exp7: 0, dayTotals: {}, earliestDate: '', earliestDays: null, earliestAmt: 0 });
  const total = mk(), cn = mk(), global = mk();
  for (const s of (accounts || [])) {
    if (!s) continue;
    // 已禁用账号不参与选号、不可消耗，overview 里 credits 也已按 0 返回；其到期桶
    // 只是禁用前留下的冻结快照（余额刷新默认跳过禁用号），必须和到期提醒表同口径排除，
    // 否则顶部会冒出「今日到期」的假告警。已暂停账号仍计入。
    if (s.disabled) continue;
    const bucket = s.realm === 'global' ? global : cn;
    const rem = Math.max(0, Number(s.credits) || 0);
    const tot = Number(s.credits_total);
    bucket.count += 1;
    total.count += 1;
    bucket.rem += rem;
    total.rem += rem;
    if (tot === -1) {
      bucket.unlimited += 1;
      total.unlimited += 1;
    }
    for (const b of accBuckets(s)) {
      const days = dayDiff(b.date);
      if (days === null || days < 0) continue;
      bucket.dayTotals[b.date] = (bucket.dayTotals[b.date] || 0) + b.remain;
      total.dayTotals[b.date] = (total.dayTotals[b.date] || 0) + b.remain;
      if (days <= 7) {
        bucket.exp7 += b.remain;
        total.exp7 += b.remain;
      }
    }
  }
  const finalize = info => {
    const dates = Object.keys(info.dayTotals).sort();
    if (dates.length) {
      info.earliestDate = dates[0];
      info.earliestDays = dayDiff(dates[0]);
      info.earliestAmt = info.dayTotals[dates[0]] || 0;
    }
    delete info.dayTotals;
    return info;
  };
  return { total: finalize(total), cn: finalize(cn), global: finalize(global) };
}
globalThis.summarizeRealmCredits = summarizeRealmCredits; /* wb-export */

function formatRealmCreditVal(info, zeroWhenEmpty) {
  if (!info || !info.count) return zeroWhenEmpty ? '0' : '—';
  const remStr = info.rem.toLocaleString('zh-CN');
  if (info.unlimited > 0) return info.rem > 0 ? remStr + ' · 含不限量' : '不限量';
  return remStr;
}
globalThis.formatRealmCreditVal = formatRealmCreditVal; /* wb-export */

function formatRealmExpiry(info) {
  if (!info || !info.count) return { text: '暂无账号', cls: '' };
  if (info.exp7 > 0) {
    const d = info.earliestDays;
    const when = d === 0 ? '今日' : (d === 1 ? '明日' : (info.earliestDate ? info.earliestDate.slice(5) : d + '日后'));
    const detail = info.earliestAmt > 0 && info.earliestAmt < info.exp7
      ? '（' + when + ' ' + info.earliestAmt.toLocaleString('zh-CN') + '）'
      : '（' + when + ' 到期）';
    return {
      text: '7日内到期 ' + info.exp7.toLocaleString('zh-CN') + detail,
      cls: d === 0 ? 'bad' : 'warn',
    };
  }
  return { text: '7日内到期 0', cls: '' };
}
globalThis.formatRealmExpiry = formatRealmExpiry; /* wb-export */

function renderRealmCreditTile(valId, metaId, expId, info) {
  if ($(valId)) $(valId).textContent = formatRealmCreditVal(info, false);
  if ($(metaId)) {
    if (!info || !info.count) {
      $(metaId).textContent = '0 账号';
    } else {
      const parts = [info.count + ' 账号'];
      if (info.unlimited > 0) parts.push('含 ' + info.unlimited + ' 不限量');
      $(metaId).textContent = parts.join(' · ');
    }
  }
  if ($(expId)) {
    const exp = formatRealmExpiry(info);
    $(expId).textContent = exp.text;
    $(expId).className = 'rexp' + (exp.cls ? ' ' + exp.cls : '');
  }
}
globalThis.renderRealmCreditTile = renderRealmCreditTile; /* wb-export */

$('accBody').addEventListener('click', async ev => {
  const b = ev.target.closest('button[data-a]');
  if (!b) return;
  const u = b.dataset.u, a = b.dataset.a;
  // 行内「备注」打开编辑器（备注 / 分组都存服务端，保存时才提交改动行）：提前返回，
  // 跳过下面的 disable 与 confirm。
  if (a === 'remark') { openRemarks(u); return; }
  if (a === 'remove' && !confirm('移除账号将删除池状态与 auths/ 下的凭证文件，且不可恢复。确认移除？')) return;
  if (a === 'disable' && !confirm('禁用后该账号不再参与选号（保号任务默认也跳过），需手动解冻才能恢复。若只是想临时让位、仍要保号，请改用「暂停选号」。确认禁用？')) return;
  b.disabled = true;
  try {
    if (a === 'checkin') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/checkin', { method: 'POST' });
      const note = checkinResultNote(r);
      toast(note.message, note.severity);
    } else if (a === 'balance') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/balance', { method: 'POST' });
      toast('余额已更新：' + r.credits + (r.credits_total > 0 ? ' / ' + r.credits_total : ''), 'ok');
    } else if (a === 'probe_ban') {
      // 只读探测：后端不改任何池状态，所以这里**不刷新** overview（没有变化）。
      // 结论用 toast 说清处置动作，而不是只报一句「仍被封」——运维要知道下一步做什么。
      const r = await api('accounts/' + encodeURIComponent(u) + '/probe_ban', { method: 'POST' });
      const map = {
        lifted: ['已解封，可以点「解冻」恢复使用', 'ok'],
        still_banned: ['仍被封禁，继续等待（勿反复 revive，可能加重风控）', 'warn'],
        blocked: ['会话仍有效，但被上游风控拦截（可能仍是封禁）—— 继续观察', 'warn'],
        session_dead: ['不是封禁问题 —— 登录态失效，需重新登录', 'warn'],
        inconclusive: ['探测无明确结论（网络/限流等），稍后再试', 'warn'],
        unknown: ['无法探测：上游客户端未配置', 'err'],
      };
      const m = map[r.verdict] || [r.verdict + (r.detail ? '：' + r.detail : ''), 'warn'];
      toast(m[0], m[1]);
      return; // 探测不改变状态，跳过下面的 loadOverview
    } else if (a === 'revive') {
      await api('accounts/' + encodeURIComponent(u) + '/revive', { method: 'POST' });
      toast('已解冻', 'ok');
    } else if (a === 'clear_cool') {
      if (!confirm('清除该账号的冷却（含软退避计数与模型级独立冷却）？\n不会解除禁用/暂停/熔断/连败降权——这些请用「解冻」或「恢复选号」。')) return;
      const r = await api('accounts/' + encodeURIComponent(u) + '/clear_cooldown', { method: 'POST' });
      toast(r.cleared ? '已清除冷却' : '本来就没有冷却', r.cleared ? 'ok' : 'warn');
    } else if (a === 'toggle_no_cool') {
      // 目标状态从按钮当前样式反推（primary = 已开）：这里拿不到账号 Status 对象，
      // 而按钮本身就是渲染时按 s.no_cooldown 画出来的，读它比再取一份状态更省且不会错位。
      const on = !b.classList.contains('primary');
      await api('accounts/' + encodeURIComponent(u) + '/no_cooldown', { method: 'POST', body: JSON.stringify({ on }) });
      toast(on ? '已开启免冷却（软冷却不再生效）' : '已关闭免冷却', 'ok');
    } else if (a === 'clear_model_cool') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/clear_model_cooldowns', { method: 'POST' });
      toast(r.cleared > 0 ? '已清除 ' + r.cleared + ' 条模型级冷却' : '没有模型级冷却', r.cleared > 0 ? 'ok' : 'warn');
    } else if (a === 'disable') {
      await api('accounts/' + encodeURIComponent(u) + '/disable', { method: 'POST' });
      toast('已禁用', 'ok');
    } else if (a === 'pause') {
      await api('accounts/' + encodeURIComponent(u) + '/pause', { method: 'POST' });
      toast('已暂停选号（签到 / 保活照常）', 'ok');
    } else if (a === 'resume') {
      await api('accounts/' + encodeURIComponent(u) + '/resume', { method: 'POST' });
      toast('已恢复选号', 'ok');
    } else if (a === 'tasks') {
      openTasks(u);
    } else if (a === 'remove') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/remove', { method: 'POST' });
      toast(r.file_error ? '已移除（凭证文件删除失败：' + r.file_error + '）' : '已移除', 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally {
    b.disabled = false;
    if (a !== 'tasks') invalidatePackages();
    loadOverview(true);
  }
});

$('btnCheckinAll').onclick = async () => {
  try { await api('checkin_all', { method: 'POST' }); toast('全部签到已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};
$('btnKeepaliveAll').onclick = async () => {
  try { await api('keepalive_all', { method: 'POST' }); toast('全部保活已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};
$('btnTravelAll').onclick = async () => {
  try { await api('travel_all', { method: 'POST' }); toast('旅行巡检已开始（含领养链路），结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};
$('btnActivityAll').onclick = async () => {
  try { await api('activity_all', { method: 'POST' }); toast('活跃上报已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};

/* 导出账号（issue #287）：走 fetch+blob 而不是 location.href——设了 api_key 时裸跳转
   带不上 Authorization 头，只会拿到 401。 */
$('btnAccExport').onclick = async () => {
  const btn = $('btnAccExport');
  btn.disabled = true;
  try {
    const h = {};
    const k = localStorage.getItem(LS_KEY);
    if (k) h['Authorization'] = 'Bearer ' + k;
    const r = await fetch('api/accounts/export', { method: 'POST', headers: h });
    if (!r.ok) { const d = await r.json().catch(() => ({})); throw new Error(d.error || ('HTTP ' + r.status)); }
    const url = URL.createObjectURL(await r.blob());
    const a = document.createElement('a');
    a.href = url;
    a.download = 'wb2api-accounts.json';
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 10000);
    toast('已导出（含 token，注意保管）', 'ok');
  } catch (e) { toast('导出失败：' + e.message, 'err'); }
  finally { btn.disabled = false; }
};
/* 导出状态清单（issue #338）：不含 token，范围=当前筛选视图。CSV 在浏览器本地生成——
   数据本来就在 lastVisibleAccounts 里（auth_state 由 /panel/api/accounts 下发），
   加一个后端导出端点等于把同一份快照再算一遍，还多一处要跟筛选口径对齐。 */
if ($('btnAccStateCsv')) $('btnAccStateCsv').onclick = () => {
  if (!lastVisibleAccounts.length) { toast('当前视图没有可导出的账号', 'err'); return; }
  mrlDownload('wb2api-account-state-' + mrlStamp() + '.csv', accStateCsvText(lastVisibleAccounts), 'text/csv;charset=utf-8');
  toast('已导出 ' + lastVisibleAccounts.length + ' 个账号的状态（不含 token）', 'ok');
};
if ($('accStateFilter')) {
  $('accStateFilter').onchange = () => {
    accStateFilter = $('accStateFilter').value;
    // 选「全部状态」（空值）= 删键：用户的清除动作必须真的清掉记忆。
    prefSet('accState', accStateFilter);
    renderAccounts(lastAccountsList);
  };
}
if ($('accRealmTabs')) {
  $('accRealmTabs').addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-realm]');
    if (!btn) return;
    const r = btn.dataset.realm;
    if (r === accRealmFilter) return;
    accRealmFilter = r;
    renderAccounts(lastAccountsList);
  });
}
if ($('accGroupFilter')) {
  $('accGroupFilter').onchange = () => {
    accGroupFilter = $('accGroupFilter').value;
    renderAccounts(lastAccountsList);
  };
}
/* 组内批量（issue #159）：作用域 = 当前表格里可见的行（lastVisibleAccounts），
   逐号打已有的单号接口——不新增批量端点，也不改调度器。签到跳过企业版/静态 Key
   与已禁用号：它们的签到端点注定 4xx，统计里不该算失败。 */
const GROUP_ACT = {
  checkin: { verb: '签到', ok: s => !s.enterprise && !s.api_key && !s.disabled },
  pause: { verb: '暂停选号', ok: s => !s.paused && !s.disabled },
  resume: { verb: '恢复选号', ok: s => s.paused },
};
globalThis.GROUP_ACT = GROUP_ACT; /* wb-export */
if ($('accGroupActions')) {
  $('accGroupActions').addEventListener('click', async ev => {
    const b = ev.target.closest('button[data-gact]');
    if (!b) return;
    const act = GROUP_ACT[b.dataset.gact];
    if (!act) return;
    const targets = lastVisibleAccounts.filter(act.ok);
    if (!targets.length) { toast('当前分组里没有需要「' + act.verb + '」的账号', 'warn'); return; }
    // 恢复选号把号推回流量池、暂停选号把它撤出来，都影响在线请求，先确认再动手。
    if (b.dataset.gact !== 'checkin' &&
        !confirm('对分组「' + accGroupFilter + '」的 ' + targets.length + ' 个账号执行「' + act.verb + '」？')) return;
    b.disabled = true;
    let ok = 0, already = 0, skippedN = 0;
    const bad = [];
    for (const s of targets) {
      const name = remarkText(s.uid, s.nickname || String(s.uid).slice(0, 8));
      try {
        const r = await api('accounts/' + encodeURIComponent(s.uid) + '/' + b.dataset.gact, { method: 'POST' });
        /* 签到端点对失败也回 200（错误在 body 里）：只按 HTTP 成功计数，会把「今天早就
           签过」和上游拒签一起算进「成功 N 个」——hub#875 那类误报的同一个根。
           按 checkin_state 分开统计，already / 不适用（国际区号等）各自单独报，不冒充新签到。 */
        if (b.dataset.gact === 'checkin') {
          const c = checkinBatchResult(r);
          if (c.already) { already++; continue; }
          if (c.skipped) { skippedN++; continue; }
          if (!c.ok) { bad.push(name + '：' + c.text); continue; }
        }
        ok++;
      } catch (e) { bad.push(name + '：' + e.message); }
    }
    b.disabled = false;
    const tail = bad.length ? '，失败 ' + bad.length + ' 个（' + bad[0] + '）' : '';
    toast(b.dataset.gact === 'checkin'
      ? '组内签到：新签到 ' + ok + ' 个' + (already ? '，今日已签 ' + already + ' 个' : '') + (skippedN ? '，不适用 ' + skippedN + ' 个' : '') + tail
      : '组内' + act.verb + '：成功 ' + ok + ' 个' + tail,
      bad.length ? 'warn' : 'ok');
    loadOverview(true);
  });
}