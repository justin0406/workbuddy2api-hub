/* tasks.js — 积分任务与任务中心：任务弹窗、实时任务、队列、成长任务
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 积分任务 ─────────────────────────────────────────────────────── */
/* wb-state */ globalThis.taskUID = null;
/* wb-state */ globalThis.taskCapabilities = { accept: false, claim: false, automate: false };
/* wb-state */ globalThis.taskJobTimer = null;
/* wb-state */ globalThis.taskJobPolling = null;
/* wb-state */ globalThis.taskJobID = null;
/* wb-state */ globalThis.taskJobGeneration = 0;
// taskAutoTimer 账号任务弹窗的静默刷新定时器（30s），关闭弹窗即停。
/* wb-state */ globalThis.taskAutoTimer = null;
/* wb-state */ globalThis.taskJobsLoading = false;

// 服务端状态与界面反馈共用的纯函数，避免把已提交/失败当成已完成。
/* 签到四态文案（checkin_state 由后端按回执判定，见 upstream.CheckinState）：
   checked = 本次真签到、上游发了积分；already = 今天早就签过、一个积分都没发；
   pending = 上游还在处理；failed = 上游拒签。
   关键：already 和 checked 的事实不同。以前只凭 checkin_done 一律显示「签到已完成」
   （绿色），重复点按钮看起来像能无限刷积分——同类项目 hub#875 在生产 1288 条签到
   记录里就踩了同一个坑（250 条幂等拒绝被报成「签到成功 (+100积分)」）。
   积分数字只取上游这次真实带回的 checkin_credit，取不到就不显示，绝不硬编码。 */
function checkinResultNote(r) {
  if (r.skipped) return { message: r.skip_reason || '该账号不适用签到', severity: '' };
  const balance = r.credits != null ? '，当前积分 ' + r.credits + (r.credits_total > 0 ? '/' + r.credits_total : '') : '';
  const state = r.checkin_state || (r.checkin_done ? 'checked' : 'failed');
  if (state === 'skipped') return { message: r.checkin_message || r.skip_reason || '该账号不适用签到', severity: '' };
  if (state === 'already') return { message: '今天已签到，无需重复，上游不会再发积分' + balance, severity: '' };
  if (state === 'pending') return { message: '签到未完成：上游还在处理，稍后重试' + balance, severity: 'warn' };
  if (state !== 'checked') return { message: '签到未完成：' + (r.checkin_message || '请稍后重试') + balance, severity: 'err' };
  const gain = typeof r.checkin_credit === 'number' ? '，+' + r.checkin_credit + ' 积分' : '';
  if (r.balance_error) return { message: '签到成功' + gain + '；余额刷新失败：' + r.balance_error, severity: 'err' };
  return { message: '签到成功' + gain + balance, severity: 'ok' };
}
globalThis.checkinResultNote = checkinResultNote; /* wb-export */
// 批量签到里一个号的归类：只有本次真签到才算 ok；今天已签过 / 不适用签到（国际区、企业版、API Key）
// 各自单独计数，处理中（pending）与失败都不算成功。
function checkinBatchResult(r) {
  const n = checkinResultNote(r);
  const state = r.skipped ? 'skipped' : (r.checkin_state || (r.checkin_done ? 'checked' : 'failed'));
  return { ok: state === 'checked', already: state === 'already', skipped: state === 'skipped', text: n.message };
}
globalThis.checkinBatchResult = checkinBatchResult; /* wb-export */

function taskOutcomeStatus(item) {
  if (item.claim_error) return 'claim_pending';
  return item.status || (item.claimed ? 'done' : item.skipped ? 'skipped' : 'awaiting_progress');
}
globalThis.taskOutcomeStatus = taskOutcomeStatus; /* wb-export */

function taskResultSummary(results) {
  const counts = { done: 0, skipped: 0, error: 0, awaiting_progress: 0, claim_pending: 0, accepted: 0 };
  for (const item of results || []) {
    const state = taskOutcomeStatus(item);
    if (Object.prototype.hasOwnProperty.call(counts, state)) counts[state]++;
    else counts.error++;
  }
  const parts = ['已完成 ' + counts.done + ' 项'];
  if (counts.accepted) parts.push('报名已提交 ' + counts.accepted + ' 批');
  if (counts.awaiting_progress) parts.push('等待计分 ' + counts.awaiting_progress + ' 项');
  if (counts.claim_pending) parts.push('领奖待重试 ' + counts.claim_pending + ' 项');
  if (counts.skipped) parts.push('跳过 ' + counts.skipped + ' 项');
  if (counts.error) parts.push('失败 ' + counts.error + ' 项');
  return { message: parts.join('，'), severity: counts.error || counts.claim_pending ? 'err' : counts.awaiting_progress || counts.skipped || !counts.done ? '' : 'ok' };
}
globalThis.taskResultSummary = taskResultSummary; /* wb-export */

function taskRowPresentation(t, caps) {
  const code = t.task_code || t.code || '';
  const cur = t.current ?? 0, tgt = t.target ?? 0;
  const progress = t.progress_known === false ? '未提供' : tgt ? cur + ' / ' + tgt : cur > 0 ? String(cur) : '—';
  const rewards = [];
  if (t.credit) rewards.push('+' + t.credit + ' 分');
  if (t.energy) rewards.push('+' + t.energy + ' 能');
  if (t.reward_buddy) rewards.push('Buddy');
  const reward = t.reward_known === false ? '未提供' : rewards.join(' ') || '—';
  const state = t.claimed ? '已领取' : t.claimable ? '可领取' : t.locked ? '未解锁'
    : t.accept_status === 'accepted' ? '进行中' : t.status === 'completed' || t.status === 'complete' ? '已完成'
    : t.status === 'available' ? '可在客户端完成' : '未接受';
  // first_buddy 特例（与后端一致）：进度满≠可领，按钮仍走"一键完成"动作链。
  const action = !code || t.claimed || t.locked ? '' : t.claimable && caps.claim && code !== 'first_buddy' ? 'claim'
    : caps.automate && AUTO_TASKS[code] ? 'auto' : t.accept_status !== 'accepted' && caps.accept ? 'accept' : '';
  return { code, progress, reward, state, action };
}
globalThis.taskRowPresentation = taskRowPresentation; /* wb-export */

// 可自动完成的任务（与后端 autoActions 表一致）：判据为行为事件、可经网关复现。
// 其余任务需在官方客户端内交互，面板只展示指引（行 title 提示）。
// 注意：任务 code 可能含点号，键一律加引号，否则会被解析成属性访问 + 数字字面量。
const AUTO_TASKS = {
  'chat_5': '上报 5 条对话活跃事件（自动补足差额）',
  'first_buddy': '上报解锁 → 同意协议 → 领取第一只 Buddy',
  'RichMeow_Chat': '桌面指纹事件链上报（已验证可点亮）',
  'Buddy_App': '上报「进入 Buddy 应用」事件链（已验证可点亮）',
  'Buddy_APP_Click': '上报「体验发现应用」事件链（buddyapp 五连，与 Buddy_App 同一组事件）',
  'automation_1': '上报「定时任务创建」事件（已验证可点亮）',
  'Library_read': '上报「读资料库介绍」事件（已验证可点亮）',
  'template_5': '上报「使用模板创建任务」事件组 ×5（三账号实测点亮）',
  'playbook_prompt': '上报「灵感案例做同款发送 Prompt」事件组（三账号实测点亮）',
  'expert_5': '真实专家召唤+使用链 ×5（专家市场+真实 chat，三账号实测点亮）',
  'Expert_team_use_3': '真实专家团召唤+使用链 ×3（三账号实测点亮）',
  'Hp_Appearance': '设置主题 API + 皮肤生效事件（两账号实测点亮）',
  'Expert_lighthouse': '真实轻量云专家召唤+使用链（真实对话 requestId，两账号实测点亮）',
  'WorkBuddy_Valorant': '真实「无畏契约拼豆专家」召唤+使用链（真实对话 requestId，截止 11-15）',
  'expert_use_maidehao': '「中国电商运营专家」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'expert_use_douyinyin': '「抖音策略师」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'expert_use_shangjia_xuanchuan': '「商家宣传页与海报设计师」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'expert_use_bowangwang': '「直播电商教练」召唤+使用链（专家页搜索口径，截止 11-20，+50 分）',
  'skill_1': '真实对话 + skill_info 技能加载事件（实测点亮）',
  'Sequential_Tasks_1': '小程序首对话（小程序口径）：accept → mini 对话上报 → 领奖（+100c+5e）',
  'Sequential_Tasks_2': '小程序选专家对话（小程序口径）：市场专家 id → accept → expert_actual_use 上报 → 领奖（+200c+5e）',
  'Sequential_Tasks_3': '小程序五次对话（小程序口径）：accept → mini 对话上报 ×5（自动补差额）→ 领奖（+300c+5e）',
  'Sequential_Tasks_4': '小程序定时任务（预留，每日零点解锁一环）：accept → 定时任务创建事件 → 领奖（判据待解锁验证）',
  'Sequential_Tasks_5': '小程序使用 GLM5.2（预留）：accept → 带模型字段的 mini 对话上报 → 领奖（判据待解锁验证）',
  'Sequential_Tasks_6': '小程序十次对话（预留）：accept → mini 对话上报 ×target（自动补差额）→ 领奖',
  'Sequential_Tasks_7': '体验灵感功能（预留，疑 PC 口径）：accept → 灵感事件组（PC+mp 双形态）→ 领奖（判据待解锁验证）'
};
globalThis.AUTO_TASKS = AUTO_TASKS; /* wb-export */

function openTasks(uid) {
  taskJobGeneration++;
  if (taskJobTimer) clearInterval(taskJobTimer);
  taskJobTimer = null;
  taskJobID = null;
  taskUID = uid;
  taskCapabilities = { accept: false, claim: false, automate: false };
  $('btnTaskAcceptAll').hidden = true;
  $('btnTaskAutoAll').hidden = true;
  $('taskNote').hidden = true;
  $('taskJobView').hidden = true;
  $('btnTaskAutoAll').disabled = false;
  $('btnTaskAutoAll').textContent = '后台完成可自动任务';
  {
    const a = ((overviewData && overviewData.accounts) || []).find(s => s.uid === uid);
    $('taskWho').textContent = remarkText(uid, (a && a.nickname) || uid.slice(0, 16));
  }
  $('taskVeil').classList.add('on');
  $('btnTaskReload').hidden = false;
  loadTasks();
  loadAccountTaskJob(uid);
  // 弹窗开着期间定时静默刷新：上游任务进度是分钟级聚合，30 秒一轮足够跟上，
  // 又不会让用户为了看到变化去点「重新加载」。
  if (taskAutoTimer) clearInterval(taskAutoTimer);
  // 标签页在后台不刷：弹窗忘了关时，国内版账号每轮是两次上游读（默认 + 小程序口径），国际版一次。
  // typeof 守卫：前端测试在没有 document 的沙箱里求值这一段。
  taskAutoTimer = setInterval(() => {
    if (taskUID === uid && !(typeof document !== 'undefined' && document.hidden)) loadTasks(true);
  }, 30000);
}
globalThis.openTasks = openTasks; /* wb-export */
function closeTasks() {
  taskJobGeneration++;
  if (taskAutoTimer) clearInterval(taskAutoTimer);
  taskAutoTimer = null;
  $('taskVeil').classList.remove('on'); taskUID = null; taskJobID = null;
  if (taskJobTimer) clearInterval(taskJobTimer);
  taskJobTimer = null;
}
globalThis.closeTasks = closeTasks; /* wb-export */
$('btnCloseTask').onclick = closeTasks;
$('btnTaskReload').onclick = () => { loadTasks(); if (taskUID) loadAccountTaskJob(taskUID); };

// 全部接受：把该账号未接受的任务一次性报名（幂等，跳过已接受/已领取）。
$('btnTaskAcceptAll').onclick = async () => {
  if (!taskUID) return;
  const btn = $('btnTaskAcceptAll');
  btn.disabled = true; btn.textContent = '接受中…';
  try {
    const r = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks/accept_all', { method: 'POST' });
    const n = r.accepted || 0;
    if (r.failed && r.failed.length) {
      toast(`已接受 ${n} 个，${r.failed.length} 个被上游拒绝（可重试）`, 'err');
    } else {
      toast(n ? `已接受 ${n} 个任务` : (r.message || '所有任务均已接受'), 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '全部接受'; loadTasks(); }
};

// 后台执行：请求仅启动任务，页面轮询进度；关闭弹窗不影响服务端执行。
$('btnTaskAutoAll').onclick = async () => {
  if (!taskUID || !taskCapabilities.automate) return;
  const uid = taskUID;
  const btn = $('btnTaskAutoAll');
  btn.disabled = true; btn.textContent = '启动中…';
  try {
    const r = await api('accounts/' + encodeURIComponent(uid) + '/tasks/auto_all', { method: 'POST' });
    toast(r.started ? '后台任务已启动，关闭页面后仍会继续执行' : '该账号已有后台任务，已恢复进度显示', 'ok');
    if (taskUID === uid) { taskJobGeneration++; renderAccountTaskJob(r.job); startAccountTaskJobPolling(uid); }
    if (view === 'taskscenter') loadTaskJobs();
  } catch (e) {
    toast(e.message, 'err');
    if (taskUID === uid) { btn.disabled = false; btn.textContent = '后台完成可自动任务'; }
  }
};

function taskJobPresentation(job) {
  const active = ['pending', 'running'].includes(job.status);
  const labels = { pending: '排队中', running: '执行中', finished: '已结束', interrupted: '已中断', error: '执行失败' };
  const trigger = { new_account: '新增账号', daily: '每日定时', manual: '手动启动', resume: '重启续跑' }[job.trigger] || job.trigger || '';
  const progress = '处理 ' + (job.completed || 0) + ' / ' + (job.total || 0) + ' 项';
  const summary = taskResultSummary(job.results || []);
  const current = active && job.current_task ? '正在处理：' + job.current_task : '';
  return { active, trigger, progress, label: labels[job.status] || job.status,
    message: [labels[job.status] || job.status, progress, current, job.error || job.message, summary.message].filter(Boolean).join(' · '),
    severity: job.status === 'error' || job.status === 'interrupted' ? 'err' : summary.severity };
}
globalThis.taskJobPresentation = taskJobPresentation; /* wb-export */

function taskJobRows(job) {
  return (job.results || []).map(item => qrowHTML({ code: item.task_code || '', title: item.title, desc: item.desc,
    status: taskOutcomeStatus(item), message: item.message || item.claim_error,
    prog: item.progress_after || item.progress_before || '' })).join('');
}
globalThis.taskJobRows = taskJobRows; /* wb-export */

function renderAccountTaskJob(job) {
  $('taskJobView').hidden = !job;
  if (!job) return;
  taskJobID = job.id;
  const info = taskJobPresentation(job);
  $('taskJobState').className = 'state ' + info.severity;
  $('taskJobState').textContent = info.message;
  $('taskJobResults').innerHTML = taskJobRows(job) || '<div class="hint">等待后台任务开始处理</div>';
  $('btnTaskAutoAll').disabled = info.active;
  $('btnTaskAutoAll').textContent = info.active ? '后台执行中…' : '后台完成可自动任务';
}
globalThis.renderAccountTaskJob = renderAccountTaskJob; /* wb-export */

async function loadAccountTaskJob(uid) {
  if (taskJobPolling === uid) return;
  taskJobPolling = uid;
  const generation = taskJobGeneration;
  try {
    const d = await api('accounts/' + encodeURIComponent(uid) + '/tasks/job');
    if (taskUID !== uid || taskJobGeneration !== generation) return;
    const previous = taskJobID;
    renderAccountTaskJob(d.job);
    if (d.job && taskJobPresentation(d.job).active) startAccountTaskJobPolling(uid);
    else {
      if (taskJobTimer) clearInterval(taskJobTimer);
      taskJobTimer = null;
      if (previous && d.job && previous === d.job.id) loadTasks();
    }
  } catch (e) {
    if (taskUID === uid && taskJobGeneration === generation) { $('taskJobView').hidden = false; $('taskJobState').className = 'state err'; $('taskJobState').textContent = '后台进度查询失败：' + e.message; }
  } finally {
    if (taskJobPolling === uid) taskJobPolling = null;
    if (taskUID && (taskUID !== uid || taskJobGeneration !== generation) && !taskJobTimer) loadAccountTaskJob(taskUID);
  }
}
globalThis.loadAccountTaskJob = loadAccountTaskJob; /* wb-export */

function startAccountTaskJobPolling(uid) {
  if (taskJobTimer) clearInterval(taskJobTimer);
  taskJobTimer = setInterval(() => { if (taskUID === uid) loadAccountTaskJob(uid); }, 3000);
}
globalThis.startAccountTaskJobPolling = startAccountTaskJobPolling; /* wb-export */

/* 任务中心：一张卡、一个列表，来源两处——常驻的「后台自动任务」(tasks/jobs) 与
   一次性的「待办扫描/队列」(tasks/scan_all、tasks/queue)。两者都是"某账号的任务
   进展"，行形态也一致（同走 qrowHTML），因此不各渲染一块，而是共用 renderQueue。
   taskCenterOwner 决定列表当前显示谁：queue=扫描结果或本页启动的队列（实时优先），
   jobs=后台自动任务（默认；点「刷新进度」也回到它）。 */
/* wb-state */ globalThis.taskCenterOwner = 'jobs';
async function loadTaskJobs() {
  // go() 顶层调用也会进入此函数，首次 await 前不读取后声明的状态。
  await Promise.resolve();
  if (taskJobsLoading) return;
  taskJobsLoading = true;
  try {
    // summary=1：每个作业只带最近 3 条结果，避免 5s 轮询反复下发全部历史 results。
    const d = await api('tasks/jobs?summary=1');
    const jobs = d.jobs || [];
    $('taskJobsNote').hidden = !!jobs.length && d.auto_enabled !== false;
    $('taskJobsNote').textContent = d.auto_enabled === false ? '自动成长任务已关闭，可在账号任务中手动启动后台执行。' : '新增国区账号后自动执行，每日按成长任务排程继续推进；可在账号任务中手动启动。';
    if (taskCenterOwner !== 'jobs') return; // 队列/扫描结果正占着列表
    const groups = groupsFromJobs(jobs);
    renderQueue(groups, null, jobs.length ? '后台任务还没有结果' : '还没有后台任务记录',
      jobs.length ? '任务刚开始执行，结果出来后会显示在这里。' : '新增国区账号后自动执行；也可以在上面扫描待办并执行。');
  } catch (e) {
    if (taskCenterOwner === 'jobs') renderQueue([], null, '后台任务查询失败', e.message);
  } finally { taskJobsLoading = false; }
}
globalThis.loadTaskJobs = loadTaskJobs; /* wb-export */
// 后台任务 → 与扫描/队列同形的分组（共用 qrowHTML 渲染）
function groupsFromJobs(jobs) {
  return jobs.map(job => {
    const info = taskJobPresentation(job);
    return {
      uid: job.uid, nick: job.nickname,
      cnt: info.trigger + ' · ' + info.label + (info.progress ? ' · ' + info.progress : ''),
      tip: info.message, // 明细挂 title（原「后台自动任务」卡的状态行）
      rows: (job.results || []).map(item => ({
        kind: 'job', code: item.task_code || '', title: item.title, desc: item.desc,
        status: taskOutcomeStatus(item), message: item.message || item.claim_error,
        prog: item.progress_after || item.progress_before || '',
      })),
    };
  }).filter(g => g.rows.length);
}
globalThis.groupsFromJobs = groupsFromJobs; /* wb-export */
$('btnTaskJobsReload').onclick = () => { taskCenterOwner = 'jobs'; loadTaskJobs(); };

/* ── 实时任务 ─────────────────────────────────────────────────────────
   数据源：GET /panel/api/tasks/live（后端按 TTL 缓存，一行一个账号；只有还有事可做的号才带任务表）。
   为什么要这块：既有的「后台任务」只在作业跑过之后才有内容，「扫描待办」要手动点，
   两者都得有人先动一下，看板永远滞后。这里进页面就自动拉、按间隔自动刷。

   轮询只在「本页可见 + 浏览器在前台」时跑：切走就停，避免后台标签页把上游当靶子练。
   启动只由 go() 在进入本页时调一次（reattachQueueView 会被 5s 全局轮询反复调用）。 */
// 一轮 = 每个启用账号一次上游 GET：默认 2 分钟，可选档位都不低于后端缓存 TTL（1 分钟），
// 再密只是读缓存。
const LIVE_EVERY_CHOICES = [0, 60, 120, 300];
globalThis.LIVE_EVERY_CHOICES = LIVE_EVERY_CHOICES; /* wb-export */
/* wb-state */ globalThis.liveTimer = null;
/* wb-state */ globalThis.liveEvery = 120;
/* wb-state */ globalThis.liveLoading = false;
/* wb-state */ globalThis.liveRetry = null;
/* wb-state */ globalThis.liveLastKey = '';
function liveTaskRow(t) {
  // 返回行对象，由 renderLiveTasks 统一交给 qrowHTML 渲染一次（返回 HTML 会被渲染两次）。
  // 上游 Task：claimed / claimable 是本地推算，status 是上游原文
  const st = t.claimed ? 'done' : t.claimable ? 'claim_pending' : (t.locked ? 'skipped' : 'scan');
  const prog = (t.progress_known && t.target > 0) ? (t.current + '/' + t.target) : '';
  const gain = (t.credit ? '+' + t.credit + 'c' : '') + (t.energy ? ' +' + t.energy + 'e' : '');
  return {
    code: t.task_code,
    title: t.title,
    desc: t.task_desc || t.description,
    status: st,
    prog: prog,
    message: [t.task_desc || t.description, gain.trim()].filter(Boolean).join(' · '),
  };
}
globalThis.liveTaskRow = liveTaskRow; /* wb-export */
function renderLiveTasks(d) {
  const list = $('liveList'), empty = $('liveEmpty'), note = $('liveNote');
  const accts = (d && d.accounts) || [];
  // 数据没变就不重画：账号多时一轮是几百个分组，每个间隔重建一遍 DOM 纯属浪费，
  // 还会冲掉用户正在选中的文字。age_sec / cached 每次都变，不进比较。
  const key = JSON.stringify(accts);
  note.hidden = true; // 上一轮失败的提示在恢复后要收起，包括「数据没变」的早退分支
  if (key === liveLastKey && list.innerHTML) {
    $('liveSummary').textContent = liveSummary(accts, d);
    return;
  }
  liveLastKey = key;
  const groups = accts.filter(a => (a.tasks || []).length || a.error).map(a => ({
    uid: a.uid,
    nick: a.nickname || String(a.uid).slice(0, 8),
    cnt: a.error ? '查询失败' : ((a.pending || 0) + ' 待办 · ' + (a.claimable || 0) + ' 可领 · ' + (a.claimed || 0) + ' 已领'),
    tip: a.error || '',
    rows: a.error
      ? [{ code: '(账号)', title: remarkText(a.uid, a.nickname || String(a.uid).slice(0, 8)), status: 'error', message: a.error }]
      : (a.tasks || []).map(liveTaskRow),
  }));
  if (!groups.length) {
    list.innerHTML = ''; empty.style.display = '';
    // 有账号却没有分组 = 全部领完了（只有待办 / 可领 / 失败的号才带任务表或错误）
    empty.querySelector('.t').textContent = accts.length ? '任务都领完了' : (d && d.refreshing) ? '首轮查询中' : '还没有数据';
    empty.querySelector('.d').textContent = accts.length ? '没有待办、可领或查询失败的账号。' : (d && d.refreshing) ? '账号多时首轮要一会儿，查完会自动显示。' : '点「立即刷新」拉一次。';
    $('liveSummary').textContent = liveSummary(accts, d);
    return;
  }
  empty.style.display = 'none';
  list.innerHTML = groups.map(g =>
    '<div class="qgroup" title="' + esc(g.tip) + '"><header><span class="nm">' + remarkName(g.uid, esc(g.nick || String(g.uid).slice(0, 8))) + '</span>' +
    '<span class="cnt">' + esc(g.cnt) + '</span><span class="grow"></span>' +
    '<button class="xs" data-live-uid="' + esc(g.uid) + '">打开任务</button></header>' +
    g.rows.map(qrowHTML).join('') + '</div>').join('');
  $('liveSummary').textContent = liveSummary(accts, d);
}
globalThis.renderLiveTasks = renderLiveTasks; /* wb-export */
function liveSummary(accts, d) {
  if (!accts.length) return '';
  let pending = 0, claimable = 0;
  accts.forEach(a => { pending += a.pending || 0; claimable += a.claimable || 0; });
  return accts.length + ' 个账号 · ' + pending + ' 待办 · ' + claimable + ' 可领 · ' +
    ((d && d.age_sec) ? d.age_sec + ' 秒前' : '刚更新') + (d && d.refreshing ? ' · 更新中' : '');
}
globalThis.liveSummary = liveSummary; /* wb-export */
async function loadLiveTasks(fresh) {
  if (liveLoading) return;
  liveLoading = true;
  const btn = $('btnLiveReload');
  if (btn) btn.disabled = true;
  if (liveRetry) { clearTimeout(liveRetry); liveRetry = null; }
  try {
    const d = await api('tasks/live' + (fresh ? '?fresh=1' : ''));
    renderLiveTasks(d);
    // 后台那一轮还没跑完（返回的是上一份快照，可能是空的）：几秒后再取一次，不等下一个
    // 轮询间隔，否则卡片总比数据慢一个间隔。这只是读服务端缓存，不产生上游请求；一轮结束
    // refreshing 变 false 就停。
    if (d && d.refreshing) {
      liveRetry = setTimeout(() => { liveRetry = null; if (liveVisible()) loadLiveTasks(false); }, 8000);
    }
  } catch (e) {
    const note = $('liveNote');
    note.hidden = false;
    note.className = 'state err';
    note.textContent = '实时任务查询失败：' + e.message;
  } finally {
    liveLoading = false;
    if (btn) btn.disabled = false;
  }
}
globalThis.loadLiveTasks = loadLiveTasks; /* wb-export */
// liveVisible 本页在前台才轮询：切走视图、切到别的标签页都算不可见。
function liveVisible() { return view === 'taskscenter' && !(typeof document !== 'undefined' && document.hidden); }
globalThis.liveVisible = liveVisible; /* wb-export */
function liveTasksTick() {
  if (!liveVisible()) return;
  loadLiveTasks(false);
}
globalThis.liveTasksTick = liveTasksTick; /* wb-export */
/* wb-state */ globalThis.liveVisBound = false;
function startLiveTasks() {
  // 可见性监听只绑一次，且放在这里而不是模块顶层：前端测试会把这一段单独切到
  // 没有 document 的沙箱里求值，顶层绑定会直接 ReferenceError。
  if (!liveVisBound && typeof document !== 'undefined' && document.addEventListener) {
    document.addEventListener('visibilitychange', () => {
      if (!document.hidden && view === 'taskscenter') loadLiveTasks(false);
    });
    liveVisBound = true;
  }
  loadLiveTasks(false);
  if (liveTimer) clearInterval(liveTimer);
  liveTimer = null;
  if (liveEvery > 0) liveTimer = setInterval(liveTasksTick, liveEvery * 1000);
}
globalThis.startLiveTasks = startLiveTasks; /* wb-export */
if ($('liveEvery')) {
  $('liveEvery').value = String(liveEvery);
  $('liveEvery').onchange = ev => {
    liveEvery = Number(ev.target.value) || 0;
    try { localStorage.setItem('wb2api.liveEvery', String(liveEvery)); } catch (e) { /* 隐私模式 */ }
    if (liveTimer) clearInterval(liveTimer);
    liveTimer = liveEvery > 0 ? setInterval(liveTasksTick, liveEvery * 1000) : null;
  };
  // typeof 守卫同上：前端测试会把这一段单独切出来在无 localStorage 的沙箱里求值。
  const savedRaw = typeof localStorage !== 'undefined' ? localStorage.getItem('wb2api.liveEvery') : null;
  if (savedRaw !== null && savedRaw !== '') {
    const saved = Number(savedRaw);
    if (LIVE_EVERY_CHOICES.includes(saved)) { liveEvery = saved; $('liveEvery').value = String(saved); }
  }
}
if ($('btnLiveReload')) $('btnLiveReload').onclick = () => loadLiveTasks(true);
if ($('liveList')) {
  $('liveList').addEventListener('click', ev => {
    const b = ev.target.closest('button[data-live-uid]');
    if (b) openTasks(b.dataset.liveUid);
  });
}

async function loadTasks(silent) {
  if (!taskUID) return;
  const uid = taskUID;
  const st = $('taskState'), tb = $('taskTable');
  // silent = 定时静默刷新：不闪「查询中」、失败也不清空表格——轮询抖动不该把
  // 用户正在看的列表打空。
  if (!silent) {
    st.hidden = false;
    st.className = 'state';
    st.innerHTML = '<span class="dots">查询中</span>';
    tb.hidden = true;
  }
  try {
    const d = await api('accounts/' + encodeURIComponent(uid) + '/tasks');
    if (taskUID !== uid) return;
    taskCapabilities = d.capabilities || { accept: d.realm !== 'global', claim: d.realm !== 'global', automate: d.realm !== 'global' };
    $('btnTaskAcceptAll').hidden = !taskCapabilities.accept;
    $('btnTaskAutoAll').hidden = !taskCapabilities.automate;
    $('taskNote').textContent = d.message || (d.realm === 'global' ? '国际区任务当前仅支持查询，请在官方客户端完成。' : '');
    $('taskNote').hidden = !$('taskNote').textContent;
    const list = d.tasks || [];
    if (!list.length) {
      st.className = 'state';
      st.textContent = '该账号暂无任务';
      return;
    }
    // 有进度或可领取的排前面，已领取沉底——一眼看到"现在该做什么"。
    list.sort((a, b) => (a.claimed - b.claimed) || (b.claimable - a.claimable) || String(a.task_code).localeCompare(String(b.task_code)));
    $('taskBody').innerHTML = list.map(t => {
      // 进度/奖励/状态/动作统一走 taskRowPresentation（与后端任务结果口径一致）
      const row = taskRowPresentation(t, taskCapabilities);
      const badge = '<span class="tag ' + (t.claimed ? 'ok' : t.claimable ? 'warn' : 'mute') + '">' + esc(row.state) + '</span>';
      const acted = row.action ? '<button class="xs' + (row.action === 'accept' ? '' : ' primary') + '" data-t="' + row.action + '" data-c="' + esc(row.code) + '"' + (row.action === 'auto' && AUTO_TASKS[row.code] ? ' title="' + esc(AUTO_TASKS[row.code]) + '"' : '') + '>' + ({ claim: '领取', auto: '一键完成', accept: '接受' }[row.action]) + '</button>' : '';
      // 操作指引（description/task_desc）挂 title 提示：如何完成交给用户看
      const tip = [t.title, t.task_desc || t.description, t.jump_url ? '跳转：' + t.jump_url : ''].filter(Boolean).join('\n');
      return '<tr title="' + esc(tip) + '"><td class="mark" aria-hidden="true"><i></i></td>' +
        '<td class="who"><div class="nm">' + esc(t.title || row.code) + '</div><div class="id">' + esc(row.code) + (t.tag ? ' · ' + esc(t.tag) : '') + '</div></td>' +
        '<td class="num">' + esc(row.progress) + '</td>' +
        '<td class="num">' + esc(row.reward) + '</td>' +
        '<td>' + badge + '</td>' +
        '<td class="acts">' + acted + '</td></tr>';
    }).join('');
    st.hidden = true;
    tb.hidden = false;
  } catch (e) {
    if (taskUID !== uid) return;
    if (silent) return; // 静默刷新失败：保留上一份列表，别把界面打空
    taskCapabilities = { accept: false, claim: false, automate: false };
    $('btnTaskAcceptAll').hidden = true;
    $('btnTaskAutoAll').hidden = true;
    st.className = 'state err';
    st.textContent = e.message;
  }
}
globalThis.loadTasks = loadTasks; /* wb-export */

$('taskBody').addEventListener('click', async ev => {
  const b = ev.target.closest('button[data-t]');
  if (!b || !taskUID) return;
  const kind = b.dataset.t, code = b.dataset.c;
  if (!code || !(kind === 'auto' ? taskCapabilities.automate : taskCapabilities[kind])) return;
  b.disabled = true;
  try {
    if (kind === 'auto') {
      // 一键完成：后端执行动作 → 回读进度 → 汇报（耗时可到分钟级，含真实对话）
      b.textContent = '执行中…';
      const r = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks/auto', {
        method: 'POST', body: JSON.stringify({ task_code: code })
      });
      const status = taskOutcomeStatus(r);
      const severity = status === 'done' ? 'ok' : status === 'error' || status === 'claim_pending' ? 'err' : '';
      toast(r.message || taskResultSummary([r]).message, severity);
      loadOverview(true);
    } else {
      const path = 'accounts/' + encodeURIComponent(taskUID) + '/tasks/' + (kind === 'claim' ? 'claim' : 'accept');
      const body = kind === 'claim' ? { task_code: code } : { task_codes: [code] };
      await api(path, { method: 'POST', body: JSON.stringify(body) });
      toast(kind === 'claim' ? '已领取奖励' : '已接受任务', 'ok');
      if (kind === 'claim') loadOverview(true);
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { loadTasks(); }
});

/* 成长任务队列。lastQueueSeq 记录本页启动过的队列代次：执行结束后的残留 items
   （running=false 但 seq 停在旧值）不再回写视图——否则扫描结果 3 秒后被上一轮
   队列状态覆盖。 */
/* wb-state */ globalThis.queueTimer = null;
/* wb-state */ globalThis.lastQueueSeq = 0;
const GROWTH_TITLES = {};
globalThis.GROWTH_TITLES = GROWTH_TITLES; /* wb-export */ // code → 展示名（扫描时从任务列表带出）
// loadSchoolVouchers 定义在后面的 vouchers.js（原单文件靠函数提升可用）；
// 模块按源码顺序求值，这里延迟到点击时再取全局函数。
$('btnSchoolVouchers').onclick = (...a) => loadSchoolVouchers(...a);
$('btnVcClose').onclick = () => $('vcVeil').classList.remove('on');
$('btnVcRefresh').onclick = (...a) => loadSchoolVouchers(...a);

$('btnScanAll').onclick = async () => {
  const b = $('btnScanAll');
  // 停掉队列轮询：显式扫描 = 切到待办视图。否则在途队列的下一 tick 会把扫描
  // 结果冲掉重渲染回队列视图（服务端执行不受影响，只是不再实时回写本视图）。
  if (queueTimer) { clearInterval(queueTimer); queueTimer = null; }
  taskCenterOwner = 'queue';
  b.disabled = true; b.textContent = '扫描中…';
  try {
    const d = await api('tasks/scan_all', { method: 'POST' });
    renderQueue(groupItems(d), null, '未发现可自动执行的待办', '当前扫描范围没有可自动执行的任务；跳过和扫描失败的账号会单独列出。');
  } catch (e) { toast(e.message, 'err'); }
  finally { b.disabled = false; b.textContent = '扫描待办'; }
};
$('btnRunQueue').onclick = async () => {
  const conc = Number($('qcConc').value) || 1;
  if (!confirm('扫描全部账号待办并排队执行（账号并发 ' + conc + '，账号内串行）。\n含真实对话的任务耗时较长，确认继续？')) return;
  const b = $('btnRunQueue');
  taskCenterOwner = 'queue';
  b.disabled = true; b.textContent = '启动中…';
  try {
    const r = await api('tasks/run_queue', { method: 'POST', body: JSON.stringify({ concurrency: conc }) });
    if (!r.started) {
      if (r.scan_accounts) renderQueue(groupItems({ accounts: r.scan_accounts }), null, '未启动任务队列', r.message || '没有可自动执行的待办');
      toast(r.message || '没有可自动执行的待办', r.scan_error_count ? 'err' : '');
      return;
    }
    lastQueueSeq = r.seq || 0;
    toast('队列已启动：' + r.total + ' 项（并发 ' + conc + '）', 'ok');
    startQueuePolling();
  } catch (e) { toast(e.message, 'err'); }
  finally { b.disabled = false; b.textContent = '执行全部待办'; }
};
// 扫描结果 → 分组条目（无执行状态）
function groupItems(d) {
  const groups = [];
  for (const a of (d.accounts || [])) {
    const rows = [];
    for (const t of (a.growth || [])) {
      GROWTH_TITLES[t.task_code] = t.title || t.task_code;
      rows.push({ kind: 'growth', code: t.task_code, prog: t.target ? t.current + '/' + t.target : '—', status: 'scan' });
    }
    if (a.growth_error) rows.push({ kind: 'account', code: '', title: '扫描失败', status: 'error', message: a.growth_error });
    if (a.skipped) rows.push({ kind: 'account', code: '', title: '已跳过', status: 'skipped', message: a.skip_reason || '该账号不适用当前自动任务' });
    if (rows.length) groups.push({ uid: a.uid, nick: a.nickname, rows });
  }
  return groups;
}
globalThis.groupItems = groupItems; /* wb-export */
const ST_WORDS = { done: '完成', running: '执行中', error: '失败', skipped: '跳过', pending: '排队', scan: '待执行', awaiting_progress: '等待计分', claim_pending: '领奖待重试', accepted: '已接受' };
globalThis.ST_WORDS = ST_WORDS; /* wb-export */
function taskProgressLabel(value) {
  const progress = String(value ?? '').trim();
  return /^\d+(?:\s*\/\s*\d+)?$/.test(progress) ? progress : '—';
}
globalThis.taskProgressLabel = taskProgressLabel; /* wb-export */
// 展示名：上游短中文名 > 扫描缓存 > 本仓中文说明 > 代号兜底。
// 后台任务结果行只带 task_code/desc（实测 24 个码全无 title），不接 desc 就会
// 一路退回代号，与左边那列代号同名。
function qrowHTML(it) {
  const title = it.title || GROWTH_TITLES[it.code] || it.desc || it.code;
  const dotCls = it.status === 'scan' ? 'wait' : it.status === 'running' ? 'run' : it.status === 'error' ? 'err' : it.status === 'skipped' ? 'skip' : it.status === 'done' ? 'done' : 'wait';
  const stWord = it.status === 'scan' ? '待执行' : (ST_WORDS[it.status] || it.status);
  const progress = taskProgressLabel(it.prog);
  return '<div class="qrow" title="' + esc(it.message || '') + '">' +
    '<span class="code">' + esc(it.code) + '</span>' +
    '<span class="name"><span class="t">' + esc(title) + '</span></span>' +
    '<span class="prog" title="' + esc(progress) + '">' + esc(progress) + '</span>' +
    '<span class="st"><span class="qdot ' + dotCls + '"></span>' + stWord + '</span>' +
    '<span class="msg">' + esc(it.message || '') + '</span>' +
    '</div>';
}
globalThis.qrowHTML = qrowHTML; /* wb-export */
/* 任务中心筛选：默认收起「已完成」与「该账号没有此任务」两类噪音行。
   开关只影响渲染，不重新打上游；状态存本机，下次打开沿用。 */
const LS_TC_HIDE_DONE = 'wb2api.tc.hideDone', LS_TC_HIDE_NA = 'wb2api.tc.hideNa';
globalThis.LS_TC_HIDE_DONE = LS_TC_HIDE_DONE; /* wb-export */
globalThis.LS_TC_HIDE_NA = LS_TC_HIDE_NA; /* wb-export */
/* wb-state */ globalThis.tcHideDone = localStorage.getItem(LS_TC_HIDE_DONE) !== '0';
/* wb-state */ globalThis.tcHideNa = localStorage.getItem(LS_TC_HIDE_NA) !== '0';
/* wb-state */ globalThis.tcLastRender = null; // 最近一次 renderQueue 的原始入参，供切换开关时原地重绘
const TC_NA_MESSAGE = '该账号没有此任务';
globalThis.TC_NA_MESSAGE = TC_NA_MESSAGE; /* wb-export */
function tcRowHidden(row) {
  if (tcHideDone && row.status === 'done') return true;
  if (tcHideNa && String(row.message || '').trim() === TC_NA_MESSAGE) return true;
  return false;
}
globalThis.tcRowHidden = tcRowHidden; /* wb-export */
function renderQueue(groups, progress, emptyTitle, emptyDesc) {
  tcLastRender = { groups, progress, emptyTitle, emptyDesc };
  const rawRows = groups.reduce((n, g) => n + g.rows.length, 0);
  groups = groups
    .map(g => Object.assign({}, g, { rows: g.rows.filter(row => !tcRowHidden(row)) }))
    .filter(g => g.rows.length);
  const hiddenRows = rawRows - groups.reduce((n, g) => n + g.rows.length, 0);
  const empty = $('tcEmpty'), list = $('qcList');
  if (!groups.length) {
    empty.style.display = '';
    if (rawRows) {
      empty.querySelector('.t').textContent = '当前筛选下没有任务';
      empty.querySelector('.d').textContent = '已隐藏 ' + rawRows + ' 行（已完成 / 该账号没有此任务），取消上方勾选即可查看。';
    } else {
      if (emptyTitle) empty.querySelector('.t').textContent = emptyTitle;
      if (emptyDesc) empty.querySelector('.d').textContent = emptyDesc;
    }
    list.innerHTML = '';
    $('qProg').hidden = true; $('tcSummary').textContent = '';
    return;
  }
  empty.style.display = 'none';
  let total = 0;
  list.innerHTML = groups.map(g => {
    total += g.rows.length;
    const tasks = g.rows.filter(row => row.kind !== 'account' && row.kind !== 'job').length;
    // cnt 给后台任务用（"每日定时 · 执行中"）；扫描/队列按任务项数自己算
    const cnt = g.cnt ? g.cnt : (tasks ? tasks + ' 项任务' : '账号状态');
    return '<div class="qgroup" title="' + esc(g.tip || '') + '"><header><span class="nm">' + remarkName(g.uid, esc(g.nick || g.uid.slice(0, 12))) + '</span><span class="cnt">' + esc(cnt) + '</span><span class="grow"></span>' +
      '<button class="xs" data-task-uid="' + esc(g.uid) + '">查看任务</button></header>' +
      g.rows.map(qrowHTML).join('') + '</div>';
  }).join('');
  const taskCount = groups.reduce((sum, group) => sum + group.rows.filter(row => row.kind !== 'account').length, 0);
  $('tcSummary').textContent = taskCount + ' 项任务' + (total > taskCount ? ' · ' + (total - taskCount) + ' 条账号状态' : '') +
    (hiddenRows ? ' · 已隐藏 ' + hiddenRows : '');
  updateProgress(progress);
}
globalThis.renderQueue = renderQueue; /* wb-export */
function syncTcFilter(kind) {
  if (kind === 'done') localStorage.setItem(LS_TC_HIDE_DONE, tcHideDone ? '1' : '0');
  if (kind === 'na') localStorage.setItem(LS_TC_HIDE_NA, tcHideNa ? '1' : '0');
  if (tcLastRender) renderQueue(tcLastRender.groups, tcLastRender.progress, tcLastRender.emptyTitle, tcLastRender.emptyDesc);
}
globalThis.syncTcFilter = syncTcFilter; /* wb-export */
$('tcHideDone').checked = tcHideDone;
$('tcHideNa').checked = tcHideNa;
$('tcHideDone').onchange = ev => { tcHideDone = ev.target.checked; syncTcFilter('done'); };
$('tcHideNa').onchange = ev => { tcHideNa = ev.target.checked; syncTcFilter('na'); };
$('qcList').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-task-uid]');
  if (b) openTasks(b.dataset.taskUid);
});
function updateProgress(q) {
  if (!q || !q.items) { $('qProg').hidden = true; return; }
  const total = q.items.length;
  const done = q.items.filter(it => ['done', 'error', 'skipped', 'awaiting_progress', 'claim_pending'].includes(it.status)).length;
  $('qProg').hidden = false;
  $('qBarFill').style.width = (total ? Math.round(done / total * 100) : 0) + '%';
  $('qProgText').textContent = (q.running ? '执行中 ' : '已结束 ') + done + ' / ' + total;
}
globalThis.updateProgress = updateProgress; /* wb-export */
// 队列状态 → 分组（执行时轮询）
function groupsFromQueue(items) {
  const by = new Map();
  for (const it of items) {
    if (!by.has(it.uid)) by.set(it.uid, { uid: it.uid, nick: it.nickname, rows: [] });
    by.get(it.uid).rows.push({
      kind: it.kind, code: it.code, title: it.title || '',
      prog: '',
      status: it.status, message: it.message,
    });
  }
  return Array.from(by.values());
}
globalThis.groupsFromQueue = groupsFromQueue; /* wb-export */
function startQueuePolling() {
  if (queueTimer) clearInterval(queueTimer);
  queueTimer = setInterval(async () => {
    let q;
    try { q = await api('tasks/queue'); } catch (e) { return; }
    if (!q.started) return;
    // 只渲染本页启动过的那轮队列（刷新页面后不再接管旧队列）。
    if (lastQueueSeq && q.seq !== lastQueueSeq) return;
    if (q.running) {
      renderQueue(groupsFromQueue(q.items || []), q);
      return;
    }
    // 结束：终态只渲染这一次，随即停表。此后残留的 items（running=false）不再
    // 回写视图——曾把用户刚点开的「扫描待办」结果在下一个 tick 冲掉。
    renderQueue(groupsFromQueue(q.items || []), q);
    clearInterval(queueTimer); queueTimer = null;
    const summary = taskResultSummary(q.items || []);
    toast('任务队列已结束：' + summary.message, summary.severity);
  }, 3000);
}
globalThis.startQueuePolling = startQueuePolling; /* wb-export */
// reattachQueueView 切回任务中心视图时恢复队列进度：仅当本页启动的队列仍在
// 执行才重新开轮询（残留态/别页队列不接管——视图不被旧结果冲掉）。
function reattachQueueView() {
  // 扫描/队列结果占着列表时不抢视图（同 loadTaskJobs 里的归属闸门）。本函数也被
  // 5s 定时刷新调用，无条件改 owner + 渲染后台任务，会把用户刚查出来的扫描结果
  // 冲成空白（表现为「查完就自己消失」）。切回「后台任务」仍是显式动作：刷新进度
  // 按钮、或本页队列确实在跑时由下面的尾部接管。
  if (taskCenterOwner !== 'queue') {
    taskCenterOwner = 'jobs';
    loadTaskJobs();
  }
  // 全程异步：go() 在顶层（app.js ~143 行）被调用时，本文件下方 let/const
  //（queueTimer/lastQueueSeq 等）尚未初始化——同步读取即 TDZ ReferenceError
  // 使整个脚本中断。await 之后才碰它们（旧 pollQueueOnce 正是靠开头的 await
  // 侥幸安全）。queueTimer 的"已在跑"判定也挪到 await 后，语义不变。
  (async () => {
    try {
      const q = await api('tasks/queue');
      if (queueTimer) return; // 轮询已在跑（跨视图不中断）
      if (q.started && q.running && (!lastQueueSeq || q.seq === lastQueueSeq)) { taskCenterOwner = 'queue'; startQueuePolling(); }
    } catch (e) { /* 静默 */ }
  })();
}
globalThis.reattachQueueView = reattachQueueView; /* wb-export */