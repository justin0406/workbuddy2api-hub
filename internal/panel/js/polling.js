/* polling.js — 顶部动作与轮询：可见性暂停、刷新间隔
 *
 * 拆自 internal/panel/app.js。模块之间用显式 import/export 协作（依赖来自 `./模块.js`）；
 * 共享状态是各模块导出的 `export let`，入口 app.js 按顺序 import 各模块完成加载。
 */
import { $, api, logTab, refTimer, setRefTimer, toast, view } from './core.js';
import { loadOverview } from './accounts.js';
import { loadLogs } from './logs.js';
import { openAdd } from './login.js';
import { reattachQueueView } from './tasks.js';
import { eventsPollAt } from './events.js';
import { loadProxies } from './proxies.js';
import { loadModelLimits } from './modellimits.js';
/* ── 顶部动作 ─────────────────────────────────────────────────────── */
$('btnAdd').onclick = openAdd;
$('btnRefresh').onclick = async () => {
  if (view === 'proxies') { await loadProxies(); return; }
  const b = $('btnRefresh');
  b.disabled = true; b.title = '刷新中…';
  try {
    await api('balance_all', { method: 'POST' });
    await loadOverview(true);
    toast('余额已从上游刷新', 'ok');
  } catch (e) { toast('刷新失败：' + e.message, 'err'); await loadOverview(true); }
  finally { b.disabled = false; b.title = '刷新'; }
  if (view === 'logs') loadLogs();
};

/* ── 轮询 ─────────────────────────────────────────────────────────── */
// 页面隐藏时暂停轮询（perf）：浏览器把标签页切到后台时，本页仍然每 5 秒打一轮
// 接口 + 重建整张表——用户看不到，却照付网络、CPU 与内存代价。visibilitychange
// 事件在切后台/回前台时触发，这里据此停表与补一次刷新（回前台时数据是旧的，
// 立即补拉一次比空等一个周期更快）。
//
// 代价：无人看时面板数据不更新。这与「自动刷新」的本意不冲突——自动刷新是给
// 「盯着看」的人用的；真需要无人值守的数据，看服务端 /status 与排程日志。
export let pageHidden = document.visibilityState === 'hidden';
// pollIntervalMs 自动刷新间隔：缺省 5000ms。服务端 /panel/api/overview 会透出
// config 的 panel.poll_interval_sec（0 = 缺省，负数 = 关闭自动刷新）——首轮
// overview 回来后据此重建定时器。账号多或只把面板当监控用时，调大间隔能显著
// 降低浏览器与服务端负担。
export let pollIntervalMs = 5000;
export function setPollIntervalMs(v) { pollIntervalMs = v; }
export let pollAutoRefresh = true;
export function setPollAutoRefresh(v) { pollAutoRefresh = v; }
document.addEventListener('visibilitychange', () => {
  const nowHidden = document.visibilityState === 'hidden';
  if (nowHidden === pageHidden) return;
  pageHidden = nowHidden;
  if (pageHidden) {
    if (refTimer) { clearInterval(refTimer); setRefTimer(null); }
    return;
  }
  // 回前台：立刻补拉一次当前视图（不等下一个 tick）。
  refreshVisible();
  startPolling();
});

export function refreshVisible() {
  if (pageHidden) return;   // 后台不刷（见上）
  if (view === 'accounts') {
    loadOverview(true);
  }
  else if (view === 'logs') {
    loadOverview(true);
    // 事件页数据量最大而变更不快：自动刷新降频到 15s（切页签/手动刷新照旧立即加载）。
    if (logTab === 'events' && Date.now() - eventsPollAt < 15000) return;
    loadLogs();
  }
  else if (view === 'proxies') loadProxies(true);
  else if (view === 'taskscenter') { loadOverview(true); reattachQueueView(); }
  // 模型限流映射页的数字是实时额度，同样只在它可见时刷；quiet=true 保住上一屏。
  else if (view === 'modellimits') { loadOverview(true); loadModelLimits(true); }
}
// startPolling（重）建轮询定时器。间隔取 pollIntervalMs（服务端配置可调）；
// pollAutoRefresh=false（配置为负）时不开表——只在用户手动操作时更新。
export function startPolling() {
  if (refTimer) { clearInterval(refTimer); setRefTimer(null); }
  if (pageHidden || !pollAutoRefresh) return;
  setRefTimer(setInterval(refreshVisible, pollIntervalMs));
}
export function start() {
  loadOverview(true);
  startPolling();
}
