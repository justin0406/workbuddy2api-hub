/* config.js — 配置页：加载/保存、字段映射、时效字段校验
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 配置 ─────────────────────────────────────────────────────────── */
const CFG_MAP = {
  listen: ['listen'], api_key: ['api_key'],
  package_detail_limit: ['panel', 'package_detail_limit'],
  update_auto_enabled: ['update', 'auto_enabled'], update_auto_time: ['update', 'auto_time'],
  update_proxy: ['update', 'proxy'], update_mirror: ['update', 'mirror'],
  update_proxy_from_env: ['update', 'proxy_from_env'],
  poll_interval_sec: ['panel', 'poll_interval_sec'],
  checkin_hours: ['schedule', 'checkin_hours'], checkin_enabled: ['schedule', 'checkin_enabled'], growth_hours: ['schedule', 'growth_hours'], growth_enabled: ['schedule', 'growth_enabled'],
  travel_hours: ['schedule', 'travel_hours'], travel_enabled: ['schedule', 'travel_enabled'],
  activity_hours: ['schedule', 'activity_hours'], activity_enabled: ['schedule', 'activity_enabled'],
  web_activity_enabled: ['schedule', 'web_activity_enabled'],
  growth_hours: ['schedule', 'growth_hours'], growth_enabled: ['schedule', 'growth_enabled'],
  growth_concurrency: ['schedule', 'growth_concurrency'],
  include_disabled_in_tasks: ['schedule', 'include_disabled_in_tasks'],
  keepalive_hours: ['schedule', 'keepalive_hours'], keepalive_enabled: ['schedule', 'keepalive_enabled'],
  keepalive_refresh_window: ['schedule', 'keepalive_refresh_window'],
  balance_refresh_enabled: ['schedule', 'balance_refresh_enabled'], balance_refresh_minutes: ['schedule', 'balance_refresh_minutes'],
  task_sweep_enabled: ['schedule', 'task_sweep_enabled'], task_sweep_minutes: ['schedule', 'task_sweep_minutes'],
  account_spread_minutes: ['schedule', 'account_spread_minutes'], account_spread_min_gap_seconds: ['schedule', 'account_spread_min_gap_seconds'],
  balance_refresh_jitter_permill: ['schedule', 'balance_refresh_jitter_permill'], task_sweep_jitter_permill: ['schedule', 'task_sweep_jitter_permill'],
  makeup_cards_per_round: ['schedule', 'makeup_cards_per_round'],
  max_in_flight: ['pool', 'max_in_flight'], max_in_flight_global: ['pool', 'max_in_flight_global'],
  max_tpm: ['pool', 'max_tpm'], max_tpm_global: ['pool', 'max_tpm_global'],
  min_dispatch_interval: ['pool', 'min_dispatch_interval'], min_dispatch_jitter: ['pool', 'min_dispatch_jitter'],
  dispatch_max_wait: ['pool', 'dispatch_max_wait'],
  breaker_threshold: ['pool', 'breaker_threshold'],
  degrade_threshold: ['pool', 'degrade_threshold'], degrade_cooldown: ['pool', 'degrade_cooldown'],
  degrade_cooldown_max: ['pool', 'degrade_cooldown_max'],
  cost_explore_interval: ['pool', 'cost_explore_interval'],
  balance_window: ['pool', 'balance_window'],
  daily_credit_limit: ['pool', 'daily_credit_limit'],
  credit_floor: ['pool', 'credit_floor'], credit_floor_max_rate: ['pool', 'credit_floor_max_rate'],
  restriction_hold_seconds: ['upstream', 'restriction_hold_seconds'],
  merge_aliases_in_usage: ['models', 'merge_aliases_in_usage'],
  image_format_convert: ['features', 'image_format_convert'],
  prefer_expiring: ['pool', 'prefer_expiring'], expiring_soon: ['pool', 'expiring_soon'],
  expiring_today_first: ['pool', 'expiring_today_first'],
  expiring_first_days: ['pool', 'expiring_first_days'],
  soft_rate: ['cooldown', 'soft_rate'], soft_rate_max: ['cooldown', 'soft_rate_max'],
  breaker_cooldown: ['pool', 'breaker_cooldown'], breaker_cooldown_max: ['pool', 'breaker_cooldown_max'],
  idle_weight_per_hour: ['pool', 'idle_weight_per_hour'], idle_weight_max: ['pool', 'idle_weight_max'],
  reserve_credits: ['pool', 'reserve_credits'], reserve_credits_soft: ['pool', 'reserve_credits_soft'],
  // 主动额度扫描（真计费）：开关与模型白名单要重启，周期/条数/阈值热生效。
  quota_scan_enabled: ['pool', 'quota_scan_enabled'],
  quota_scan_interval_minutes: ['pool', 'quota_scan_interval_minutes'],
  quota_scan_batch: ['pool', 'quota_scan_batch'],
  quota_scan_max_fails: ['pool', 'quota_scan_max_fails'],
  quota_scan_models: ['pool', 'quota_scan_models'],
  ttl: ['session_sticky', 'ttl'],
  // 智能设定会话粘性（按模型缓存时间统计自动调参）与手动按模型 TTL。
  session_smart_ttl: ['session_sticky', 'smart_ttl'],
  session_model_ttl: ['session_sticky', 'model_ttl'],
  session_auto_apply_interval: ['session_sticky', 'auto_apply_interval'],
  session_eval_interval: ['session_sticky', 'eval_interval'],
  session_sample_window: ['session_sticky', 'sample_window'],
  session_min_samples: ['session_sticky', 'min_samples'],
  session_change_threshold_percent: ['session_sticky', 'change_threshold_percent'],
  timeout_seconds: ['upstream', 'timeout_seconds'], header_timeout_seconds: ['upstream', 'header_timeout_seconds'],
  idle_timeout_seconds: ['upstream', 'idle_timeout_seconds'], user_agent: ['upstream', 'user_agent'],
  max_conns_per_origin: ['upstream', 'max_conns_per_origin'],
  prompt_mode: ['prompt', 'mode'], prompt_file: ['prompt', 'file'],
  keep_recent_rounds: ['prompt', 'keep_recent_rounds'],
  sanitize_blacklist_fingerprints: ['features', 'sanitize_blacklist_fingerprints'],
  sanitize_brand_scope: ['features', 'sanitize_brand_scope'],
  response_identity_restore: ['features', 'response_identity_restore'],
  embeddings_enabled: ['features', 'embeddings_enabled'],
  embeddings_cache: ['features', 'embeddings_cache'],
  tts_enabled: ['features', 'tts_enabled'],
  asr_enabled: ['features', 'asr_enabled'],
  three_d_enabled: ['features', 'three_d_enabled'],
  hosted_web_search_enabled: ['features', 'hosted_web_search_enabled'],
  session_sticky_enabled: ['session_sticky', 'enabled'],
  request_client_info: ['logging', 'request_client_info'],
  request_archive_context: ['logging', 'request_archive_context'],
  ip_blacklist: ['security', 'ip_blacklist'],
  models_hidden: ['models', 'hidden'],
  models_allowed: ['models', 'allowed'],
  models_aliases: ['models', 'aliases'],
  models_bare_realm: ['models', 'bare_realm'],
  models_routes: ['models', 'routes'],
  thinking_enabled: ['thinking', 'enabled'],
  thinking_default_effort: ['thinking', 'default_effort'],
  cn_chat_base: ['cn', 'chat_base'], cn_billing_base: ['cn', 'billing_base'],
  global_chat_base: ['global', 'chat_base'], global_billing_base: ['global', 'billing_base'],
};
globalThis.CFG_MAP = CFG_MAP; /* wb-export */
/* 「覆盖型」文本字段：空串本身是有意义的取值（= 回落到内置默认），必须照发。
 *
 * 其余文本字段保持「空 = 不下发」的既有语义——那是防误清空的保护，不是 bug：
 * 表单里某个框没填，通常意味着"没改"，把它当成"请清空"会静默抹掉配置。
 *
 * 但覆盖型字段正好相反：清空 = 明确要求回到默认。漏发它们会让面板显示"已保存"
 * 而值其实没变（吸收上游 10e17ef：user_agent 清空后 config.json 里仍是旧值）。
 *
 * 刻意不含 api_key：清空它 = 关闭整个鉴权，误触代价是网关变成无鉴权公开服务。
 * 该字段（以及提示文案"留空 = 不鉴权"与现状不符的问题）单独处理。
 *
 * update_proxy / update_mirror 也是覆盖型（后端空串 = 直连/不设代理，issue #399）。
 */
const CLEARABLE_CFG = new Set(['user_agent', 'prompt_file', 'cn_chat_base', 'cn_billing_base', 'global_chat_base', 'global_billing_base', 'models_bare_realm', 'update_proxy', 'update_mirror']);
globalThis.CLEARABLE_CFG = CLEARABLE_CFG; /* wb-export */

function dig(obj, path) { return path.reduce((o, k) => (o == null ? undefined : o[k]), obj); }
globalThis.dig = dig; /* wb-export */
function put(obj, path, val) {
  let o = obj;
  for (let i = 0; i < path.length - 1; i++) { if (typeof o[path[i]] !== 'object' || o[path[i]] === null) o[path[i]] = {}; o = o[path[i]]; }
  o[path[path.length - 1]] = val;
}
globalThis.put = put; /* wb-export */

async function loadConfig() {
  try {
    const d = await api('config');
    cfgLoaded = d.config;
    $('cfgPath').textContent = d.path || '';
    const f = $('cfgForm');
    const managed = d.environment_managed_fields || [];
    for (const [name, path] of Object.entries(CFG_MAP)) {
      const el = f.elements[name];
      if (!el) continue;
      el.disabled = managed.includes(path.join('.'));
      el.title = el.disabled ? '此项由启动环境变量设置，请在部署配置中修改。' : '';
      const v = dig(cfgLoaded, path);
      if (el.type === 'checkbox') el.checked = !!v;
      else if (Array.isArray(v)) el.value = v.join(', ');
      // 按模型覆盖档位（对象）：回显成「模型=档位」多行文本，与 textarea 输入同形。
      else if (v && typeof v === 'object') el.value = Object.entries(v).map(([k, x]) => k + '=' + x).join('\n');
      else el.value = v == null ? '' : v;
    }
    markDurationFields(); // 回填后重置校验态（清掉残留红框；现值来自后端必然合法）
    // 思考档位策略是「三选一单选组」（客户端优先 / 网关优先·只档位 / 网关优先·档位+开关），
    // 由两个既有配置键（client_priority + override_scope）推导，格式不变、手改配置仍生效。
    // 无 iterable NodeList 的 DOM 桩（故障注入/老测试）下静默跳过：只影响回显，不影响保存。
    const mode = thinkingModeOf(cfgLoaded.thinking);
    try {
      for (const r of f.querySelectorAll('input[name="thinking_mode"]')) r.checked = r.value === mode;
    } catch (e) { /* DOM 桩没有 NodeList 迭代器 */ }
    $('cfgKey').disabled = !!d.api_key_env_managed;
    $('cfgKey').title = d.api_key_env_managed ? '访问密钥由启动环境变量设置，请在部署配置中修改。' : '';
    $('cfgNote').textContent = managed.length ? '由启动环境管理：' + managed.join('、') : '';
    refreshEffortDowngradeNote(); // 回填后按当前值算一次降级提示
    loadCacheStats(); // 配置页顺带刷新模型缓存时间统计（失败不影响配置回填）
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); }
}
globalThis.loadConfig = loadConfig; /* wb-export */

/* 模型缓存时间统计（/panel/api/cache_stats）：每模型样本数、最长命中/失效 P25、建议 TTL 与当前生效值。
   只读展示；自动应用开关与参数在配置表单里（保存即热生效）。 */
function fmtDurMs(ms) {
  if (!ms || ms <= 0) return '—';
  const s = Math.round(ms / 1000);
  if (s < 60) return s + 's';
  const m = s / 60;
  if (m < 60) return (Math.round(m * 10) / 10) + 'm';
  const h = m / 60;
  if (h < 48) return (Math.round(h * 10) / 10) + 'h';
  return (Math.round(h / 24 * 10) / 10) + 'd';
}
globalThis.fmtDurMs = fmtDurMs; /* wb-export */
const CACHE_STAT_SOURCE = { manual: '手动', auto: '自动', last_auto: '上一次生效', global: '全局' };
globalThis.CACHE_STAT_SOURCE = CACHE_STAT_SOURCE; /* wb-export */
function fmtIsoShort(s) {
  if (!s) return '—';
  const t = new Date(s);
  if (isNaN(t.getTime())) return String(s);
  const p = n => String(n).padStart(2, '0');
  return p(t.getMonth() + 1) + '-' + p(t.getDate()) + ' ' + p(t.getHours()) + ':' + p(t.getMinutes());
}
globalThis.fmtIsoShort = fmtIsoShort; /* wb-export */
async function loadCacheStats() {
  const box = $('cacheStatsBox');
  if (!box) return;
  try {
    const d = await api('cache_stats');
    const s = d.data || {};
    const rows = (s.models || []).map(m => {
      const up = m.has_upper ? fmtDurMs(m.invalid_p25_ms) : '—';
      const sug = m.suggestion_ms ? fmtDurMs(m.suggestion_ms)
        : (m.insufficient ? esc(m.insufficient) : '—');
      const activeTip = m.active_valid_samples ? ' title="另有 ' + m.active_valid_samples + ' 次任务内短间隔命中未计入"' : '';
      return '<tr><td>' + esc(m.model) + '</td><td' + activeTip + '>' + (m.valid_samples || 0) + '</td><td>' +
        fmtIsoShort(m.last_valid) + '</td><td>' +
        (m.invalid_samples || 0) + '</td><td>' + fmtIsoShort(m.last_invalid) + '</td><td>' +
        fmtDurMs(m.valid_max_ms) + '</td><td>' + up +
        '</td><td>' + sug + '</td><td>' + fmtDurMs(m.effective_ms) + '</td><td>' +
        esc(CACHE_STAT_SOURCE[m.source] || m.source || '') + '</td><td>' +
        esc(m.next_change_at || '—') + '</td></tr>';
    }).join('');
    box.innerHTML = '<div class="hint" style="margin-bottom:6px">智能设定：' + (s.smart_ttl ? '开启' : '关闭') +
      '；全局 TTL ' + fmtDurMs(s.global_ttl_ms) + '；样本窗口 ' + fmtDurMs(s.sample_window_ms) +
      '；最少有效样本 ' + (s.min_samples || 0) + '；改动阈值 ' + (s.change_threshold_percent || 0) + '%' +
      '；自动调整间隔 ' + fmtDurMs(s.auto_apply_interval_ms) +
      '；评估节拍 ' + fmtDurMs(s.eval_interval_ms) + '（更新于 ' + esc(s.updated_at || '') + '）</div>' +
      (rows ? '<table class="acc"><thead><tr><th>模型</th><th>有效样本</th><th>最近有效</th><th>失效样本</th><th>最近失效</th>' +
        '<th>有效最大</th><th>失效 P25</th><th>建议 TTL</th><th>生效 TTL</th><th>来源</th><th>下次可调整</th></tr></thead><tbody>' +
        rows + '</tbody></table>'
        : '<div class="hint">还没有模型样本：通过网关发起多轮对话（同账号同会话，上游返回缓存命中/未命中）后会自动出现；' +
          '建议值需要该模型累计 ≥' + (s.min_samples || 0) + ' 个有效样本才会显示。</div>');
  } catch (e) {
    box.innerHTML = '<div class="hint">统计不可用：' + esc(e.message) + '</div>';
  }
}
globalThis.loadCacheStats = loadCacheStats; /* wb-export */

/* 默认网关档位不支持提示：选中档位若高于/低于某些模型的支持范围，网关会按
   「≤ 目标档的最高支持档，没有更低的正档则取最低正档」降级（off 不参与降级）。
   数据来自 /panel/api/models 的 gateway_effort_wanted vs gateway_effort——
   后端用出站同一套 ResolveGatewayEffort 算的，提示与真实注入不会漂移。

   只在「改了默认档」时才需要重算，但模型目录是异步拉的（可能比配置晚到），
   所以两处都调：配置回填后、模型列表加载后。目录为空时静默隐藏（不编造）。 */
function refreshEffortDowngradeNote() {
  const el = $('effortDowngradeNote');
  if (!el) return;
  const sel = $('cfgForm') && $('cfgForm').elements['thinking_default_effort'];
  const want = sel ? String(sel.value || '').trim().toLowerCase() : '';
  const models = (typeof mdAll !== 'undefined' && Array.isArray(mdAll)) ? mdAll : [];
  if (!want || !models.length) { el.textContent = ''; return; }
  // 只统计「真正会降级」的模型：目标档与生效档不同，且生效档非空（空 = 不改写，
  // 比如该模型根本没声明档位，不属于降级）。
  const downgraded = models.filter(m => {
    const got = String(m.gateway_effort || '').trim().toLowerCase();
    const w = String(m.gateway_effort_wanted || '').trim().toLowerCase();
    return got && w === want && got !== want;
  });
  if (!downgraded.length) { el.textContent = ''; return; }
  // 按落点聚合，最多列前三个，其余归到「等 N 个」——几十个模型全列出来会把面板撑爆。
  const byTarget = {};
  for (const m of downgraded) {
    const t = String(m.gateway_effort || '').toLowerCase();
    (byTarget[t] || (byTarget[t] = [])).push(m.id || '');
  }
  const parts = Object.keys(byTarget).sort().map(t => byTarget[t].length + ' 个降到 ' + t);
  el.textContent = '⚠ 当前有 ' + downgraded.length + ' 个模型不支持 ' + want + '：' + parts.join('、') +
    '（逐个模型可在「模型与档位」页的「网关档位」列单独指定）';
}
globalThis.refreshEffortDowngradeNote = refreshEffortDowngradeNote; /* wb-export */
// thinkingModeOf 由 thinking.client_priority + override_scope 推导三选一的选中项。
// 缺省（未写客户端优先）= 客户端优先，与 config 默认值一致。
function thinkingModeOf(t) {
  t = t || {};
  if (t.client_priority !== false) return 'client';
  return String(t.override_scope || '').toLowerCase() === 'all' ? 'all' : 'level';
}
globalThis.thinkingModeOf = thinkingModeOf; /* wb-export */

function collectConfig() {
  const f = $('cfgForm'), out = {};
  for (const [name, path] of Object.entries(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    let v;
    if (el.type === 'checkbox') v = el.checked;
    else if (el.type === 'number') { v = el.value.trim() === '' ? undefined : Number(el.value); }
    // 硬路由窗口天数是 <select>，但后端字段是整数：显式转 Number（与 number 输入同口径）。
    else if (name === 'expiring_first_days') { v = el.value.trim() === '' ? undefined : Number(el.value); }
    else {
      const raw = el.value.trim();
      // 逗号/空白分隔的列表字段：空 = 显式清空黑名单（空数组照发，否则删不掉条目）。
      // 白名单同款语义（issue #68）：空串显式发空数组 = 关闭白名单。
      if (name === 'models_hidden' || name === 'models_allowed') v = raw.split(/[,，\s]+/).filter(Boolean);
      // routes 的条目形如 "claude-*=global"，不能按空白切（名字里没有空白，但保守按逗号）
      if (name === 'models_routes') v = raw.split(/[,，\n]+/).map((x) => x.trim()).filter(Boolean);
      // 额度扫描模型白名单：同样的列表语义，空串 = 显式发空数组（回落「按实测模型自动选」）。
      else if (name === 'quota_scan_models') v = raw.split(/[,，\s]+/).filter(Boolean);
      // 入站 IP 黑名单（issue #244）：同上，空串 = 发空数组（清空黑名单，不是「没改」）。
      else if (name === 'ip_blacklist') v = raw.split(/[,，\s]+/).filter(Boolean);
      // 模型映射（issue #30）："客户端名=真实名" 条目数组，同列表语义；空数组照发 = 清空。
      else if (name === 'models_aliases') v = raw.split(/[,，]+/).map(s => s.trim()).filter(Boolean);
      // 手动按模型 TTL：每行「模型=时长」→ 对象；空 = 显式清空（发 null，后端归一化为空）。
      else if (name === 'session_model_ttl') {
        const o = {};
        for (const line of raw.split(/\n+/)) {
          const t = line.trim();
          if (!t) continue;
          const i = t.indexOf('=');
          if (i > 0) o[t.slice(0, i).trim().toLowerCase()] = t.slice(i + 1).trim();
        }
        v = Object.keys(o).length ? o : null;
      }
      // 覆盖型字段空串照发（见 CLEARABLE_CFG）；其余空 = 不下发。
      else if (raw === '') v = CLEARABLE_CFG.has(name) ? '' : undefined;
      else if (name.endsWith('_hours')) v = raw.split(/[,，\s]+/).filter(Boolean).map(Number);
      else v = raw;
    }
    if (v !== undefined) put(out, path, v);
  }
  // 三选一单选组 → 两个既有键（与 CFG_MAP 互不覆盖：上面只回填了 thinking.enabled）。
  // 老测试桩没有 querySelector（只铺 elements），缺省按客户端优先回填。
  const modeEl = typeof f.querySelector === 'function' ? f.querySelector('input[name="thinking_mode"]:checked') : null;
  const mode = modeEl ? modeEl.value : 'client';
  put(out, ['thinking', 'client_priority'], mode === 'client');
  put(out, ['thinking', 'override_scope'], mode === 'all' ? 'all' : 'level');
  return out;
}
globalThis.collectConfig = collectConfig; /* wb-export */
/* Go 时长字段即时校验：空 = 沿用现值（collectConfig 跳过发送）；非空必须是
   ParseDuration 语法（30m / 2h / 600s / 1h30m，可组合可带小数）。与后端
   config.go normalize() 的 time.ParseDuration 同口径，脏值在前端就地标红，
   不再等到保存被拒。 */
/* 裸 "0" 是 time.ParseDuration 的合法写法（返回 0），出站节拍三个字段的默认值就是 "0"。 */
const DURATION_RE = /^(0|(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+)$/;
globalThis.DURATION_RE = DURATION_RE; /* wb-export */
const DURATION_FIELDS = ['soft_rate', 'soft_rate_max', 'breaker_cooldown', 'breaker_cooldown_max',
  'degrade_cooldown', 'degrade_cooldown_max', 'cost_explore_interval', 'balance_window', 'expiring_soon', 'ttl',
  'session_auto_apply_interval', 'session_sample_window',
  'session_eval_interval',
  'keepalive_refresh_window', 'min_dispatch_interval', 'min_dispatch_jitter', 'dispatch_max_wait'];
globalThis.DURATION_FIELDS = DURATION_FIELDS; /* wb-export */
const DURATION_TIP = '格式应为 Go 时长：30m / 2h / 600s / 1h30m';
globalThis.DURATION_TIP = DURATION_TIP; /* wb-export */
function durationBad(name) {
  const el = $('cfgForm').elements[name];
  if (!el) return false;
  const v = el.value.trim();
  return v !== '' && !DURATION_RE.test(v);
}
globalThis.durationBad = durationBad; /* wb-export */
function markDurationFields() {
  for (const name of DURATION_FIELDS) {
    const el = $('cfgForm').elements[name];
    if (!el) continue;
    const bad = durationBad(name);
    el.classList.toggle('invalid', bad);
    el.title = bad ? DURATION_TIP : '';
  }
}
globalThis.markDurationFields = markDurationFields; /* wb-export */
$('cfgForm').addEventListener('input', ev => {
  if (DURATION_FIELDS.includes(ev.target.name)) markDurationFields();
});
// 改「默认网关档位」时立刻重算降级提示：让操作员在保存前就看到「这一档有几个模型
// 支持、几个会降级」，而不是保存后去事件日志里猜实际生效的档位。
$('cfgForm').addEventListener('change', ev => {
  if (ev.target.name === 'thinking_default_effort') refreshEffortDowngradeNote();
});
$('btnEye').onclick = () => {
  const el = $('cfgKey');
  const show = el.type === 'password';
  el.type = show ? 'text' : 'password';
  $('btnEye').textContent = show ? '隐藏' : '显示';
};
$('btnCfgReload').onclick = loadConfig;
if ($('btnCacheStatsRefresh')) $('btnCacheStatsRefresh').onclick = loadCacheStats;
// cfgRealmFilter 配置页分域切换：all 显示全部；cn/global 仅显示该域专属字段
// （data-realm 标记）。共享配置（无 data-realm）始终显示。保存时仍回传整份配置，
// 故切换仅控制可见性、不丢字段。域名 base 等各域独立配置由此分开关，与账号池
// 已有的 accRealmTabs 同构。
/* wb-state */ globalThis.cfgRealmFilter = 'all';
function applyCfgRealmFilter() {
  // tab 按钮自己也带 data-realm（记录它代表哪个域），必须跳过：否则同一段逻辑在
  // 选「国际版」时会把「全部」「国内版」两个按钮一起隐藏，tab 栏看起来就塌了。
  document.querySelectorAll('#cfgForm [data-realm]').forEach(el => {
    if (el.closest('#cfgRealmTabs')) return;
    const r = el.getAttribute('data-realm');
    el.style.display = (cfgRealmFilter === 'all' || cfgRealmFilter === r) ? '' : 'none';
  });
  const tabs = $('cfgRealmTabs');
  if (tabs) tabs.querySelectorAll('button[data-realm]').forEach(b => b.classList.toggle('on', b.dataset.realm === cfgRealmFilter));
}
globalThis.applyCfgRealmFilter = applyCfgRealmFilter; /* wb-export */
if ($('cfgRealmTabs')) {
  $('cfgRealmTabs').addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-realm]');
    if (!btn) return;
    cfgRealmFilter = btn.dataset.realm;
    applyCfgRealmFilter();
  });
  applyCfgRealmFilter();
}
$('cfgForm').onsubmit = async ev => {
  ev.preventDefault();
  // 时长字段脏值拦截：标红 + toast 点名，不发保存请求（后端同样会拒，这里前置）。
  markDurationFields();
  const firstBad = DURATION_FIELDS.find(durationBad);
  if (firstBad) {
    const el = $('cfgForm').elements[firstBad];
    el.focus();
    toast('「' + (el.closest('.fld')?.querySelector('.lb')?.textContent || firstBad) + '」' + DURATION_TIP, 'err');
    return;
  }
  const btn = $('btnCfgSave');
  btn.disabled = true; btn.textContent = '保存中…';
  try {
    const r = await api('config', { method: 'POST', body: JSON.stringify(collectConfig()) });
    const fields = r.restart_required || [];
    const restartNote = fields.length ? '需重启生效：' + fields.join('、') : '';
    toast(fields.length ? '配置已保存，其中 ' + fields.length + ' 项需重启进程生效' : '配置已保存并立即生效', 'ok');
    // 密钥可能已改：本次会话沿用新值，避免下一次轮询被 401。
    // 由启动环境变量托管时不写入本地（避免把无效值当会话密钥）。
    const k = $('cfgKey').value.trim();
    if (k && !r.api_key_env_managed) localStorage.setItem(LS_KEY, k);
    await loadConfig();
    $('cfgNote').textContent = [restartNote, (r.environment_managed_fields || []).length ? '由启动环境管理：' + r.environment_managed_fields.join('、') : ''].filter(Boolean).join('；');
    loadOverview(true);
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '保存配置'; }
};