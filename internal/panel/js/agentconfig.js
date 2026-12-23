/* agentconfig.js — 客户端接入：配置生成与复制
 *
 * 拆自 internal/panel/app.js。模块之间通过共享运行时命名空间（globalThis）协作，
 * 入口 app.js 按原文件顺序 import 本模块，保证初始化顺序与原单文件一致。
 * 共享状态声明写作 globalThis.X = ...（测试用的合并源码会还原为 let X = ...）。
 */
/* ── 客户端接入 ───────────────────────────────────────────────────── */
/* 只向服务端要「路径 + 片段」，不写盘：面板可能在容器里，碰不到客户端机器。
   密钥由服务端从当前生效配置里取，这里不落 localStorage、不进 URL。 */
/* wb-state */ globalThis.acClients = [];

async function loadAgentConfig() {
  const note = $('acNote');
  try {
    if (!acClients.length) {
      const d = await api('agent_config');
      acClients = d.clients || [];
      const sel = $('acClient');
      if (sel && !sel.options.length) {
        sel.innerHTML = acClients.map(c =>
          '<option value="' + esc(c.id) + '">' + esc(c.label) + '（' + esc(c.protocol) + '）</option>'
        ).join('');
      }
    }
    await genAgentConfig();
  } catch (e) {
    if (note) note.textContent = '读取失败：' + (e.message || e);
  }
}
globalThis.loadAgentConfig = loadAgentConfig; /* wb-export */

async function genAgentConfig() {
  const note = $('acNote');
  const sel = $('acClient');
  const client = sel ? sel.value : '';
  if (!client) return;
  let q = 'client=' + encodeURIComponent(client);
  const base = $('acBase') ? $('acBase').value.trim() : '';
  const model = $('acModel') ? $('acModel').value.trim() : '';
  if (base) q += '&base_url=' + encodeURIComponent(base);
  if (model) q += '&model=' + encodeURIComponent(model);
  // OpenCode 2.x 的自定义 provider 只能在 models 段列模型，不给就是空 provider（issue #417）。
  if (client === 'opencode') {
    if (!mdAll.length) { try { const md = await api('models'); mdAll = md.models || []; } catch (e) { /* 拿不到就只列默认模型 */ } }
    if (mdAll.length) q += '&models=' + encodeURIComponent(mdAll.map(m => m.id).filter(Boolean).join(','));
  }
  if (note) note.textContent = '生成中…';
  try {
    const d = await api('agent_config?' + q);
    renderAgentConfig(d.result);
    if (note) note.textContent = '';
  } catch (e) {
    if (note) note.textContent = '生成失败：' + (e.message || e);
  }
}
globalThis.genAgentConfig = genAgentConfig; /* wb-export */

function renderAgentConfig(res) {
  const out = $('acOut');
  if (!out) return;
  if (!res) { out.innerHTML = ''; return; }
  const files = (res.files || []).map((f, i) =>
    '<div class="box"><header><h3>' + esc(f.path) + '</h3>' +
    '<span class="note">' + esc(f.format) + ' · ' + esc(f.mode === 'merge' ? '并入现有文件' : f.mode) + '</span>' +
    '<span class="grow"></span>' +
    '<button type="button" class="xs" data-ac-copy="' + i + '">复制</button></header>' +
    '<div class="pad"><pre class="ac-pre" id="acPre' + i + '">' + esc(f.content) + '</pre></div></div>'
  ).join('');
  const notes = (res.notes || []).map(n => '<li>' + esc(n) + '</li>').join('');
  out.innerHTML =
    '<div class="box"><header><h3>连接信息</h3><span class="grow"></span>' +
    '<span class="note">' + esc(res.label || res.client) + '</span></header>' +
    '<div class="pad">' +
    '<div class="grid2">' +
    '<label class="fld"><span class="lb">根地址（不带 /v1）</span>' +
    '<input readonly value="' + esc(res.root_url) + '"></label>' +
    '<label class="fld"><span class="lb">OpenAI 兼容地址</span>' +
    '<input readonly value="' + esc(res.base_url) + '"></label>' +
    '</div>' +
    (res.key_included ? '' : '<div class="hint">网关未启用鉴权，片段里的密钥是占位符，可原样保留。</div>') +
    (notes ? '<ul class="hint">' + notes + '</ul>' : '') +
    '</div></div>' + files;
  out.querySelectorAll('[data-ac-copy]').forEach(btn => {
    btn.onclick = () => copyAgentFile(btn.dataset.acCopy);
  });
}
globalThis.renderAgentConfig = renderAgentConfig; /* wb-export */

async function copyAgentFile(i) {
  const pre = $('acPre' + i);
  if (!pre) return;
  try {
    await navigator.clipboard.writeText(pre.textContent);
    toast('已复制');
  } catch (e) {
    toast('复制失败：' + (e.message || e), 'bad');
  }
}
globalThis.copyAgentFile = copyAgentFile; /* wb-export */

if ($('btnAcGen')) $('btnAcGen').onclick = () => genAgentConfig();
if ($('acClient')) $('acClient').onchange = () => genAgentConfig();