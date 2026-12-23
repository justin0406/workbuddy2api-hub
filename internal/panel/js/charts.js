/* charts.js — 图表与数值格式化：折线工具、域标签、数值格式
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 图表与域标签工具（迁移遗漏，20261021 补齐）── */
const CHART_FALLBACK_W = 760;
globalThis.CHART_FALLBACK_W = CHART_FALLBACK_W; /* wb-export */

/* measureWidth 量容器内容宽（去掉 padding）。
   为什么用 clientWidth-padding 而不用 getBoundingClientRect：
   后者包含 border、且受 CSS transform 影响，算出来的坐标系
   会与 CSS 布局尺寸不一致（一个被 transform 缩放的容器会让图表
   再次被非等比拉伸）。 */
function measureWidth(el) {
  if (!el) return CHART_FALLBACK_W;
  const cs = getComputedStyle(el);
  const pl = parseFloat(cs.paddingLeft) || 0;
  const pr = parseFloat(cs.paddingRight) || 0;
  const w = el.clientWidth - pl - pr;
  return w > 40 ? Math.round(w) : CHART_FALLBACK_W;
}
globalThis.measureWidth = measureWidth; /* wb-export */

/* ── 折线共用的三个渲染规则（两处折线图必须一致，故抽成共享函数） ──────
   为什么抽出来：余额趋势图与账号×模型图是**同类图形**（都是"真实时间 x
   轴 + 值 y 轴的多序列折线"）。同一类图形若各写一套线宽/平滑/点标记，
   两处必然逐渐漂移，用户看到的是"同一个面板里两种线风格" —— 这正是
   本次要修的问题本身。故把三者收敛为共享实现，两处只负责传数据。 */

/* lineWidthFor 按**系列数**给线宽：系列多时略细、少时略粗。
   为什么与系列数挂钩：线宽是"信息密度"的补偿手段。1~3 条线时线细会显得
   单薄、且单条线的视觉权重不足以承载注意力；>6 条时线越细越不糊 ——
   60px 高的绘图区里 8 条 2.0px 线会互相吃掉、趋势读不出来。
   这与既有的"点标记按点数自适应"是同一思路：**图形密度决定笔触粗细**。
   分档取整（2.0/1.8/1.5）而非连续函数，是为了让同一系列数在任何容器宽度
   下都得到同一线宽，避免"窗口一拉线宽就变"的抖动感。 */
function lineWidthFor(n) {
  if (n > 6) return 1.5;
  if (n >= 4) return 1.8;
  return 2.0;
}
globalThis.lineWidthFor = lineWidthFor; /* wb-export */

/* smoothPath 用 **Monotone 三次插值（Fritsch–Carlson）** 生成平滑 <path> 的
   d 属性。入参 pts = [{x, y}, ...]（已投影到屏幕坐标，x 单调递增）。

   ⚠️ 为什么**必须**是 monotone，不能用 Catmull-Rom / 普通三次样条：
   后两者只保证**经过**控制点与一阶连续，**不保证不过冲**。在"余额/用量"
   这类统计图上，过冲会在两个真实点之间画出**数据里不存在的波峰或负值** ——
   例如余额从 4000→4100 的两点之间被样条拱到 4150，用户据此判断"当时冲到
   过 4150"，而成因只是曲线形状。这是**虚构数据**，比"线条不好看"严重得多。
   Fritsch–Carlson 的做法是：先按三点斜率算切线，再把切线限制在相邻割线
   斜率的 3 倍以内（即保证插值函数在每个子区间内单调），于是平滑段
   **始终夹在两端真实值之间**，不会产生局部极值。

   边界：点数 <2 退回直线（无插值意义）；点数 ==2 直接给一条线段
   （两点之间任何"平滑"都是凭空造的弧度）。 */
function smoothPath(pts) {
  if (!pts || pts.length < 2) return '';
  if (pts.length === 2) {
    return 'M' + pts[0].x.toFixed(1) + ' ' + pts[0].y.toFixed(1) +
      'L' + pts[1].x.toFixed(1) + ' ' + pts[1].y.toFixed(1);
  }
  const n = pts.length;
  // 1) 相邻割线斜率 d[i] = (y[i+1]-y[i]) / (x[i+1]-x[i])
  const dx = [], dy = [], d = [];
  for (let i = 0; i < n - 1; i++) {
    dx[i] = pts[i + 1].x - pts[i].x;
    dy[i] = pts[i + 1].y - pts[i].y;
    d[i] = dx[i] === 0 ? 0 : dy[i] / dx[i];
  }
  // 2) 各点切线 m[i]：端点用单侧割线，内部点用相邻割线的加权平均
  //    （Fritsch–Carlson 的标准初始化；下一步再对 m 作单调性约束）。
  const m = new Array(n);
  m[0] = d[0];
  m[n - 1] = d[n - 2];
  for (let i = 1; i < n - 1; i++) {
    if (d[i - 1] * d[i] <= 0) {
      m[i] = 0;                     // 极值点/拐点：切线必须为 0，否则必然过冲
    } else {
      m[i] = (d[i - 1] + d[i]) / 2;
    }
  }
  // 3) 单调性约束（本算法的关键）：把每点切线夹到相邻割线的 3 倍以内。
  //    这一步才是"单调保持"的来源；只做第 2 步仍会过冲。
  for (let i = 0; i < n - 1; i++) {
    if (d[i] === 0) {               // 水平段：两端切线都归零，段内恒为常数
      m[i] = 0;
      m[i + 1] = 0;
      continue;
    }
    const a = m[i] / d[i], b = m[i + 1] / d[i];
    const s = a * a + b * b;
    if (s > 9) {                    // 限制在半径 3 的圆内（Fritsch–Carlson 判据）
      const t = 3 / Math.sqrt(s);
      m[i] = t * a * d[i];
      m[i + 1] = t * b * d[i];
    }
  }
  // 4) 转成三次贝塞尔：控制点 = 端点沿切线外推 1/3 段长（与 Hermite 等价）
  let out = 'M' + pts[0].x.toFixed(1) + ' ' + pts[0].y.toFixed(1);
  for (let i = 0; i < n - 1; i++) {
    const c1x = pts[i].x + dx[i] / 3, c1y = pts[i].y + m[i] * dx[i] / 3;
    const c2x = pts[i + 1].x - dx[i] / 3, c2y = pts[i + 1].y - m[i + 1] * dx[i] / 3;
    out += 'C' + c1x.toFixed(1) + ' ' + c1y.toFixed(1) + ' ' +
      c2x.toFixed(1) + ' ' + c2y.toFixed(1) + ' ' +
      pts[i + 1].x.toFixed(1) + ' ' + pts[i + 1].y.toFixed(1);
  }
  return out;
}
globalThis.smoothPath = smoothPath; /* wb-export */

/* POINT_MARK_MAX 点标记（实心小圆）的**点数上限**：超过即不画圆点。
   为什么：60 个点 × 每点一个 r=2.2 实心圆，在 ~7px 点距下糊成花带——
   圆点是前注意加工最易捕捉的特征，注意力被它抓走反而看不到"线"（趋势）。
   阈值 30 的经验来源：绘图区宽约 900px 时，30 点在 30px 间距下圆点互不
   粘连，仍能起"采样点"的作用；再多就退化为噪音。
   ⚠️ 不画圆点 ≠ 少给信息：hover 仍靠透明大热区（见 POINT_HIT_R）逐点可查，
   且"显著变化"的点在两个图上都仍然保留标记（降噪 ≠ 减信息）。 */
const POINT_MARK_MAX = 30;
globalThis.POINT_MARK_MAX = POINT_MARK_MAX; /* wb-export */
/* POINT_HIT_R 无圆点时使用的**透明热区半径**：圆点不画了，但命中判定不能
   跟着消失，否则 tooltip 只能靠线宽命中、悬停极难触发（线宽仅 1.5~2px）。
   取 6px ≈ 手指/光标可稳定停留的范围，且相邻热区不重叠（点距通常 >12px）。 */
const POINT_HIT_R = 6;
globalThis.POINT_HIT_R = POINT_HIT_R; /* wb-export */

/* shouldMarkPoints 是否画实心圆点（点数自适应）。
   为什么做成函数而不是各处内联比较：这条规则是**两个折线图共有的产品决策**，
   分散写会漂移；且集中一处后"阈值"只有一个真源，调整时不会漏改一处。 */
function shouldMarkPoints(n) {
  return n <= POINT_MARK_MAX;
}
globalThis.shouldMarkPoints = shouldMarkPoints; /* wb-export */

/* drawPointMarker 画一个数据点的标记 + hover 文案。
   marked=true → 实心小圆（能被看见）；false → 透明大热区（不可见但可悬停）。
   两个折线图共用，保证"看不见的点同样查得到值"这一行为在两处一致。 */
function drawPointMarker(x, y, marked, color, title) {
  const r = marked ? 2.6 : 0;
  const t = esc(title);
  if (marked) {
    return '<circle cx="' + x.toFixed(1) + '" cy="' + y.toFixed(1) + '" r="' + r +
      '" fill="' + color + '"><title>' + t + '</title></circle>';
  }
  return '<circle cx="' + x.toFixed(1) + '" cy="' + y.toFixed(1) + '" r="' + POINT_HIT_R +
    '" fill="transparent"><title>' + t + '</title></circle>';
}
globalThis.drawPointMarker = drawPointMarker; /* wb-export */


/* realmOf 归一化账号域：空/未知归入 'other'（不静默丢弃，让它可见）。 */

function realmLabel(key) {
  const r = BH_REALMS.find(x => x.key === key);
  return r ? r.label : '其他';
}
globalThis.realmLabel = realmLabel; /* wb-export */

/* ── 数值格式化（迁移遗漏）── */
function fmtNum(v) {
  const n = Number(v) || 0;
  return n.toLocaleString('zh-CN');
}
globalThis.fmtNum = fmtNum; /* wb-export */
/* fmtTokens 人类可读 token 量（额度评估的数量级都是"亿"）。 */
function fmtTokens(n) {
  n = Number(n) || 0;
  if (n >= 1e8) return (n / 1e8).toFixed(2) + ' 亿';
  if (n >= 1e4) return (n / 1e4).toFixed(1) + ' 万';
  return String(n);
}
globalThis.fmtTokens = fmtTokens; /* wb-export */