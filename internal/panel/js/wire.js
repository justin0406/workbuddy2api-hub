/* wire.js — 显式 ESM 装配层：注册 core 的视图加载钩子并启动轮询
 *
 * 显式 import 依赖图下模块求值顺序由依赖关系决定（不再等于 app.js 书写顺序），
 * 凡是「求值期就要调用其它模块」的入口集中在这里：wire.js 是 app.js 最后一个
 * import，求值到这里时全部模块体都已执行完，不存在 TDZ / 初始化顺序问题。
 */
import { registerViewHooks } from './core.js';
import { loadOverview } from './accounts.js';
import { loadModels } from './models.js';
import { loadLogs, logRows, resetLogWindow, setLogTab } from './logs.js';
import { loadConfig } from './config.js';
import { start } from './polling.js';
import { reattachQueueView, startLiveTasks } from './tasks.js';
import { loadUsage } from './usage.js';
import { loadPackages } from './packages.js';
import { loadBalance } from './balance.js';
import { loadProxies } from './proxies.js';
import { loadModelRules } from './modelrules.js';
import { loadModelLimits } from './modellimits.js';
import { loadQuotaScan } from './quotascan.js';
import { loadAgentConfig } from './agentconfig.js';

registerViewHooks({
  setLogTab,
  loadOverview,
  loadModels,
  loadModelRules,
  loadModelLimits,
  loadConfig,
  loadProxies,
  loadLogs,
  resetLogWindow,
  logRowsLen: () => logRows.length,
  loadUsage,
  loadPackages,
  loadBalance,
  loadQuotaScan,
  loadAgentConfig,
  reattachQueueView,
  startLiveTasks,
  start,
});
start();
