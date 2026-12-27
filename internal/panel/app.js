'use strict';
/* 面板前端入口（原生 ES modules，无构建链）。
 *
 * 原 8645 行的 app.js 已按视图拆到 js/ 下：core（状态/api/esc/路由等基座）、accounts、
 * models、logs、config、login、polling、tasks、usage、packages、qr、vouchers、charts、
 * events、proxies、modelrules、modellimits、bindings、quotascan、agentconfig。
 *
 * 模块之间用显式 import/export 协作；依赖图求值顺序由 ESM 决定，app.js 只负责
 * 引入全部模块（含最后的 wire.js：注册路由钩子并启动轮询，营造原单文件的初始化时序）。
 * 资源由 index.go 嵌入并注入内容指纹（import 的模块 URL 也会带 ?v=sha256 前 8 字节）。
 * CSP 维持 script-src 'self'：模块脚本同源加载，无需内联脚本或 unsafe-inline。
 */
import './js/core.js';
import './js/accounts.js';
import './js/models.js';
import './js/logs.js';
import './js/config.js';
import './js/login.js';
import './js/polling.js';
import './js/tasks.js';
import './js/usage.js';
import './js/packages.js';
import './js/qr.js';
import './js/school.js';
import './js/remarks.js';
import './js/balance.js';
import './js/charts.js';
import './js/events.js';
import './js/proxies.js';
import './js/modelrules.js';
import './js/modellimits.js';
import './js/bindings.js';
import './js/quotascan.js';
import './js/agentconfig.js';
import './js/wire.js';
