<p align="center">
  <img src="https://raw.githubusercontent.com/DGZSbot/ai-icon/refs/heads/main/WorkBuddy.png" alt="WorkBuddy2API" width="120">
</p>

<h1 align="center">workbuddy2api-hub</h1>

<p align="center">
  <b>把腾讯 CodeBuddy / WorkBuddy 账号变成 OpenAI / Anthropic 兼容 API 的多账号网关 · 附 Web 管理面板</b><br>
  双协议 · OAuth 登录 · 账号池轮转 · 熔断冷却 · 会话粘性 · <b>剩余配额预测降权</b> · <b>主备入口自动切换</b> · 联网检索 · 定时签到 / 保活 · 成长任务一键完成 · 流式 / 非流式 · 面板口令分离
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.26.10-00ADD8?logo=go&logoColor=white&style=flat-square">
  <img alt="API" src="https://img.shields.io/badge/API-OpenAI%20%7C%20Anthropic-412991?style=flat-square">
  <img alt="Deploy" src="https://img.shields.io/badge/Deploy-Single_Binary%20%7C%20Docker%20%7C%20OpenWrt-2496ED?style=flat-square">
  <img alt="License" src="https://img.shields.io/badge/License-MIT-green?style=flat-square">
</p>

---

> **血缘**：本仓是 `Sliverkiss/workbuddy2api`（已删库）→ `linguo2625469/workbuddy2api-panel`（2026-10-21 停更）→ `misakano7545/workbuddy2api-panel`（活跃延续）→ **本仓** 的第四棒；同时融合了 [niyouqianma/workbuddy2api-hub](https://github.com/niyouqianma/workbuddy2api-hub)（Python 血脉）的三个独门能力：**剩余配额窗口预测降权**、**出站头逐路径审计纪律**、**发布校验和 / OpenWrt ipk 发布矩阵**。完整的双仓对决与移植取舍见 LICENSE 血缘链。
>
> 感谢 Sliverkiss / linguo2625469 / misakano7545 / niyouqianma 四位维护者——没有这条互相借鉴的链路，就没有本仓。
>
> [!IMPORTANT]
> **风险自评（如实）**：本仓是**非官方**网关；源头仓库已删库、直接上游已停更，**每一环都没有官方支持与后续保障**。上游（腾讯）自 2026-10-23 起持续收紧对非官方客户端的识别与拦截——**通道可能随时不可用，账号风控/封禁由使用者自行承担**。本仓维护者精力有限，更新随缘、响应不定，不构成任何 SLA。
>
> **维护方式披露**：issue/PR 处置、代码审查与修复实现由 AI 编码 agent 辅助完成，合并与发布决策由维护者本人作出。
>
> **反滥用底线**：本项目免费、开源、仅限**本人授权账号、个人自用**。拿它搭对外中转站、做批量小号、售卖额度——任何一种都会加速整条血脉走向停更（上游禁用反代的首要诱因就是这类滥用）。请自重。

## 项目简介

WorkBuddy2API 是一个自托管的 **OpenAI 兼容反向代理网关**，将腾讯 CodeBuddy（`copilot.tencent.com`）账号包装为统一服务。入站支持 `chat_completions`（`POST /v1/chat/completions`）、`codex_responses`（`POST /v1/responses`）与 `anthropic_messages`（`POST /v1/messages`，同样接受 `POST /messages`）。

- 官方不提供 OpenAI 形态的开放 API，本项目通过 **OAuth 设备授权**（面板「添加账号」或 `login.sh`）获取账号凭证，在网关侧做 token 自动刷新、账号池调度与流量治理；
- 面向 **个人多账号** 场景：多账号共享、单号故障自动换号、冷却 / 熔断防止雪崩、会话粘性保证多轮上下文不跳号；
- 对客户端暴露 `chat_completions`、`codex_responses` 与 `anthropic_messages`。模型名原样交给上游，不把 `claude-*` 改写成别的模型。

> ⚠️ 合规须知：本项目是**非官方**网关，使用 CodeBuddy 账号作为上游，**仅限本人授权账号、本机 / 私有环境测试**。详细边界见[安全与合规](#安全与合规)。

## 核心能力

| 能力 | 说明 |
|---|---|
| 🔑 **OAuth 一键登录** | `login.sh` / 面板设备授权流程，三站点可选（CN / 官方国际站 / 旧桌面端），自动落盘凭证并加载新账号 |
| 🔄 **多账号池** | 快过期积分优先（硬优先）+ 成本分层 + **可选选号策略**（加权随机 / 轮询 / 顺序耗尽，`pool.selection_strategy`，热生效）+ Top-5 候选 + 防惊群 |
| 🛡️ **熔断与冷却** | 429 软冷却 600s 起指数退避（封顶 `soft_rate_max`）、404 固定 60s 短冷却、402 硬冷却至次日 04:00、连续失败熔断、在途租约限流 |
| 🧲 **会话粘性** | 同一会话（`conversation_id`）尽量绑定同一账号，TTL 滚动续期，失败自动解绑，可镜像 Redis 防重启丢失；支持**按模型缓存时间统计自动设定 TTL**（默认开启，可手动按模型覆盖，见下） |
| ⏰ **定时任务** | 签到（09/21 点，末尾自动跑**连登管家**：兑换已解锁档位 + 抽完抽奖次数）+ 活跃上报（10 点，点亮连登 / 解锁领养 + streak 自检；国际号另跑**网页会话腿**，见下）+ 猫猫旅行（09/21 点，独立排程）+ token 保活（22 点）+ **成长任务队列**（11 点，自动跑一遍任务中心待办），各类独立开关 |
| ⚡ **流式 + 非流式** | 出站强制 `stream:true`；SSE 帧按规范白名单重建；非流式由本地聚合为单响应 |
| 🧠 **推理模型兼容** | DeepSeek 思维链注入（`thinking.type=enabled` + 默认档）、`reasoning_content` 多轮回填、effort 档位自动对齐到模型支持的**最近档**（同距优先模型默认档，行里显示生效档位）；网关侧 `thinking.*` 档位策略（客户端优先 / 网关优先 + 作用域「只档位 / 档位与开关」，含按模型覆盖、`off` 尊重与保存后热生效） |
| 💬 **系统提示词体系** | 网关自有提示词替换客户端 system（默认 `custom`），从源头消灭 system 来源的内容误报；`passthrough` 遇拦截自动降级重试 |
| 🗑️ **指纹脱敏** | 出站请求体黑名单指纹字段清洗（可关闭），与提示词体系两层叠加 |
| 📊 **可观测** | 每请求一行表格日志（TTFB / token 速率 / uid）；**运行日志按天落盘**（重启回填、按今日/3 天/7 天导出 ZIP）；**上游劣化滑窗告警**（5 分钟窗内 TTFB≥8s 占比≥30% 或 5xx≥10% 时打一条聚合 WARN——「全 200 但每个请求 20 秒」这种无告警停摆从此可见）；`/healthz` 带 `service` 身份标识可接负载均衡 / 宿主探活 |
| 🧮 **剩余配额预测降权** | 6004 撞线历史反推每个 (账号, 模型) 的 24h 预算（撞线前 24h 成功用量采样，跨天 6/3/1 加权、同账号先均值再跨账号），剩余占比 ≤5%/15%/30% 的组合选号权重除 4/3/2/1——撞线前主动避让快烧完的配额线，而不是等 429 才反应。只降权不排除；`features.remaining_priority_enabled` 默认关，热生效 |
| 🌐 **主备入口自动切换** | 主域 TCP/DNS/TLS 握手失败自动标记 5 分钟，期间改走备源（CN 缺省 = 官方 NetworkFailover 的 copilot.tencent.com），到点回探主入口；`upstream.httpdns_url` 可选 DNS 失败 HTTPDNS 兜底直拨（SNI 不变，指纹层零改动） |
| 🔐 **面板口令分离** | `-set-panel-password` 把面板与 api_key 拆成两把钥匙（PBKDF2-SHA256 信封，改口令不落明文）；失败按 IP 滑窗限速（5 次/10 分钟封 15 分钟，连续封禁翻倍封顶 1h）；未配置口令时维持 api_key 共用旧行为，前端零改动 |
| 💾 **状态持久化** | 池状态本地原子落盘 + Upstash Redis 异步镜像（可选），重启择新恢复 |
| 🎬 **媒体生成 + MCP** | 生图 / 改图 / 出视频（异步任务，可阻塞等结果）与 `POST /mcp`（MCP 工具：生成图片、改图、生成视频、查任务、列媒体模型）；记账、换号、错误策略与对话走同一条路径。另有**可选**的「裁掉右下角水印」后处理（默认关闭）。3D 生成（`/v1/3d/*` + `generate_3d` / `get_3d_task`）代码已就绪但**默认关闭**，打开后临时云凭证由网关用已登录账号自动签发（默认，无须手工收集；也可手工覆盖，见下） |
| 🖥️ **Web 管理面板** | 内嵌单页面板（明暗主题），账号运维 / 模型档位查询 / 在线改配置（热生效）/ 运行日志 / 积分任务，见 [Web 管理面板](#-web-管理面板) |

### 模型名与域前缀

请求里的 `model` 可带 `cn:` / `global:` 前缀（`cn:deepseek-v4.1-flash` / `global:deepseek-v4.1-flash`），它是**网关侧的选号协议**，出站前剥掉、上游只认裸名。**不带前缀默认固定走 cn 域**，不是两域负载均衡：`/v1/models` 的条目全部带 `cn:` / `global:` 前缀，没有裸名条目（issue #320）。

两个域是不同站点——模型目录、免费窗口、积分各自独立，同名模型的价格常不一样（例：`cn:deepseek-v4.1-flash` 倍率 `x0.11`，`global:` 同名限时 `x0.00`），所以跨域要**点名**。

客户端只肯发裸名、又想让它走别的域，两条路：

**A. 裸名域偏好**（`models.bare_realm`，面板「设置 → 裸名域偏好」，保存即热生效）：

| 档位 | 行为 |
|---|---|
| 留空 / `cn` | 固定走 cn（默认，现状零变化） |
| `global` | global 有健康号**且**该域目录里确有这个模型才走 global，否则回 cn |
| `auto` | 两域目录都已知时按「可接号数」取多，平手回 cn |

目录未知的域不参与选择（宁可回 cn 也不把裸名打到没有该模型的域上——上游回请求级 4xx 不换号）；显式 `cn:` / `global:` 前缀与模型映射目标永远不被改写；只对对话主路径（`/v1/chat/completions`、`/v1/messages`、`/v1/responses`）生效。代价：目录冷缓存时首个裸名请求会多一次上游目录探测（CN 10 分钟 / global 1 小时各一次）；上游刚上架的新模型在目录刷新前裸名打不到，用 `cn:新模型` 显式点名。

**B. 模型映射**（`models.aliases`，面板「模型映射」是同一份配置，键不带前缀＝两域都生效）：

```
deepseek-v4.1-flash=global:deepseek-v4.1-flash
```

改道后这个裸名只走国际站号，国际站满了回 `429 pool_busy` 而不会回落 cn（别名是单目标，没有兜底链）；要保留 cn 兜底就用上面的 `bare_realm: global`，或让客户端直接发 `global:` 前缀。

### 模型缓存时间统计（智能设定会话粘性）

会话粘性的 TTL 不再只有一个全局值：网关从**实时请求事件**（与请求日志同源）推断每个模型的前缀缓存存活时间，并可按模型自动设定 TTL，辅助设置会话粘性参数。

**记录方式**（`internal/cachestat`）：

- 按 `realm:model` 分模型统计；同模型、同账号、同会话的相邻两次成功请求为一组样本。
- `gap = 本次请求开始时间 − 上一次请求写入缓存时刻`（写入时刻 ≈ 上一次请求开始 + TTFB）。
- 本次缓存命中（`hit/(hit+miss) ≥ 50%`）→ **有效样本**：缓存至少活了 `gap`（下界）；本次整段未命中（`hit=0` 且 `miss>0`）→ **失效样本**：缓存在此之前已失效（上界）。
- 仅接受续轮（本次 prompt token 不少于上一次）且 `gap ∈ (0, 7d]` 的样本（多日缓存也能观测到）。**只有间隔 ≥5 分钟、prompt（hit+miss）≥10000 token 的空闲样本参与建议值**：连续任务内间隔 <5 分钟的命中只计入 `active_valid` 展示计数；<10K token 的短 prompt 上游基本不缓存（命中恒为 0），会把失效样本污染成分钟级。
- 样本按 `(模型, 会话)` 记忆上一轮，不按账号：会话换号后那个号的前缀已经落后，必然 miss。**失效样本要求本次账号 == 上一轮账号**；命中样本不论账号都算数（命中就是缓存确实活着）。
- 每模型保留最近 512 个空闲有效样本、256 个空闲失效样本（按时间淘汰），默认只用最近 72h 内的样本。

**建议值计算**：

- `L = max(空闲有效样本)`（观测到的最长空闲命中，已知至少能活这么久），`建议值 = ceil5m(L × 1.2)`（加 20% 余量，向上取整到 5 分钟）。不用分位数：观测到的间隔分布被用户行为截断（大多数人几分钟就回来），P90 反映的是「用户多久回来一次」而不是缓存寿命——实测 deepseek 的 P90 只有 18 分钟，但同一账号 23.8 小时后仍然命中。
- 只有 `gap > L` 的失效样本才算上界证据（`gap ≤ L` 的失效与已观测到的命中直接矛盾：账号切换、前缀变化、上游偶发未命中）；这类样本 ≥ 5 个时取 `U = P25(它们)`，`建议值 = min(建议值, floor5m(U × 0.9))`。
- 没有上界时只有下界证据：若建议值低于当前生效 TTL，视为证据不足不调整（只上调、不下调），避免仅凭「还没观察到更长的命中」就把 TTL 调小、反而丢掉仍有效的缓存。
- 建议值限制在 5 分钟 ~ 7 天（上游上下文缓存官方口径是「数小时到数天」）；空闲有效样本不足 `min_samples`（默认 20）时不产出建议，沿用全局 `session_sticky.ttl`（默认 30 分钟）。

**自动应用**（`session_sticky.smart_ttl`，默认 **开启**）：

- 后台按 `eval_interval`（默认 5 分钟）刷新统计并落盘；这**不是**改参频率——同一模型两次调整至少间隔 `auto_apply_interval`（默认 6h）。
- 建议值相对当前生效值变化不足 `max(5 分钟, 当前值 × change_threshold_percent%)`（默认 20%）时不改，避免频繁改动。
- 手动 `model_ttl` 覆盖该模型时跳过自动调整。
- 关闭后停止自动更新，TTL 按「手动按模型 TTL > 上一次生效值 > 全局 TTL」解析。

**配置**（`config.json` 的 `session_sticky` 节，全部热生效，无需重启）：

| 键 | 默认 | 说明 |
|---|---|---|
| `smart_ttl` | `true` | 智能设定会话粘性：自动应用建议值；关闭后冻结上一次生效值 |
| `model_ttl` | `{}` | 手动按模型 TTL：`{"deepseek-v4.1-flash":"15m","global:glm-5.3":"1h"}`，裸名同时作用于 cn/global |
| `auto_apply_interval` | `"6h"` | 同一模型两次自动调整的最小间隔 |
| `eval_interval` | `"5m"` | 后台刷新统计/落盘的节拍（只影响统计刷新，不影响改参频率） |
| `sample_window` | `"72h"` | 统计样本窗口 |
| `min_samples` | `20` | 建议值生效所需的最少空闲有效样本数（间隔 ≥5 分钟、prompt ≥10K token） |
| `change_threshold_percent` | `20` | 建议值相对当前生效值的变化阈值（%，合法 0~90） |
| `ttl` | `"30m"` | 全局兜底 TTL（数据不足/无模型值时使用） |

统计状态持久化在状态文件同目录的 `cache-stats.json`。开关与参数在面板 **配置 → 模型缓存时间统计（会话粘性）** 区块查看和切换；同一区块展示每个模型的有效/失效样本数、最近有效/失效时间、有效最大 / 失效 P25、建议 TTL、当前生效 TTL 与来源（手动 / 自动 / 上一次生效 / 全局），数据来自 `GET /panel/api/cache_stats`。

**C. 按模型钉域**（`models.routes`，面板「模型钉域」，保存即热生效）：

```
claude-*=global, glm-5.3=cn, gemini-*=cn|global
```

逐模型覆盖 A 的档位：匹配名裸名、大小写不敏感、支持结尾 `*` 前缀通配；同一模型命中多条时取最长匹配（精确认 `claude-sonnet-4` 压过通配 `claude-*`），同一匹配名重复会在保存时报错。钉 `global` 仍要过 A 的两道闸（`global_enabled` 开着 + 该域目录确有这个模型且有健康号），过不了回落 cn——钉错域换来的是请求级 4xx 且按既定口径不换号。显式 `cn:`/`global:` 前缀与别名目标不受影响。与 B 的分工：**B 换名字**（响应回显客户端原发名），**C 只换域**（名字不变）。

等号右边可以写**多个域**表示兜底顺序（`gemini-*=cn|global`）：按序取第一个「开关允许 + 目录有该模型 + 还有可接号」的域，一个都不满足时退回第一个候选、按旧闸走（池子该 429 还是 429）。只写一个域就是**钉死**语义，不会被顺延——同一个配置里两种语义靠条目自身区分，不需要第二个开关。CN 候选不做目录校验：CN 目录得打上游才有，为兜底每请求拉一次不划算，而 cn 缺模型时上游回 11102 属于请求级错误，与「固定走 cn」的既有口径一致。

## 🎬 媒体生成：生图 / 改图 / 出视频 / MCP

网关除了对话，还把 WorkBuddy 的**媒体模型**包成 OpenAI 形态的 HTTP 接口，并额外给出一个 **MCP（Model Context Protocol）** 端点——Claude Code / Codex / Cursor / DeepSeekRuntime（DSH）这类 agent 配一行就能拿到「出图 / 出视频」工具，不必自己实现一遍鉴权、轮询和记账。

### 接口一览

| 方法 | 路径 | 用途 |
|---|---|---|
| POST | `/v1/images/generations` | 文生图 |
| POST | `/v1/images/edits` | 改图 / 图生图；`image` 可传公网 URL、`data:` URL 或 multipart 文件 |
| POST | `/v1/videos` | 提交视频任务（OpenAI Videos 资源的路径，等价于下一行）。缺省秒回 `task_id`（异步，客户端自己轮询）；`wait=true` 才阻塞到出片后回 200 |
| POST | `/v1/videos/generations` | 同上 |
| GET | `/v1/videos/{task_id}` | 查任务（`queued` / `in_progress` / `completed` / `failed`） |
| GET | `/v1/videos/{task_id}/content` | 取成品字节（流式转发签名直链，不落盘；任务没出片回 409） |
| POST | `/v1/videos/tasks` | 查任务，body `{"task_id":"..."}`（给不方便用路径参数的客户端） |
| POST | `/v1/3d/generations` | 文生 / 图生 3D；默认异步返回 `job_id`（需 `features.three_d_enabled`） |
| POST | `/v1/3d/tasks` | 查 3D 任务，body `{"job_id":"..."}` |
| GET | `/v1/3d/{job_id}` | 查 3D 任务 |
| POST | `/v1/images/strip-watermark` | 裁掉底部纯白留白（顺带去水印），默认关闭；见「去水印」 |
| POST | `/mcp` | MCP（JSON-RPC 2.0，Streamable HTTP 形态），见下 |

视频回执按 OpenAI Videos 的 Video 资源出（`object:"video"`、`status` 四态、`seconds` 是字符串、`progress` 只有 0/100、`error` 是 `{code,message}` 对象），另带 `data[].url` / `videos[].url` / `usage.credit` 这几个自解释字段。OpenAI 的 Videos API 本身已于 2026-09-24 关停，这里对齐的是它还留在各家 SDK 里的形状。图片侧 `response_format:"b64_json"` 由网关取直链后转 base64（上游无视该参数）；`n>1` 直接回 400 —— 上游一次只出一张，宁可拒绝也不静默少给。

模型名照旧带域前缀：`cn:hunyuan-image-alpha`、`cn:hunyuan-image-alpha-edit`、`cn:minimax-video-h3`、`cn:kling-video-v3`。`/v1/models` 会把媒体模型单列并带 `image_generation` / `video_generation` 标记（`modalities.output` 分别是 `["image"]` / `["video"]`）；没配 `model` 时生图用 `cn:hunyuan-image-alpha`、生视频用 `cn:minimax-video-h3`。

### 生图 / 改图

```bash
curl -s http://127.0.0.1:7863/v1/images/generations \
  -H "Authorization: Bearer $WB2API_KEY" -H 'Content-Type: application/json' \
  -d '{"prompt":"一只戴礼帽的柴犬，像素风","size":"1024x1024"}'

# 改图：image 支持公网 URL / data: URL / multipart 文件
curl -s http://127.0.0.1:7863/v1/images/edits \
  -H "Authorization: Bearer $WB2API_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"cn:hunyuan-image-alpha-edit","prompt":"把背景换成星空","image":"https://…/in.png"}'
```

回执**原样透传**上游（`{created, data:[{url}], usage:{credit, …}}`），网关不转存字节——图是签名直链，约 24h 有效，要长期保存请自行落盘。实测 5.71 积分/张（`cn:hunyuan-image-alpha`）。

> 改图的输入图必须是上游**取得到**的地址。拿「刚生成的那张图的签名直链」直接回投给改图接口，实测上游会回 `invoke model error`（它取不到/不认那个 URL）；用 `data:` URL 或自己可控的公网地址最稳。

### 出视频（异步任务）

```bash
# 提交（缺省就是异步：秒回 task_id，不占连接等出片）
curl -s http://127.0.0.1:7863/v1/videos/generations \
  -H "Authorization: Bearer $WB2API_KEY" -H 'Content-Type: application/json' \
  -d '{"prompt":"一杯热咖啡，热气缓缓上升","seconds":4}'
# → {"id":"1312831544-WandVideo-…","object":"video","task_id":"…","status":"queued", …}

# 查（GET 不阻塞：立刻回当前状态；status=completed 时 data[].url 就是成品）
curl -s http://127.0.0.1:7863/v1/videos/1312831544-WandVideo-… \
  -H "Authorization: Bearer $WB2API_KEY"

# 非要同步也行（自己的请求预算够长再这么用：minimax 约 124s、kling 约 473s）
curl -s http://127.0.0.1:7863/v1/videos/generations \
  -H "Authorization: Bearer $WB2API_KEY" -H 'Content-Type: application/json' \
  -d '{"prompt":"一杯热咖啡，热气缓缓上升","seconds":4,"wait":true,"timeout_seconds":900}'
```

请求参数：`prompt`（必填）、`model`、`seconds`（实测 4-15）、`resolution`、`aspect_ratio`（`16:9` / `9:16` / `1:1`）、`negative_prompt`、`enable_audio`（默认 `true`）、`watermark`（默认 `true`）、`image`（图生视频，公网/签名 URL）、`last_image`（尾帧）、`reference_images` / `reference_videos` / `reference_audios`（参考素材，`["url", …]` 或上游原形 `[{"image_url": …}]` 都收，网关补成上游的对象数组）、`wait`（缺省 `false`，异步秒回 `task_id`；`true` 才同步等到出片）、`timeout_seconds`（同步等待上限，配合 `wait:true` 生效：缺省 900，封顶 1800）。除 `wait` / `timeout_seconds` 与三个 `reference_*` 的形状转换外，都原样交给上游。

回执（出片后）：

```json
{"id":"…","object":"video","task_id":"…","status":"completed","model":"cn:minimax-video-h3",
 "created_at":1793801279,"completed_at":1793801403,"size":"768P","seconds":4,
 "data":[{"url":"https://aigc-output-video-….cos.ap-guangzhou.myqcloud.com/….mp4?q-signature=…"}],
 "videos":[{"url":"…"}],
 "usage":{"credit":57.14,"output_video_tokens":200000,"output_video_duration":4,"output_video_coefficient":1},
 "hint":"视频地址是签名直链（约 12 小时有效）；需要长期保存请自行落盘。"}
```

实测口径（2026-11-04，CN 池）：

| 模型 | 请求 | 实际扣费 | 出片耗时 | 回执 size |
|---|---|---|---|---|
| `cn:minimax-video-h3` | 4s / 16:9 / 有声 | 57.14 | ≈124s | `768P` |
| `cn:minimax-video-h3` | 4s 图生视频 | 57.14 | ≈124s | `768P` |
| `cn:kling-video-v3` | 4s（实际出 5s） | 102.86 | ≈473s | 不回该字段 |

几个必须知道的坑：

- **上游不校验 `aspect_ratio` / `resolution`**：`4:3`、`999x999` 都能提交成功并正常出片。网关同样不假装校验（只把合法值写进文档），免得把上游未来支持的比例挡在外面。
- **上游 `usage` 只回一次**：第一次查到 `completed` 时回，之后重复查询没有 `usage`（kling 连 `size` 都不回）。网关在任务台账里缓存这次用量，重复查询照样能拿到 `credit` / `size` / `seconds`。
- **计费只记一次**：提交不扣钱，出片完成那一刻按 `usage.credit` 记一次（任务台账里的「已记账」标记 + 同步/异步两条路径共用同一把锁），重复查询、并发查询都不会重复记账。
- **任务是账号级可见**：上游任务只对提交它的账号可见，账号结构里没有数字租户 id 可以反推，所以网关自己维护「task → 账号」台账；**台账在进程内存里**，重启后查询会退化成逐个账号试、命中即收养（此时若上游不再回 `usage`，这次查询就不带积分明细，但也不会重复扣费）。
- **kling 慢一个量级**：minimax 一出片约 124s、kling 约 473s，所以 `POST /v1/videos/generations` **缺省异步**——秒回 `task_id`，出片后自己 `GET /v1/videos/{id}` 取。以前缺省是同步等到出片，但任何客户端的单次请求预算都远小于出片时长（实测 DSH 插件 dsh-imagegen 的提交预算是 120s），提交必然在 120s 被客户端掐断：上游任务已建好、积分照扣，客户端只看到断连（面板日志里就是 `video | 499 | total=120.0s | out=interrupted`）。要同步必须显式 `wait=true`，那等于自己认下这段等待预算。
- **MCP 侧仍默认阻塞**：`generate_video` 的工具描述承诺「默认阻塞等到出片」，所以 MCP 入口在调用方没写 `wait` 时自己补一次 `wait:true`；显式 `wait:false` 照旧秒回 `task_id`，再用 `get_video_task` 收片。

### 生 3D（异步任务，默认关闭）

> **状态说明（请先读）**：这条链路要的是官方签发的 `ck_t_` 形式**临时云凭证**，不是账号的 OAuth
> access token。签发协议已从官方桌面客户端（5.9.3）静态提取并于 **2026-11-14 真机验证通过**：
> 网关默认用已登录账号自己的 access token 调官方 `/v2/api-keys` 自动签发（与官方客户端
> `connect_cloud_service` 同款行为），提交 → 轮询 → 终态 → 计费 → 产物下载全链路实测可用，
> 约 30 积分/次（3.1 文生 + PBR），产物为 COS 签名直链。

开启（`config.json`）——默认零配置，打开开关即可：

```json
{
  "features": {
    "three_d_enabled": true
  }
}
```

凭证怎么来（`features.three_d_auto_token`，默认 true）：

- **自动签发**：网关拿提交账号的 access token 调 `POST /v2/api-keys`
  （body `{name:"workbuddy-connect-cloud-service", expire_in_seconds:900, temporary:true}`）换
  `ck_t_`，按账号缓存到过期前，上游 401/403 拒绝时自动重签；并发同账号只签一次。请求的 900s
  TTL 上游并不严格执行（实测签发 27 分钟后仍有效）。静态 API Key 账号（`ck_`/`pt_` 前缀）没有
  OAuth 身份，签不出来，该账号的 3D 请求回 503。
- **手工覆盖**：`three_d_temp_tokens` 仍然可用，键是账号 UID、`"*"` 兜底；填了的账号直接用手工
  凭证、不再签发。显式 `"three_d_auto_token": false` 可整体退回「只用手工凭证表」。
- 凭证只进内存，不写日志、不回显到面板、不进错误信息。

`three_d_temp_tokens` 的键是账号 UID，特殊键 `"*"` 作为兜底（不区分账号的凭证）。凭证只进内存，
不写日志、不回显到面板、不进错误信息；官方 TTL 未证实，过期后上游会拒绝，换一份即可。

```bash
curl -s http://127.0.0.1:7863/v1/3d/generations \
  -H "Authorization: Bearer $WB2API_KEY" -H 'Content-Type: application/json' \
  -d '{"prompt":"Q版古代灯笼，PBR材质","model":"3.1","enable_pbr":true}'
# → {"job_id":"…","status":"SUBMITTED"}

curl -s http://127.0.0.1:7863/v1/3d/tasks \
  -H "Authorization: Bearer $WB2API_KEY" -H 'Content-Type: application/json' \
  -d '{"job_id":"…"}'
```

MCP 对应 `generate_3d` / `get_3d_task`（开关关闭时这两个工具不出现在 `tools/list` 里）。文本、`image_url`、`image_base64` 或 `multi_view_images` 至少给一种；支持 `model=3.0|3.1`、`enable_pbr`、`face_count`（10000～1500000）、`generate_type`、`polygon_type`、`result_format`。`LowPoly` 需要 3.0；`Sketch` 需要 prompt 加图片，不支持 3.1；`polygon_type` 仅用于 LowPoly。多视角需同时给单图 `image_url`/`image_base64`，不能与 prompt 同时提供；视角枚举为 `back`、`left`、`right`、`top`、`bottom`、`left_front`、`right_front`。默认 `wait=false`；`wait=true` 时每个进程最长等待 600 秒，`timeout_seconds` 只能把这段时间**缩短**、不能延长。

几个边界要清楚：

- **凭证缺失 / 开关关闭**：分别是 `503 three_d_credential_missing` 与 `403 three_d_disabled`，都不打上游。
- **上游鉴权**：TC3-HMAC-SHA256，`Credential=hy-3d.<临时凭证>`，service `ai3d`、version `2025-05-13`、region `ap-guangzhou`；签名算法与凭证签发均已真机验证。
- **查询回到提交账号**：任务台账在进程内存；**重启后**查询退化为有界探测（与视频同一套：负缓存 / 每分钟额度 / 换号），命中即收养。探测撞限流只暂停探测，不罚账号。
- **记账**：查到终态且有 `ResultCreditConsumed` 时按积分记一次，重复查询、并发查询都只记一次；用量快照存在台账里，后续查询仍能看到 `usage.credit`。
- **重启收养终态任务不补记账**：避免给重启前可能已经记过的任务重复计费；若从未观察过终态，重启后才查到 DONE 的任务可能漏记。
- **单租户前提**：网关只有一个共享 API key，台账只记「提交账号」不记「调用方」——持有 key 即可查任意 `job_id`。这与视频功能是同一信任模型，多租户场景请勿直接暴露。

### MCP 端点（`POST /mcp`）

MCP 端点走 **Streamable HTTP** 的纯 POST 形态（不提供 SSE 流、不维护 session）：客户端发一条 JSON-RPC 就回一条 JSON-RPC。鉴权与 REST 相同（`Authorization: Bearer <api_key>`）；`GET /mcp` 回 405 + `Allow: POST`（客户端据此退回纯 POST）。

```bash
curl -s http://127.0.0.1:7863/mcp \
  -H "Authorization: Bearer $WB2API_KEY" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"0"}}}'
```

工具（7 个；`generate_3d` / `get_3d_task` 仅在 `features.three_d_enabled` 打开时出现，`strip_watermark` 仅在 `features.watermark_strip_enabled` 打开时出现）：

| 工具 | 说明 |
|---|---|
| `list_generation_models` | 列可用的生图 / 出视频模型（读目录旁路缓存，不打上游），带计费与直链时效说明 |
| `generate_image` | 文生图，参数 `prompt`（必填）、`model`、`size`、`quality`、`n`；同步回 URL |
| `edit_image` | 改图，参数 `prompt`（必填）、`image`（URL 或 `data:` URL，必填）、`model` |
| `generate_video` | 出视频，参数 `prompt`（必填）、`model`、`seconds`、`resolution`、`aspect_ratio`、`negative_prompt`、`enable_audio`、`image`、`last_image`、`wait`（缺省 `true`） |
| `get_video_task` | 查任务 / 收片，参数 `task_id` |
| `generate_3d` | 文生 / 图生 3D，默认返回 `job_id`；支持模型版本、PBR、面数和多视角输入 |
| `get_3d_task` | 查 3D 任务，参数 `job_id`；返回 GLB/OBJ 产物与实际积分用量 |

客户端配置（Claude Code / DSH / 任何支持 HTTP MCP 的宿主）：

```json
{"mcpServers":{"wb2api":{"type":"http","url":"http://127.0.0.1:7863/mcp",
  "headers":{"Authorization":"Bearer <api_key>"}}}}
```

约定：**工具执行失败**（上游 4xx/5xx、任务 failed）回 `result.isError=true` + 上游原话进 `content[0].text`，让模型自己读到「时长只支持 4-15 秒」这类可行动信息；**参数不合法**（缺 `prompt` / 缺 `task_id` / 未知工具）才走 JSON-RPC `-32602`。工具调用内部直接复用网关自己的 HTTP handler（`httptest` 形态），所以换号、错误策略、记账、请求日志与 REST 完全同一条路径——不会出现「REST 记了账、MCP 漏了账」这种分叉。

### 去水印（可选，默认关闭）

成品右下角有「AI生成 / WORKBUDD>.」水印。它是**白色半透明**、锚在右下角（距右边 / 下边各约 10px）：1024 / 1536 边长档量出来固定 **111×51px**，1344×1792 档约 126×80px，**不随画布缩放**。

两条路，按需选：

1. **白底上它本来就不显眼**——纯白区像素均值 255.0 / 标准差 0.1，成品最终排在白底上时肉眼看不出来，可以不处理。
2. **要彻底去干净就裁**：让画面底部真有一条纯白留白，再把这条留白整条裁掉，水印必然一起消失（水印最高约 80px，留白 ≥ 90px 才安全）。

模型不总肯留白（实测：杯子 38.5%、猫 31.2%、深色木桌那张只有 1.0%），所以稳的打法是两步：

```bash
# 1) 生成时直接要留白（不给白边就补一刀）
curl -s http://127.0.0.1:7863/v1/images/generations   -H "Authorization: Bearer $KEY" -H "Content-Type: application/json"   -d '{"model":"cn:hunyuan-image-alpha","size":"1024x1536",
       "prompt":"……；画面最下方三分之一是完全纯白留白，不要有任何物体、阴影、反光、文字"}'

# 留白不够？用改图补一条白边（约 5.71 credit）
curl -s http://127.0.0.1:7863/v1/images/edits   -H "Authorization: Bearer $KEY"   -F image=@photo.png   -F 'prompt=把图片最下方约三分之一区域涂成纯白色（#FFFFFF）空白留白，不要改变上方画面'

# 2) 裁掉留白（本地解码裁剪，不扣积分）
curl -s http://127.0.0.1:7863/v1/images/strip-watermark   -H "Authorization: Bearer $KEY" -H "Content-Type: application/json"   -d '{"image":"https://….myqcloud.com/….png","min_blank_px":90}'
```

回执（`data_url` 是裁好的图，`return:"meta"` 时只回数字不返回图）：

```json
{
  "object": "image.strip",
  "width": 1024, "height": 1536, "out_width": 1024, "out_height": 944,
  "boundary": 944, "blank_px": 592, "blank_ratio": 0.385, "blank_lum": 254.4,
  "min_blank": 90, "white_lum": 248, "safe": true, "format": "png",
  "data_url": "data:image/png;base64,…",
  "usage": {"credit": 0, "hint": "本地后处理，不消耗上游积分"}
}
```

参数：`image`（必填：上游产物域 URL / `data:` URL / 裸 base64）、`min_blank_px`（默认 90）、`keep_blank`（裁完在内容下方留几像素白边，默认 0）、`format`（`png` / `jpeg`，省略跟随输入）、`quality`（JPEG 默认 92）、`return`（`data_url` 默认；`meta` 只回数字，适合先校验留白够不够）。

留白不够时回 **422 `no_blank_strip`**，`gateway_hint` 里带实测数字和下一步（先 `edit_image` 涂白）。MCP 侧同名工具 `strip_watermark`，回 MCP `image` content（base64）+ 文本元数据。

开关 `features.watermark_strip_enabled`（默认 `false`，面板保存后热生效）：关着时端点回 **403 `watermark_strip_disabled`**，MCP 的 `strip_watermark` 也不出现在 `tools/list` 里，其它生成接口完全不受影响。默认关是因为它要把成品图回读、解码、再 base64 回传（1024×1536 PNG 约 2.5MB → base64 3.4MB），只在真要彻底去水印时划算。

边界：只裁「整条纯白留白」，不做 inpainting；`min_blank_px` 调小会切到画面内容；裁切会改画幅，介意就 `keep_blank` 少裁一点。图片地址只允许上游产物域（`.myqcloud.com`），防止被当成 SSRF 跳板。

## 代理池与账号绑定

面板「代理池」支持一行一个批量添加，接受 `http`、`https`、`socks5`、`socks5h` URL，包括用户名密码。空行忽略，重复项跳过，无效行单独报告，其他有效行仍保存。例如：

```text
http://user:password@127.0.0.1:8080
https://127.0.0.1:8443
socks5://user:password@127.0.0.1:1080
socks5h://127.0.0.1:1081
```

账号池每行的代理菜单保存后立即生效：

| 模式 | 出站行为 |
|---|---|
| 默认随机 | 每个 HTTP 请求独立从可用节点中随机选择；该请求的重定向和响应流保持同一节点 |
| 直连 | 使用原有直连传输 |
| 固定代理 | 只用绑定节点；节点故障时保留绑定并返回代理错误 |
| 固定地区（绑定请求） | 请求体 `{"mode":"region","region":"CN|广东"}`：按出口画像的地区分组，在同地区启用且未判不健康、未达绑号上限的节点里选绑号最少的一条，落盘为 `region` 绑定（`region` + 当前 `proxy_id` + `auto:true`）；之后当前节点故障只在本地区内换节点 |

分区默认出口（面板「代理池 → 分区默认出口」）按 realm 指定：`cn` 与 `global` 各一条，账号行没单独指定代理时取它。查表顺序是**账号绑定 > realm 默认 > 随机池 > 直连**——账号行里点过「直连」的号不会被 realm 默认覆盖。

**地区自动分组与分配**：代理出口画像里的国家、省级地区和城市（`ip-api.com` 的 `country` / `regionName` / `city`）会在面板「代理池」里按 `region_key`（国家码 + 省级地区，如 `CN|广东`）自动分组、显示分组统计并可按地区筛选；香港、澳门、台湾、新加坡按地区级（`HK`/`MO`/`TW`/`SG`）分组，避免 ip-api 的区/县/英文名把同一地区拆碎，台湾显示名统一为「台湾」。没有画像的节点归「未知地区」，不参与按地区自动分配。账号行的代理下拉和「添加账号」的出口下拉都按地区分组，并提供「固定地区」。`proxy-pool.json` 的 `settings.max_bindings_per_proxy`（默认 `0` = 不限）限制按地区分配时每个代理最多绑几个号；达到上限或同地区没有可用节点时分配报错，不会超绑。**固定地区绑定**（`mode:region`）在节点被判不健康（连续失败达到 `failure_threshold`）后立即在本地区内换到绑号最少、未到上限的可用节点；同地区没有可用节点就保持原绑定，绝不跨地区，手工指定/直连绑定不动。旧式 `fixed + auto` 绑定仍按 `settings.rebind_minutes`（默认 `0` = 关闭）的连续不可用分钟数改绑；该设置不影响 `region` 绑定。改绑在代理测活结果更新时检查，`downSince` 仅保存在内存（重启后重新计时）。

池为空时默认随机使用直连。池中已有节点但没有可用节点时返回错误。代理故障不处罚账号，不触发额外换号重试。聊天、图片、搜索、嵌入、token 刷新、余额和账号后台任务使用同一账号路由入口。加号（OAuth 登录）另有一条专用规则，见下；更新下载沿用原出站行为。

**加号出口（`features.login_bind_proxy`，缺省 `true`，热生效）**：登录那一刻账号还不存在，上面那张查表三级在它身上全部落空，旧行为必然是直连机房 IP。打开这个开关后，`POST /panel/api/login/start` 先从号池里随机挑一条**启用**节点（优先「启用且健康」），`auth/state`、`auth/token`、`login/account` 三个端点全部经这条出口发出；账号落盘后立刻写成该号的**固定绑定**，随后的注册激活、签到、余额刷新与所有任务/聊天都走同一条出口——「哪条 IP 注册的号就一直用哪条」。一条启用节点都没有（或开关关掉）时回落直连并在日志里留一行，不让没配代理的部署因此加不了号；有启用节点但一条都不健康时**仍从启用节点里挑**，宁可让这次登录报代理错误、用户重试，也不静默换成机房 IP。登录响应的 `proxy` 字段回显本次出口（`直连` 或 `代理 <节点名>`），完成时的 `login/poll` 也会回显绑定结果。面板「添加账号」弹窗的「出口」下拉可手动选择：`auto`（缺省，随机可用代理）、`direct`（直连，落盘后写 `direct` 绑定）、`region:<地区键>`（固定地区，同地区绑号最少且未到上限的可用节点）或具体节点 ID（落盘后写该节点的固定绑定）；对应请求体 `{"site":"cn","proxy":"auto|direct|region:<key>|<node id>"}`。`region:<key>` 落盘为 `region` 绑定，节点故障只在本地区内切换；`auto` 落盘为 `fixed + auto`，开启 `rebind_minutes` 后可被自动改绑；手动指定节点不带 `auto`。手动选择优先于 `login_bind_proxy` 开关。

HTTP/HTTPS 使用标准代理传输；`socks5` 在本机解析目标域名，`socks5h` 由代理解析。各节点复用独立连接池，沿用现有 DNS、TLS、响应头超时和流式空闲控制。禁用或删除只关闭空闲连接，在途请求继续完成。

自动测活默认每 60 秒运行，单次超时 10 秒，最多 8 个节点并发。默认检测 `https://www.workbuddy.cn/`，最终响应为 2xx/3xx 即成功。新增节点与重启后的节点先检测，首次成功后进入候选；连续失败 3 次自动禁用，之后连续成功 2 次恢复。面板可修改 URL、间隔、超时与阈值，也可单独或全部检测。手动禁用优先，检测成功仍保持禁用。业务限流、余额不足等响应不影响测活状态。

`features.proxy_exit_lookup`（缺省 `true`，热生效）打开后，代理健康探测成功时**经该代理**向 `ip-api.com` 查一次出口画像（出口 IP、国家、省级地区、城市、住宅或机房、ISP、ASN），每个节点 6 小时内不重查，面板代理行显示出口信息，出口 IP 变化时打一行日志；账号代理下拉与「添加账号」出口下拉的选项也带上出口 IP 便于按出口选择。出口画像同时用于面板的地区自动分组和按地区自动分配；查不到就空着，归「未知地区」。用途包括排查「同一机房的多个出口一起被降权」和把不同账号分散到不同地区出口。不想让节点访问第三方时显式写 `false`；免费档只有明文 HTTP，代理运营方能看到这次请求。

节点、手动启停、账号绑定与测活设置原子保存到 `state_file` 同目录的 `proxy-pool.json`（主文件只存脱敏 URL，**不含代理用户名/密码**）。代理凭据单独保存在同目录的 `proxy-pool.secret.json`（AES-256-GCM 加密；密钥在 `proxy-pool.key`，两者均 0600，部署备份需一并保留 secret 与 key；旧版带明文 userinfo 的 `proxy-pool.json` 启动时自动迁移并清理旧 `.bak`）。健康状态仅保存在内存。代理列表、接口响应和错误日志不返回密码；编辑时密码留空保持原值，从 URL 删除用户名可移除认证。被账号或 realm 默认引用的节点禁止删除（HTTP 409），需先解除引用；从面板删除账号时同步清理绑定。

管理接口沿用面板鉴权：

| 方法 | 路径 | 用途 |
|---|---|---|
| GET / POST | `/panel/api/proxies` | 列表与批量添加（`{"lines":"..."}`） |
| PATCH / DELETE | `/panel/api/proxies/{id}` | 编辑（`name`、`url`、`password`、`enabled`）与删除 |
| POST | `/panel/api/proxies/{id}/check` | 排队检测单个节点 |
| POST | `/panel/api/proxies/check` | 排队检测所有节点 |
| PUT | `/panel/api/proxies/health` | 保存 `url`、`interval_seconds`、`timeout_seconds`、`failure_threshold`、`success_threshold`、`max_bindings_per_proxy`、`rebind_minutes` |
| PUT | `/panel/api/accounts/{uid}/proxy` | 保存 `{"mode":"random"}`、`{"mode":"direct"}`、`{"mode":"fixed","proxy_id":"..."}` 或 `{"mode":"region","region":"CN|广东"}`（固定地区，响应带当前 `proxy_id`；节点故障只在本地区内切换） |
| PUT | `/panel/api/proxies/realm/{realm}` | 保存 `cn` / `global` 的分区默认出口（`random` / `direct` / `fixed`，不支持 `region`） |

### 订阅内容直接导入

除了逐行 URL，同一个输入框也接受**订阅正文**，自动识别三种形态：

- 明文 URI 列表（一行一个，`#` 开头为注释）；
- 整段 base64 订阅（机场/V2Ray 常见形态）；
- Clash / mihomo 的 YAML 配置全文（只取 `proxies:` 段，`proxy-groups:` 等一概不看）。

`ss` / `vmess` / `vless` / `trojan` / `hysteria2` / `tuic` 等协议**不由本网关解析**——传输层只支持 `http`/`https`/`socks5`。这些节点不会被静默丢弃：导入结果里单列「不支持 N 个」并逐条给出协议名，可操作的做法是在本机另起一个 mihomo 导出 socks5 端口，再把那个 `socks5://` 地址导入。

网关**不抓取订阅 URL**：面板进程去 GET 任意外部地址是 SSRF 面（内网探测、云元数据端点），需要有独立的域名白名单与出站审计才安全。把订阅内容（或订阅返回的正文）粘进输入框即可。

## 额度窗口探针

上游的免费额度窗口按**首次请求**起算。某条「账号 × 模型」的配额打满后，上游 429 会给一个「将在 … 重置」的绝对时刻；到点之后如果没有任何请求进来，新一轮窗口就不会开始，额度一直空转——等下一条真实请求进来，起点才被动落到那一刻，中间那段白扔。

网关原来的处理到「解除冷却」为止（允许请求进来），是**被动**的。`schedule.window_probe_enabled`（默认 `true`）打开后，429 带重置时刻时会登记一条窗口（落 `state.json` 的 `model_windows`，跨重启存活），到点由排程主动发一个最小请求（`max_tokens=16`、单条 user 消息）把新一轮窗口的计时起点钉住。

四种结果的处置：

| 探针结果 | 动作 |
|---|---|
| 2xx | 清掉该 (账号, 模型) 的 6004 冷却，删窗口记录 |
| 429 + 更晚的重置时刻 | 换成上游新给的墙钟，计数归零（确实进入了新一轮等待） |
| 429 + 同样/更早的时刻 | 上游还没放开：计数 +1，15 秒后重试 |
| 其它错误 | 同样重试；连续 20 次（约 5 分钟）放弃，下一次真实 429 会重新登记 |

刻意**不**做主动扫描「还没被限流的配额线」（那是另一种功能：请求量随账号 × 模型数增长，与「已知满了、只等起窗」不是一件事）。账号被停用时探针不发请求，只把记录往后推。

## 🎯 成长任务一键完成（17/18）

官方「成长计划」的 18 个成长任务中，**17 个可在面板上一键纯 API 完成**——无需安装官方客户端、无需人工交互，点一下「一键完成」即自动推进进度、等待异步计分落定并**自动领奖**。剩余任务展示操作指引。

### 任务覆盖与奖励

| 任务 | 奖励 | 一键完成方式 |
|---|---|---|
| `first_buddy` | +300c +8e | 解锁上报 → 同意协议 → 领养第一只 Buddy |
| `create_canvas` | +300c +5e | 设计画布创建事件组（Ardot 遥测） |
| `chat_5` | +100c | 对话活跃上报 ×5（自动补足差额） |
| `Model_chat_GLM5.2` | +100c +5e | glm-5.2 真实对话一次（发一条短消息） |
| `RichMeow_Chat` | +100c +5e +UR Buddy | 桌面端对话事件链（6 事件，含成功回执） |
| `Buddy_App` | +100c +5e | Buddy 应用「发现→进入→授权」事件链 |
| `Buddy_App_QQ` | +50c +5e | 企鹅教师助手进入事件链（与上一条共用） |
| `automation_1` | +100c +5e | 定时任务创建成功事件 |
| `Library_read` | +100c +5e | 资料库阅读点击（web 域上报） |
| `template_5` | +100c +5e | 模板使用事件组 ×5 |
| `playbook_prompt` | +100c +5e | 灵感案例「做同款」发送事件 |
| `expert_5` | +100c +5e | 真实专家召唤+使用链 ×5（专家市场拉真实专家 → 真实对话 → 使用事件） |
| `Expert_team_use_3` | +100c +5e | 专家团召唤+使用链 ×3 |
| `Hp_Appearance` | +100c +5e | 主题设置 + 皮肤生效事件 |
| `Expert_lighthouse` | +100c +5e | 轻量云专家召唤+使用链（真实对话 requestId，**可免费领一个月轻量服务器**） |
| `skill_1` | +100c +5e | 真实对话 + 技能加载事件（skill_info） |

**全新账号一键全做完 ≈ +1950 credits +78 能量**，其中仅数个任务涉及真实对话（`Model_chat_GLM5.2` 一条、`expert_5`/`Expert_team_use_3`/`skill_1` 各数条 fast-model 短对话），其余全部为行为事件上报，零对话消耗。

### 不可自动的 1 个

| 任务 | 原因 |
|---|---|
| `Expert_Philanthropy` | 需真实捐款（服务端领奖时校验捐赠回执，已实测无法绕过） |

### 实现原理（简述）

任务计分走 `/v2/report` 行为上报，但**不同任务认不同客户端指纹**：CLI 指纹（`www.codebuddy.cn`）、桌面指纹（`copilot.tencent.com` + `desktopUAFor` 给出的桌面 UA + `workbuddy-desktop` 事件族）、web 指纹（`www.workbuddy.cn` + Node/axios 形态的 `/v2/report`）。网关为每类任务构造对应指纹的判据事件链（`internal/upstream/desktop.go`）；专家类任务额外要求真实专家 id 与真实对话回执（`internal/upstream/streak.go` 之外的 expert 序列）。上报 200 ≠ 计分——面板在执行后轮询任务进度，达标即自动调用 Web 域领奖接口。

> 两个曾经写错、已按真机抓包纠正的点：桌面 UA 不是硬编码版本号，而是与业务链路同源的 `desktopUAFor`（版本由配置驱动，CN 5.11.3 / GL 5.9.4）；**`/v2/report` 路径**不带 `x-client-platform`、`Origin`、`Referer` 或任何 `sec-ch-*`——官方 report 是纯 Node 形态的 11 个头，往这里补 Client Hints 反而是破功。别把两处混为一谈：`/console/account`（`profile.go`）与任务领奖端点（`tasks.go`）**确实**带 `x-client-platform: web`，那是另一条链，删了必坏。

> ⚠️ 行为事件按天幂等：重复点「一键完成」不会重复扣资源，已达标的任务自动跳过。
> 补充（issue #174）：**白名单外**的任务只要进度已达标也会入队，以「只领奖」形态执行（不跑任何动作、不消耗对话配额）——避免任务达标但没人 claim、积分卡在 2000/2100/2300 上不去。

### 🧭 任务中心（面板新视图）

「任务中心」视图把散落的任务能力收拢成一处：

- **全账号任务扫描**：一键拉取每个账号未完成且可自动化的成长任务（含小程序口径），列表一目了然
- **执行队列**：把待办按账号排队执行——账号内串行（与单任务/一键完成共用互斥锁），账号间可选并发（1-3）；执行进度实时更新到每个条目。**同一队列也可按排程每日自动跑**（`schedule.growth_hours`，默认 11 点；排程轮次账号间固定串行）
- **实时任务卡**（`GET /panel/api/tasks/live`）：进入页面即拉，按所选间隔（关 / 1 / 2 / 5 分钟，默认 2 分钟，选择记在浏览器本地）自动刷新，不需要先点扫描；只有还有待办 / 可领 / 查询失败的账号才列任务，全部领完的只计入汇总。一轮对每个启用账号发一次任务表 GET（国内版小程序口径、国际版默认口径，失败不重试），后端缓存 60 秒（多标签页共用，`fresh=1` 在 15 秒内仍回缓存），同一时刻只跑一轮且在后台进行——请求最多等 25 秒，之后带着上一份快照返回（`refreshing: true`）。页面不在前台（切走视图 / 标签页在后台）不轮询，账号任务弹窗的 30 秒静默刷新同样遵守
- **日志分频道**：运行日志按「任务 / 对话 / 系统」三个频道筛选——对话流量再大，任务结果也不会被冲掉；日志条目带频道徽标与时间
- **错误汇总（按时间窗口）**：运行日志的「错误汇总」页签按 1 小时 / 6 小时 / 24 小时（默认）/ 7 天窗口聚合 WARN/ERR——优先读按天落盘的日志（重启后仍在），落盘未启用时退回内存环并提示覆盖范围。主表按「类型」汇总（次数、较上一窗口、涉及账号/模型数、首次/最近、活跃/已停止、24 桶分布条），点击展开到「账号 × 模型」明细；每条错误带问题域（账号/模型/请求/上游/任务/网关）与级别，`info` 类（客户端中断、续写救援等）折叠在下方独立区块。行内「确认」存服务端 `panel-error-acks.json`（与 state 同目录，跨浏览器一致）：确认后行仍显示（灰显），该错误再次发生自动回到未确认；页签徽标 = 未确认的严重+警告行数。

任务中心扫描会合并小程序口径待办（`Sequential_Tasks_*`，默认列表不可见）。accept 带登记回读：上游有过 200 但没落账的情况，未生效会再试一次。

### 🧱 模型规则（面板新视图）

贵模型（`deepseek-v4-pro`、`kimi-k3.1-pro` 这类）只给少数账号用，其余账号只跑便宜常用模型——否则一个号把自己的额度打穿，整个池子连便宜模型都跟着不可用。逐条点 `model_toggle` 太慢，所以做成「规则」：一条规则是一批模型 + 黑/白模式，挂到账号上即刻生效，改规则内容时所有挂了它的账号一起变。

- **黑名单（deny）**：规则里的模型对该账号不可用；**白名单（allow）**：只有规则里的模型可用。多条 deny 取并集、多条 allow 取并集，**deny 优先**
- 模型名可带 `cn:` / `global:` 前缀区分域；不带前缀＝两个域都命中。一条 allow 规则若在该账号所属域**一个模型都没命中**（典型的跨域误挂），视作没挂，不会把这个号静默封死（规则卡上标 `仅 cn 域` 提示）
- 与 `model_toggle` 手动单点开关叠加（任一为禁即禁），但**都优先于**自动冷却；规则不会自愈，重启后从 `state.json` 的 `model_rules` 恢复
- 规则卡片上的「应用」可一次给一批账号挂/摘同一条规则
- **积分线（`min_credits`，只对黑名单）**：填 N 后这条黑名单只在账号积分**低于** N 时生效——高积分的号照旧能用这些模型。用来治「同一批号有的还剩几千分、有的只剩几百」：把贵模型圈进一条带积分线的黑名单，低分的号自动不跑，余额涨回来自动恢复，不用改规则（issue #309）。余额未知（新号还没跑过余额刷新）按 0 算，也就是照拦。白名单配积分线会被拒绝：那会变成「低分号只能用这几个」，语义不同，请用黑名单圈出贵模型

**错误码**：本域所有可选账号都被规则挡住某个模型时，`/v1/chat/completions` 回 **400 `model_not_allowed`**（不是 503 `no_healthy_account`——规则不会自愈，503 会被客户端当成上游抖动反复重试），`error.gateway_hint` 带 `model_rules: N/M account(s) blocked by model rules`。换模型才有用。

### 连登兑换与抽奖（自动）

成长中心连登档位（连续登录 7/14/28 天）兑换后发放积分 / 能量 / 补签卡 / **抽奖次数**，抽奖次数只能从兑换获得。网关把它挂在每日签到排程末尾自动跑闭环（见[定时任务](#定时任务)）：档位解锁当天自动兑换、有抽奖次数自动抽完，全程无需人工盯。

## 🪟 Windows 常驻运行（开机自启 + 崩溃重启）

二进制**不自带守护**：进程退出后不会自己回来，也没有内置服务（SCM）模式。把面板当本地网关用时（上游客户端写死 `127.0.0.1:<端口>`），进程不在等于该 provider 整体不可用——客户端立刻拿到 `connection refused`，不会重试。所以「开机自启 + 退出即重启」得由系统侧提供，下面两种任选一种。

先确认三件事：`wb2api.exe` 的绝对路径（工作目录就是放 `config.json` 的地方）；配置里 `listen` 默认只绑 `127.0.0.1`，不用额外放通防火墙；手动跑一次能起（首次会自动生成含随机 `api_key` 的 `config.json`），再交给常驻项。

### 方案 A：NSSM（推荐，真正的服务）

NSSM 按「进程退出」拉起，不看退出码——面板无论因何退出都会回来，日志也一起接管：

```powershell
nssm install wb2api-panel 'C:\wb2api\wb2api.exe'
nssm set wb2api-panel AppDirectory 'C:\wb2api'
nssm set wb2api-panel Start SERVICE_AUTO_START
nssm set wb2api-panel AppExit Default Restart
nssm set wb2api-panel AppStdout 'C:\wb2api\service.log'
nssm set wb2api-panel AppStderr 'C:\wb2api\service.log'
nssm start wb2api-hub
```

WinSW 同理（`<startmode>Automatic</startmode>` + `<onfailure action="restart"/>`），不另举例。

### 方案 B：任务计划程序（系统自带，不需要装东西）

管理员 PowerShell 执行，把路径换掉：

```powershell
$exe = 'C:\wb2api\wb2api.exe'
$act = New-ScheduledTaskAction -Execute $exe -WorkingDirectory (Split-Path $exe)
$trg = New-ScheduledTaskTrigger -AtStartup
$set = New-ScheduledTaskSettingsSet -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
       -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero)
Register-ScheduledTask -TaskName 'wb2api-hub' -Action $act -Trigger $trg -Settings $set -RunLevel Highest
Start-ScheduledTask -TaskName 'wb2api-hub'
```

两个坑：
- `-ExecutionTimeLimit 0`：默认任务跑满 3 天会被结束掉，常驻进程必须关掉这个限制；
- 这里的「失败后重启」**只对非零退出码生效**——进程自己正常退出（码 0）或被人 `taskkill` 掉，任务不会重来。所以要做到「任何原因退出都拉起」，用方案 A。

### 更新时的注意事项

「一键更新」的设计是**先停旧进程 → 换二进制 → 起新进程**，中间有几秒端口空窗，这期间的请求会失败一次（客户端一般不重试）。两件事别忘：

1. 常驻项若在旧进程退出后立刻拉起，可能抢在 updater 起新进程之前占住端口——更新完确认只有一个进程在跑：`Get-Process wb2api` 与 `netstat -ano | findstr :7863` 的 PID 要对得上；
2. 更新前后各打一次 `curl http://127.0.0.1:7863/healthz`，确认新进程确实起来了（面板右下角也会显示版本号）。

> 内置服务模式（`wb2api.exe install-service` 走 SCM）没有做：更新重启要连带重写服务控制逻辑，且 CI 只有 Linux 构建机，Windows 服务生命周期没法做回归。用上面两种效果等价。

## 🍎 macOS 菜单栏启动器（第三方，不在本仓库）

macOS 上不用自己拼常驻方案：社区维护了一个菜单栏启动器，常驻图标里能启停 `wb2api`、看账号池健康度、一键更新（下载 → sha256 校验 → 停服 → 原子替换 → 重启，失败回滚），模型清单里能直接复制免费模型的 ID。

- 源码与 Release：[`hardwin2023/workbuddy2api-panel`](https://github.com/hardwin2023/workbuddy2api-panel)（`macapp/` 目录，`swiftc` 直接编译，不需要 Xcode 工程）
- 更新源已指向本仓库的 Release，资产按 `wb2api-hub_<version>_darwin_<arch>.zip` 选取（含 `darwin-<arch>` 片段），`checksums` 走 GitHub 每个资产自带的 sha256 `digest`（拿不到就中止，不降级）

**这属于第三方项目，本仓库不构建、不验证它**：我们的 CI 只有 Linux 构建机（`binaries.yml` / `docker-ghcr.yml`），Swift 应用在这里没有回归手段。把它单独放一个仓库 + 这里给个入口，是刻意选择——避免往本仓库塞一份没人能在 CI 上验过的代码。它读的 `/v1/models` 字段（含 `credits` / `promo_*`）由本仓库保证向后兼容：新增字段只增不改，旧客户端读到多少还是多少。

DMG 未公证，首次打开需要右键 →「打开」。

## 部署

| 方式 | 命令 / 说明 |
|---|---|
| **Docker（推荐）** | `bash <(curl -fsSL https://raw.githubusercontent.com/justin0406/workbuddy2api-hub/main/scripts/quick-deploy.sh)`——生成 compose + config.json 并起容器；或直接用仓内 `docker-compose.yml`（镜像 `ghcr.io/justin0406/workbuddy2api-hub`，多架构） |
| **裸二进制** | Release 页按平台下载 `wb2api-hub_<ver>_<os>_<arch>.zip`，解压即用（Windows 双击 / `-m` 启动略，macOS arm64 原生不套 Docker）；首启自动生成含随机 `api_key` 的 `config.json` |
| **OpenWrt** | Release 页下载 `wb2api-hub_<ver>_<arch>.ipk`（aarch64 / x86_64），`opkg install` 后 `/etc/init.d/wb2api-hub start`；配置在 `/etc/wb2api-hub/config.json`（conffiles，升级不覆盖） |
| **发布完整性** | 每个 Release 附 `sha256sums.txt`，下载后 `shasum -a 256 -c` 就地核对 |

面板与 API 同端口：`http://127.0.0.1:7863/panel/`（面板）与 `http://127.0.0.1:7863/v1`（API）。默认只绑回环；对公网暴露前请先 `-set-panel-password` 设面板口令并配 TLS。

## 🆚 血脉增量总账

下表是整条血脉相对 Sliverkiss 原始上游的**累计**增量（linguo / misakano / 本仓逐代叠加，均已在真实多账号环境验证；本仓逐代继承，未删减任何一行）：

### 血脉新增

| 能力 | 说明 |
|---|---|
| **Web 管理面板** | `internal/panel`，前端 go:embed 单文件进二进制，零外部依赖。账号池可视化（健康色条 / 积分量条 / 冷却倒计时）、积分到期分布、单号运维、批量任务、日志查看、明暗主题 |
| **请求指标与脱敏日志** | 面板展示完成成功率 / HTTP 成功率 / 平均耗时 / 最近请求，响应带 `X-Request-Id`；JSONL 只归档请求元数据，不写提示词、响应正文或凭证。请求记录表带**调用来源**（客户端 IP / User-Agent，按 `logging.request_client_info` 可关），支持按 IP / UA / 模型 / 账号 / 请求 ID 与结果筛选 |
| **浏览器内 OAuth 添加账号** | 面板「添加账号」按钮完成设备授权 → 凭证落盘 → **热加载进池（免重启）**，替代命令行 `login.sh` 流程 |
| **在线配置编辑（热生效）** | 面板直接改 `config.json`：API 密钥 / `soft_rate` / 脱敏开关 / 池参数 / 任务排程**立即生效**；装配期字段（listen 等）保存后提示需重启。写入采用深合并 + 原子替换，保留未知键 |
| **模型窗口额度避让** | `pool.model_quota_skip_percent`（issue #305）：上游在每条响应的 `usage.quota` 里给出该 (账号, 模型) 24h 窗口的**已用百分比**与重置时刻（只对免费/促销档模型下发，付费档没有该字段）。配成 N（1~100）后，百分比达到 N% 就把这个组合停车到窗口重置，不用先撞一次 6004。`0` = 关闭（默认，行为与旧版一致）。停车走 6004 同一张模型冷却表：选号跳过、面板「模型锁」可见、到点自动恢复；全池都被停时客户端拿 `429 insufficient_quota` + `gateway_hint: model_quota_window`。代价：百分比是整数粒度（1% 一步），阈值以下仍会烧到接近耗尽；`shared_models` 非空（多模型共享一个窗口）时只停当前这个模型 |
| **延迟感知选号** | 选号权重按账号的 TTFB 做 EWMA（`0.7*old + 0.3*new`，只吃流式首字节，非流式与非正值不喂），再乘 `1/(1+ewma/ref)`，`ref` 取**本批候选中位 EWMA**（相对基准：上游整体排队时全员同比例变慢 → 比值不变 → 不降权，只有真慢的号被压），因子钳在 `[0.15, 1.0]`：免费号不豁免、靠 15% 下限保住兜底作用，**临期号豁免**（积分过期是确定性损失，慢只是体验问题），无样本账号因子 1.0。无配置项，`/status` 的 `latency_ewma` 可核对。代价：EWMA 按账号聚合、不分模型，长思考模型（首 token 前长时间静默）会连带压低这个号在其它模型上的权重 |
| **入站 IP 黑名单** | `security.ip_blacklist`（issue #244）：单个 IP 或 CIDR 列表，命中即在入口回 `403 ip_blocked`，不选号、不写请求日志（扫描流量不再刷面板）。面板「日志」页可改，保存即热生效。判定用的客户端 IP 只在**直连对端是回环/私网**时采信 `X-Forwarded-For` 首段（Caddy 同机反代、Docker 桥接都属这类），否则用 TCP 对端地址——否则拉黑能被一行 header 绕过，也能被反过来栽赃。`/healthz` 与 `/panel/` 豁免：坏规则不会让探活失败触发重启，也不会把运维关在面板外 |
| **付费变体可见（面板 + `/v1/models`）** | 上游 `/v3/config` 的 `ModelRateLimitCap.lines` 声明「免费模型 → 付费变体」对（国际版 `deepseek-v4.1-flash → deepseek-v4.1-flash-sg`、国内 `hy3 → hy3-x`）。官方客户端把它并进免费那一行，免费额度撞顶后按积分继续跑；此前网关两侧都不提它，用户只能靠试（issue #144 → #310）。现在面板「模型与档位」单列该条目、标「付费变体」并指回免费 id，`/v1/models` 也列（`name` 带「（付费）」后缀，`paid_variant_of` 指回免费 id），客户端下拉里就能选到。**它不进 auto/preset 候选链**，`models.allowed` / `models.hidden` 同样按名字生效。网关**不会自动改道**到付费变体：那等于替你花积分 |
| **积分任务体系** | 任务列表 / 接受 / 领取接口 + 面板弹窗；「一键完成」覆盖 **25 个任务**（对话 / 领养 / 桌面行为链 / 模板 / 灵感案例 / 专家召唤 / 技能尝鲜 / 主题 / 资料库等），推进进度、等待异步计分落定后**自动领奖**，纯 API 零客户端依赖 |
| **模型繁忙度（面板）** | 「模型与档位」列出官方 `/v2/chat/busy` 的实时繁忙度（idle/normal/busy/congested/unavailable），只在 `繁忙 / 拥堵 / 不可用` 时挂色标——它解释了 chat 侧偶发的 429 / 6021 queue.full。**只读观测**：不参与选号；服务端偶发对整批回 `unknown`（实测同批重查可在 idle/unknown 间跳），故取不到就不标；同页每行另有**网关档位**下拉（首项＝模型支持的最高档，其余为具体档与 `off`；写入 `thinking.model_defaults` 精确键、保存即热生效，策略关闭时整体禁用并显示生效档）与**下游可见**开关（与 `models.hidden` 同一份黑名单：关掉的模型从 `/v1/models` 隐藏、点名调用被拒，行尾置灰并排到列表末尾） |
| **Responses 有状态** | `POST /v1/responses` 支持 `store:true` 与 `previous_response_id` 续链：落库的请求可按链回放历史（各轮 input/output），不必每轮重发全量。子资源 `GET /v1/responses/{id}`（在途/过期 404）、`DELETE`、`POST .../cancel`（在途才能取消，终态 409）、`GET .../input_items`（`first_id`/`last_id` 分页）。档案是**进程内 TTL 表**（24h、条目与字节上限、最早过期优先淘汰），重启即丢、多副本不共享——`previous_response_id` 找不到时回 404 并提示重发完整 input，不静默降级成「没有前文」。默认形态（不传 `store`、不传 `previous_response_id`）完全不落库，行为与以前一致 |
| **模型发现与跨域** | `GET /v1/models` 是双协议端点：带 `anthropic-version` 或用 `x-api-key` 认证时回 Anthropic 的 `{data:[{type,id,display_name,created_at}],has_more,first_id,last_id}`（支持 `after_id`+`limit`），其余客户端维持 `{object:"list",data:[…]}`。`/v1/` 路径开跨域：`OPTIONS` 预检就地 204（不鉴权），其余响应带 `Access-Control-Allow-Origin: *` 与允许头，401/500 的错误体浏览器也能读到；面板与不带 `Origin` 的命令行请求不加头 |
| **联网检索（官方 agenttool）** | `POST /v1/search` 透传官方 `{base}/agenttool/v1/search`（`{query,max_results}` → `{results[].title/url/snippet/date,total_results}`，查询免费；对 DSH（DeepSeek Harness，按 UA 含 `deepseek-harness` 识别）额外启用 DeepSeek Search API 兼容：接受 `count` 作为条数，`date` 缺失时补 `null`、`title`/`snippet` 缺失时补空串；其余客户端保持上游原文逐字节透传）；同一 base 还提供 `POST /v1/fetch`（`{"url":"https://…"}` → `{"content":"<markdown>"}`，透传官方 `agenttool/v1/webfetch`）。另提供 DeepSeek **官方形状的别名** `POST /v1/tools/search`、`POST /v1/tools/fetch`（官方文档的端点是 `{base}/v1/tools/search` 与 `/v1/tools/fetch`；**别名一律走 DeepSeek 兼容形状、不看 UA**，因为路径本身就是「我要官方 schema」的声明——`dsh-free-search` 这类客户端会把填的 `.../v1` 强制改写成 `.../v1/tools/search`，靠配置绕不开）。DeepSeek 官方的 `need_content` / `ori_question` / `localization` 三个字段**当前被忽略**：上游 snippet 接口没有正文开关，`need_content:true` 不报错但响应里不会有整页正文（`content` 缺省为空）；需要正文请用 `"deep":true` 走综述式检索；加 `"deep":true` 则改走官方**综述式**检索 `agentic_search`（服务端多轮检索 + 抓页 + 带引用综述，回 `done` 帧原文：`synthesis.content` + `results` 整页正文 + `statuses` + `partial` 降级标记）——实测单次 18~66s、prompt ~48K tokens，故默认走 snippet 快路径（~1s）。另在 `/v1/messages` 与 `/v1/responses` 上落地服务端联网工具：客户端（Claude Code / Codex）只声明 `{"type":"web_search_20250305","name":"web_search"}`（或 Responses 的托管 `{"type":"web_search"}`），网关侧先让模型自己写检索词（探测）、执行检索、把结果注入上下文，再走既有流式管道出答案。Anthropic 侧按协议回报 `server_tool_use` + `web_search_tool_result` 块（含来源 URL，且**不**降级成客户端可执行的 `tool_use`）；没声明该工具的请求零额外开销；检索失败如实告知模型（不静默当成「网上没有」），联网不可用则降级为普通对话 |
| **嵌入（OpenAI 兼容）** | `POST /v1/embeddings`（`{model:"bge-m3", input}` → `data[].embedding`）。上游嵌入与对话是两套注册表，`bge-m3` 不在 `/v1/models` 目录里——搜不到不代表没有。开关 `features.embeddings_enabled`，**默认关闭**（关着回 403 `embeddings_disabled`，不是 404）；未知模型上游回 11351，本端映射成 404 `model_not_found`；**单条 `input` 上限约 8192 token**（bge-m3 的 `max_position_embeddings`），超了上游回 11353（包在 500 壳里、实为 TEI 413），本端钳成 400 `input_too_large` 且不换号——只限单条，没有单独的条数/总量上限（仍受 8 MiB 请求体上限约束）；同一个 token 预算对应 8189（重复单字）~2.8 万（英文）字符，别按字符数截断 |
| **语音合成 / 语音识别（官方 audio 端点）** | `POST /v1/audio/speech`（OpenAI 形状：`{input, voice?, response_format?}` → `audio/wav`，24kHz 单声道）与 `POST /v1/audio/transcriptions`（multipart，字段 `file` 或 `audio` → `{text}`）。上游是官方独立端点（`{chatBase}/v2/audio/speech` 的 SSE+PCM、`{chatBase}/agenttool/v1/asr` 的 multipart），**不在 `/v1/models` 目录里**。开关 `features.tts_enabled` / `features.asr_enabled`，**默认关闭**（关着回 403 而不是 404）；协议来自官方桌面端包内 `main/server.js` 的静态反查，已于 2026-11-20 用真号跑通 TTS→ASR 闭环（未抓包对照）。只出 `wav` / `pcm`：上游只产 PCM，声称 mp3 等于撒谎；`voice` **只有 `f191_female_cn_tts2.5_flash` 一个可用**（省略即用它），传 OpenAI 音色名（`alloy` 等）上游回 500 + code 10000 `get voice config failed`，网关按请求级错误直接透传并提示省掉 `voice`；`/v1/audio/transcriptions` 的音频上限 **3MB**（上游硬限，超过回 413 `audio_too_large`），音频必须是 WAV/WebM 等带容器头的格式——裸 PCM 上游回 502 + code 15053 `ASR recognition failed`，网关按请求级透传并提示换容器；`response_format` 认 `json`（默认）/ `text`，`srt` / `vtt` / `verbose_json` 上游没有时间戳故回 400 |
| **托管出图（Responses `image_generation`）** | 客户端（Codex / ChatGPT 那套用法）只声明 `{"type":"image_generation"}`，网关侧先让模型**自己写提示词**（探测），再走本网关的出图管道（选号 / 白名单 / 记账与 `/v1/images/generations` 同口径），成品以 `image_generation_call` 输出项交付：`result` 是 base64，非流式插在 `output` 首位、流式在 `response.created` 之后补 `output_item.added/done`。单请求只出一张（与 `n>1` 拒绝同口径）；出图失败照样回到文本回答，但注入的是「出图接口不可用」，模型不能假装已生成。没声明该工具的请求零额外开销 |
| **成长任务队列每日排程** | `schedule.growth_hours`（默认 `[11]`）+ `schedule.growth_enabled`：面板任务中心的执行队列按排程每日自动跑一遍（扫描待办 → accept → 动作 → 达标领奖），与手动入口共用同一队列与账号锁；`POST /admin/tasks/growth/run` 可手动补跑 |
| **国际版每日活跃（网页通道）** | 国际版每日 30/50 积分只认「**跑完的网页 agent 会话**」——桌面身分 chat/completions 与 `/v2/report` 只点亮连登，积分不动（issue #111 实测）。排程的国际版活跃腿因此完整复刻网页端链路：`POST /console/as/conversations/` 建会话 → `GET .../{id}/session` 取沙箱 `link`/`token` → ACP over SSE（`initialize` → `session/load` → `session/set_model` → `session/prompt`）→ 轮询 `data.status` 到 `completed` → `stop`（失败再 `delete`）。三个必须照抄客户端的细节：ACP 鉴权用**沙箱 token**（账号 token 一律 401 `12801`）、走浏览器身份 UA/Origin、跑完必须收尾（单号活跃会话上限 10 条，漏收尾攒满就再也建不出会话）。模型钉 `deepseek-v4.1-flash`（国际版 x0.00，打卡不扣积分）；当日成功一次后不再重复建会话。国内版零调用 |
| **首启自动生成配置** | 目录下无 `config.json` 时自动生成推荐配置（含 `crypto/rand` 随机 `api_key`），双击即开 |
| **升级自动补齐新配置项** | 启动时若 `config.json` 缺当前版本才有的键（例：`pool.quota_scan_enabled`），按默认值补写进文件并在日志点名补了哪些——缺键在运行时本来就是默认值（`Load` 先铺默认再解析），补写只为让升级后的开关在文件里看得见（issue #341）。**只加缺的键**：已有值（`UseNumber` 保原字面量）与手写未知键一个字节不动，写盘走原子替换并留 `config.json.bak`；什么都不缺时不重写文件 |
| **粘性会话内容回退** | 客户端不发 `conversation_id` 时，用 `system + 首条 user` 哈希派生会话键（`d-` 前缀），通用 OpenAI 客户端也能享受粘性 |
| **余额后台刷新** | `schedule.balance_refresh_minutes`（默认 5）周期查余额并更新池，积分冷却（余额耗尽）账号余额恢复自动解冻 |
| **模型降级路由（6004）** | `pool.model_fallback`：`{"deepseek-v4.1-flash":"deepseek-v4-flash"}`。上游 `6004`「该模型使用量超限」是**模型级**限流（实测见过 8 小时窗口），此时账号健康、等价模型可用——配了表就**同账号改道等价模型**继续服务。仅 `6004` 触发（`11102`/`11101`/普通 429/5xx 不降级）；冷却仍记在原模型名下（记成等价模型会把好的也冷却，降级白做）；不写持久状态，到期自动回原模型；全池该模型冷却（选号返回空）时也先试降级再报 503。缺省空 = 不降级。**例外**：`deepseek-v4.1-flash → deepseek-v4-flash` 这一对多一道门（issue #306）——v4.1 的免费窗口按账号 24h 各算各的，只有**本域账号全部处于该模型的 6004 冷却**时才允许改道付费模型，否则继续换号（一个号用完不等于全池用完，提前降级会把别的号还留着的额度作废）。这道门**只**认这一对，不推广到其它链；面板「本地限流」页的降级链（`pool.model_limits` 的 degrade）**不**受它管——那条链是运维写下的显式意图，本地配额超限就地降级，与上游有没有 6004 无关。面板在限流提示里标注「⤳ 已路由至 <等价模型>」，否则用户看到「v4.1 限流」会以为服务断了。另附 `POST /panel/api/accounts/{uid}/model_toggle`：**手动**关闭某 (账号, 模型) 组合（永久语义、仅手动解，且优先于一切自动冷却——否则「我关了它，一次自动恢复又开了」） |
| **余额趋势视图** | `internal/balance` 每 30 分钟在余额刷新之后顺手记一个水位（不额外打上游，按账号节流），落盘 `data/balance_history.json`（近 30 天原始点 + 365 天日粒度，点数超 20 万自动折叠）。面板「余额趋势」：多账号水位折线（cn/global 分域，两域积分不同源、不做跨域总计）、每日变化柱状图（不完整日淡化）、按账号明细（当前 / 最低 / 最高 / 净变化 / 今日消耗 / 今日到账 / 本月消耗 / 本月到账 / 采样点数）。**消耗与到账是下界估计**：按相邻采样差值分正负累加，30 分钟间隔远粗于真实事件密度（实测 6 小时 2127 次请求 vs 14 个采样点），同一窗口内的消耗与到账会被合并成净差，UI 显式标注、不做成精确值的样子。折叠点随点保存当日首值 / 消耗 / 到账，否则历史日这三项会静默归零（不报错、无空值，只是给出错的 0） |
| **补领清扫** | `schedule.task_sweep_enabled`（默认开）/ `task_sweep_minutes`（默认 15）：周期 accept 待接受的、claim 已达标未领的（不跑行为链路），兜住新号自动跑当时未达标与 `autoActions` 白名单外的任务 |
| **保留积分** | `pool.reserve_credits`（缺省 10）设最低余额：余额**已知**且低于该值的账号停止接单，面板账号行显示「保留积分」标记，避免余额被用到 0 触发上游提醒短信；仍留在池中照常签到/猫猫旅行，充值后自动恢复。`0` = 关闭。另可配 `pool.reserve_credits_soft`（缺省 0 = 关闭）：跌破**软线**只停新会话，已绑定的会话继续烧到 `reserve_credits` 才换号——上游前缀缓存按账号算，会话在临界点被换号要整段重算。配了 `pool.reserve_credits_by_uid` 的号不受软线约束（`0` = 允许烧到 0 的「清仓号」） |
| **客户端接入页** | 面板「客户端接入」按客户端生成可粘贴配置（Claude Code / Codex / Chatbox 等，见 `internal/agentcfg`）：服务端只渲染文本、不写盘，密钥从当前生效配置取，响应 `Cache-Control: no-store`；地址留空时按请求 `Host` / `X-Forwarded-*` 推导，反代部署可直接用 |
| **伪流式（可选）** | `server.pseudo_stream`（默认 false，改动需重启）：流式请求先把上游完整聚合，成功后再合成 SSE。流内断流/空完成时客户端只收到注释帧，可以无损换号；代价是首个内容帧要等整段生成完成（配合 `server.head_keepalive` 保活）。关掉时行为与普通透传逐字一致 |
| **每账号每日积分预算** | `pool.daily_credit_limit`（默认 0 = 关闭）：单账号当日累计实扣 `usage.credit`（跨模型求和，北京时间 0 点切日）到线后不再被选号，粘性会话解绑后走普通轮换，次日自动恢复。与 `budget.daily_credit_limit`（整池闸）分工：这是单账号闸，两者都开时谁先到顶谁生效。面板账号行显示「今日额度已满」并可在积分悬浮里看到「已用/上限」；`/status` 透出 `daily_credit_spent` / `daily_credit_limit` / `daily_credit_capped`。计数落 `state.json` 且只恢复当天，重启不归零 |
| **账号级出站节拍** | `pool.min_dispatch_interval`（默认 `0` = 关闭）+ `min_dispatch_jitter`：同一账号两次出站至少隔一个间隔，再叠加随机抖动，避免固定节拍被上游风控识别为脚本。`dispatch_max_wait`（默认 `2s`）限制单次排队时长，超了直接出站——只整形、不新增失败路径；挂在 `upstream.Client.do()` 上，覆盖全部账号感知出站点，热生效 |
| **用量页积分历史** | 用量视图新增「积分与 token 按小时」表：每小时列出请求数 / prompt / completion / 合计 token / **扣费积分** / 兑换率（1 积分换多少 token，倒序，最近一小时在最上面），卡片另给窗口内积分合计与兑换率。积分取上游末帧 `usage.credit`，**未观测到的请求不计**（「没测到」≠「没花钱」）；小时桶保留最近 72 小时、日桶保留最近 400 天（同比口径），超期逐出；另给窗口内**总积分**卡片（`usage.credit` 求和，无样本时显示 —） |
| **模型能力透出** | `/v1/models` 附带 `context_length` / `max_output_tokens` / 工具·视觉·思考能力标记 / 积分倍率等上游真实字段，并声明 `reasoning_supported_efforts` / `reasoning_default_effort`：默认档按 `thinking.*` 策略写成网关**实际生效档**（策略关闭时忠于上游），`can_disable_thinking` 的模型在档位表里追加 `off`，目录只给固定档的模型声明为单档 |
| **models.dev 形状能力声明** | 上一条之外，`/v1/models` 每条再**追加**一组 models.dev 词表字段，给只认这套词的客户端（magpie 等）读：`modalities`（`input` 按 `supports_images` 给 `["text"]` 或 `["text","image"]`；`output` 对话模型恒 `["text"]`、出图模型 `["image"]`）、`limit`（`context`/`output` 直接搬同一轮的 `context_length`/`max_output_tokens`，缺哪个省哪个，**不拿 1M/131072 兜底**）、`tool_call`、`reasoning`、`reasoning_options`（档位取 `reasoning_supported_efforts` 去掉 `off`；有 `off` 或 `can_disable_thinking` 时补 `{"type":"toggle"}`）。**纯追加**：既有键一个字节都不改（`cn:` 前缀、`object`、`created`、`owned_by` 照旧），无数据源的字段（`cost`/`attachment`/`structured_output`/`knowledge`/`release_date`）一律不写——客户端按「字段在不在」判能力，编造比缺失更糟。另加 `supported_reasoning_levels`（`[{"effort":"low"},…]`）：**这是本组里唯一不属于 models.dev 词表的键**，因为 magpie 解析厂商列表时只认它（`internal/catalog/live.go:704` 的 `liveModel.Levels`），「关闭思考」按其 `EffortRank` 写成 `none` 而不是 `off`，出图与无档位模型整键不写。不认这些键的客户端按 JSON 惯例忽略。面板自己的 `/panel/api/models` 不受影响，仍是网关形状 |
| **Codex 原生模型目录（issue #406）** | `GET /codex/models`（Bearer，同 `api_key`）：返回 Codex 的 `ModelsResponse` 形状 `{"models":[...]}`，供 Codex 桌面端 `model_catalog_url` 直接拉取（Codex 拒绝重定向、且不是 `/v1/models` 的 `{"object":"list","data":[...]}` 形状）。每条由同一份 `modelList()` 投影：`slug` 保留 `cn:` / `global:` 前缀，隐藏/白名单/整体不可用模型已在那层过滤，出图与视频条目剔除；`context_window` 只在有 `context_length` 时写，`input_modalities` 只看 `supports_images`，思考档位取 `reasoning_supported_efforts`（`off` 折成 Codex 的 `none`）。`client_version` 查询参数只做档位兼容：缺省或 `< 0.138.0` 时过滤到各版本通用的 `none/minimal/low/medium/high/xhigh`，否则保留自定义档（如 `max`）。按 `rust-v0.140.0`~`rust-v0.162.1` 的 `ModelInfo` 带齐必填字段（`shell_type: shell_command`、`support_verbosity: false`、`truncation_policy`、`base_instructions` 及旧版要求的 `supports_reasoning_summaries` / `supports_parallel_tool_calls`）；不声明 `web_search` / `apply_patch` 等服务端工具，也不编造上下文。`/v1/models` 与 `/v1/responses` 不受影响 |
| **安全加固** | 常量时间密钥比较（`internal/httpauth`）、CSP 与安全响应头、UID 白名单防路径穿越、前端属性转义修复；面板口令与 api_key 分离（PBKDF2 信封 + IP 登录限速 + 已验证 token 内存缓存，见核心能力表） |
| **入站请求体上限（OOM 护栏）** | `server.max_payload_bytes`（默认 8 MiB，允许 8–512 MiB）：读体是 `io.ReadAll` 无界的，一次几百 MB 的上传就能把网关连同伴生面板一起 OOM。超限**先排空有限字节再回** `413 payload_too_large`（不排空则 net/http 关连接，客户端只看到 connection reset）；OpenAI / Anthropic 两种入口各回各自形状。上限刻意远高于真实会话（多图长会话实测几 MB 量级），**不做大请求预拦截**——8 MiB 那种紧上限曾因多图长会话被移除 |
| **11140 风控连坐保护** | 11140 的两种形态都认（英文 `request illegal` / 中文「账号存在异常行为，已被限制使用」与 `unusual activity`；**code + 文案必须同时成立**，否则会把同 code 的模型级限流误判成账号终态）。命中**就地停手、不换号**——原来的「禁用该号 + 立刻换下一个」会让一个请求顺着轮转把整池账号逐个送进风控；同一 15 分钟窗内 ≥2 个不同账号被限制 → 全池暂停派发 `upstream.restriction_hold_seconds`（默认 1800s；0 = 只停手不暂停），期间 `503 account_restricted_hold` + `Retry-After` |
| **领养前置修复** | 上游 `travelAdopt` 缺 report 前置导致领养恒失败于 `first_buddy task not completed yet`；本分支修正后实测 +300 到账（3/3 账号） |
| **原生工具调用标记还原** | 上游（DeepSeek 系）的工具调用原生语法是带全角竖线的标记文本，**仅在请求声明了 `tools` 时**才被上游解析成结构化 `tool_calls`。实测 `tools` 声明在中转环节（Responses → chat/completions 等）丢失是常态，此时模型仍想调工具，标记就以纯文本落进 `content`——Codex 这类只执行结构化 `function_call` 的客户端会把它当普通正文写进会话历史，回合直接结束、工具一次都没跑。网关在出站响应里识别并还原成 `tool_calls`（流式与非流式都覆盖，见下文） |
| **首包后卡死重开** | 上游回了 200、正文却迟迟不来（空闲超时 / 链路中断）时，此前只能给客户端一帧 `empty upstream stream` 收尾——大上下文 TTFB 本就要几秒，一次抖动就让整轮对话失败。现在只要**正文还没开始**（只写过注释帧/role 帧），网关就同号重开一次、接着往同一条响应里写；同号是为了保住前缀缓存（同号命中 97–99%、换号 0–12%）。重开一次仍卡死才补兜底收尾（error 帧 + `[DONE]`），并记 `502 upstream_parse`。正文一旦写出就不再重开——重复输出比失败更糟。开关 `server.head_keepalive` 保持默认 1.5s 时，这段等待对客户端是可见的注释帧，不是静默 |
| **零输出守卫** | 上游「收下请求却零输出」（HTTP 200 + `finish_reason=length` + 正文/思考/工具全空，典型成因：输入越过模型**真实**窗口，声明的 `context_length` 被虚报）此前被当成一次成功：客户端拿到空正文，网关零日志零计数，下一次照旧挑同一个号撞同一面墙。现在流式在**写出第一个字节之前**判出来（首帧否决窗口延长到首个**可见输出**帧，role 帧不提交响应头）→ 换号重发一次，客户端完全无痕；非流式在聚合体上判定，同样重发一次。全池都撞则如实回 `502 zero_output_length` + 可行动 hint（缩短输入 / 调大 `max_tokens`），**不罚账号、不冷却**（这是请求形态问题，不是账号健康问题） |
| **整体不可用模型提升** | 11102「该后端无此模型」原是逐账号负缓存：模型整体下架时每个号都要白撞一次，期间 `/v1/models` 照旧列出它。现在同一 realm 有 **≥2 个不同账号**都被上游明确回 11102 → 记为整体不可用（**只凭上游阳性证据，绝不从「远端目录里没有」反推**；11158「号型不允许」是账号权限差异，不参与提升）→ `/v1/models` 不再列出、点名调用在打上游之前 `400 model_unavailable` 指去换模型；面板「整体不可用模型」单列一张表（与「模型锁池」分清：那是限流等就有，这是等不到），给命中账号数 / 复检时刻 / 上游原话 + 逐条与一键恢复（恢复同时清掉各号的 11102 负缓存，否则「恢复了但请求永远挑不到号」）。24h 自动复检，随 `state.json` 持久化 |
| **账号备份 / 迁移（导出导入已落地，加密快照待做）** | 面板「添加账号 → 备份 / 迁移」：导出为自包含快照（凭据原文 + 备注 + realm + 企业 id + device token），支持**逐个勾选**子集；可选口令加密，**加密在浏览器侧完成**（PBKDF2-SHA256 200k + AES-GCM），口令与明文都不经过网关落盘与日志。导入两种模式取**白名单**（未知值一律 400，不静默回落）：`merge` **只增加**——池中已有的 uid 一个字节都不写（从别人的老备份导入不会用陈旧 token 打断本机活跃号）；`replace` 覆盖/新增，但**快照外的账号一律保留**（刻意不提供「整体替换」，删凭证不可逆）。判重三层：池内 uid → 文件内重复 uid → 规范化（trim + 小写）后重复。备份**不含**本机配置、模型黑名单、保留积分阈值、排程与告警设置，导出文件里用 `note` 写清这条。**加密备份仍未实现**（PBKDF2 目前只用于面板口令哈希（`internal/auth/panelauth.go`），AES-GCM 只用于账号凭证落盘信封（`internal/auth/wbencrypted.go`）；浏览器侧加密快照还是设计稿）。**已落地的版本**：面板「账号池 → 导出账号」= `POST /panel/api/accounts/export`，输出明文 JSON `{"accounts":[…]}`（凭据原文 + nickname/domain/realm/enterprise_id/expires_at + group/remark，**不含**暂停/禁用这类运行态），`?uids=a,b` 只导子集、`?format=zip` 打成一号一 JSON 加 `_manifest.tsv`；与导入同形，导出的文件直接喂回 `POST /panel/api/import/cockpit` 就能搬到另一台。导入收 JSON 或 ZIP（内存解包）、`selectedIndexes` 逐个勾选、`duplicatePolicy=replace|skip`，落盘前在 `auth_dir` 同级留批次备份，`GET /panel/api/accounts/transfer/backups` 列出、`POST /panel/api/accounts/transfer/rollback` 按 `backup_id` 整批还原（冷却剩余时间与熔断计数不还原）；仍没有口令加密，也没有浏览器侧 PBKDF2/AES-GCM（issue #287 的加密部分照上面那行做设计）。要加密快照或子集导出仍按上面那行做设计；眼下迁移账号按实际 `auth_dir` 与 `state_file` 目录搬迁（传统部署仍是 `auths/` + `data/`；Windows 桌面默认在 %APPDATA%\workbuddy2api），见「账号管理」与「凭据管理（auths）」两节
| **生图 / 改图端点** | `POST /v1/images/generations`、`POST /v1/images/edits`：目录里的 image 模型单列进 `/v1/models`（`image_generation=true`），上游 `/v2/images/generations`、`/v2/images/edits` 透传；`image` 支持公网 URL / `data:` URL / multipart；回执原样透传（含 `usage.credit`），不转存字节 |
| **出视频端点** | `POST /v1/videos/generations`（上游 `/v2/videos/generations` 提交 → `/v2/videos/tasks` 轮询 → 透出签名直链）+ `GET /v1/videos/{task_id}` + `POST /v1/videos/tasks`。缺省异步秒回 `task_id`（实测 minimax 4s ≈124s、kling 4s ≈473s 出片，所以缺省不等），`wait=true` 才阻塞到出片；任务→账号台账进程内保存，带「已记账」标记与用量快照——重复查询既不重复记账、也不丢 `usage`（上游只回一次） |
| **生 3D 端点（默认关闭）** | `POST /v1/3d/generations`、`POST /v1/3d/tasks`、`GET /v1/3d/{job_id}`（上游 `agenttool/v1/tcproxy`，TC3 签名）。凭证默认**自动签发**（`features.three_d_auto_token`，默认 true：账号 access token → 官方 `/v2/api-keys` 换 `ck_t_`，按账号缓存、拒绝自动重签；协议自官方客户端 5.9.3 提取并于 2026-11-14 真机验证），`features.three_d_temp_tokens` 作手工覆盖，开关默认关闭（`features.three_d_enabled`）；缺凭证回 503、关着回 403，都不打上游。任务→账号台账与视频同构（`wait` 最长 600s、有界探测自愈、记账只一次、用量快照）。**已做真实上游联通验证**（提交/DONE/计费/下载全链路） |
| **水印裁切（可选）** | `POST /v1/images/strip-watermark` + MCP 工具 `strip_watermark`：把成品图底部的整条纯白留白裁掉，右下角「AI生成」水印随之消失（实测水印 111×51px、贴边 10px；白底上像素级不可见）。默认关闭（`features.watermark_strip_enabled`），纯 stdlib 实现（`internal/media`，逐行标准差找内容/留白分界），只做裁剪不做 inpainting，留白不足回 422 并给实测数字；图片地址限上游产物域，避免 SSRF |
| **MCP 端点** | `POST /mcp`：JSON-RPC 2.0 纯 POST 形态（无 SSE、无 session），`initialize` / `ping` / `tools/list` / `tools/call` 齐全，工具 `list_generation_models`、`generate_image`、`edit_image`、`generate_video`、`get_video_task`（另有条件出现的 `generate_3d` / `get_3d_task` / `strip_watermark`，随各自开关）。工具调用复用网关自己的 HTTP handler，换号/错误策略/记账/请求日志与 REST 同一路径 |
| **6020/6021 排队请求内等待** | 上游 6020 给出 `retry_after` 时，先在原账号按该口径等待一轮再试（上限 `features.busy_wait_seconds`，默认 60 秒，最大 600；负数关闭等待）。等待不算换号、不罚账号，客户端取消立即停。仍排队回 429 + `Retry-After`；首帧保活已提交时以 `rate_limit_error` SSE 帧返回并带 `retry_after`。设 `features.busy_retry=false` 可恢复立即交回客户端的旧行为 |
| **预告式收尾救援（可关）** | 模型把话停在半句上（「……：」或「我将…」）却回 `finish_reason=stop` 时，网关补发一次续写，把剩余内容接上去（issue #245 的长会话断写）；`toolonly` 安全续写则在工具结果后只写短句就停时尝试补出一次 `tool_calls`。代价是每救一次就多打一次上游、重付一遍整段 prompt；这两条救援往对话里追加的是 **role=user** 的合成指令，使用中性文案不暴露项目或网关名称。面板概况卡片显示**今日救援次数**；设 `features.narration_enabled=false` / `features.toolonly_enabled=false` 可分别整条关掉（均热生效，关后行为回到「模型说停就停」）；声明了 `SendToUser` 显式外发工具的 Agent 会话会自动豁免 `narration`、`toolonly` 与仅思考静默兜底。调试「为什么没救」用 `WB2API_RESCUE_TRACE=1`（只记枚举码，见 `references/rescue-gate-matrix.md`） |
| **嵌入端点（实验）** | `POST /v1/embeddings`：OpenAI 兼容嵌入，默认关闭（`features.embeddings_enabled`）。上游 `POST /v2/embeddings` 与对话是两套注册表，实测只有 `bge-m3`（1024 维）；`11351` 映射成 404 `model_not_found`，回程补 `object`/`index`，条数不符 502。关闭时回 403 `embeddings_disabled`。单条 `input` 上限约 8192 token（bge-m3 `max_position_embeddings`）：超了上游回 11353/TEI 413，本端回 400 `input_too_large` 且不换号；只限单条，没有单独的条数/总量上限（仍受 8 MiB 请求体上限约束），别按字符数截断 |
| **补签卡每轮上限** | `schedule.makeup_cards_per_round`（默认 `0` = 不限，保持既有行为）。补签会改账号历史，保守部署设 `1` 即每轮只补一张，剩余漏签下一轮继续；面板保存后热生效 |
### 本仓（justin0406 fork）新增

| 能力 | 说明 |
|---|---|
| **剩余配额预测降权** | `internal/predict`：6004 撞线历史反推 (账号, 模型) 的 24h 预算，选号按剩余占比降权（移植 niyouqianma 血脉，与基座的窗口探针/墙钟冷却/用量聚合拼成完整预测体系）。`features.remaining_priority_enabled` 默认关，热生效；事件簿 `predict-events.json` 随数据目录持久化 |
| **主备入口自动切换** | `internal/upstream/hosts.go`：连接层失败按 host 标记 5 分钟，chatBase/billingBase 自动改走备源（CN 缺省 = 官方 NetworkFailover 的 copilot.tencent.com）；`upstream.httpdns_url` 可选 HTTPDNS 兜底直拨（借鉴 yreidev 血脉）。另加 `cn.billing_fallback`（默认空 = 关）：CN billing 主域回 **401 + session 失效** 时依次换同族官方域重试（凭证会发到备用主机，所以不替运维默认打开）；显式 `cn.billing_base` 时强制清空候选 |
| **面板口令分离** | `-set-panel-password` 交互式写 PBKDF2 信封（stdlib `crypto/pbkdf2`，修正 Python 血脉无盐 SHA-256 的不足）；IP 滑窗限速 + 已验证 token 内存摘要缓存 |
| **OpenWrt ipk 发布** | `scripts/pack_ipk.py`（纯 Python ar/tar，BSD/GNU ar 兼容）出 unified ipk，procd 托管 + conffiles 保护配置；release 附 sha256sums.txt |
| **一键部署** | `scripts/quick-deploy.sh`：Docker compose 一键起（卷路径与仓内真实 compose 对齐），公网模式内置面板口令/TLS 提醒 |
| **响应身份还原** | `internal/upstream/identity_restore.go`：出站把品牌词改成 `DeepSeekRuntime`（`sanitize_brand_scope`），回包/思考里的这个名字再还原成 `DeepSeek Harness`，让客户端看到的身份与出站改写严格互逆。流式按字节分片还原（规则跨帧也不会漏字），URL/域名/文件路径/代码标识符里的同名字串不动。`features.response_identity_restore` 默认关，热生效 |

## 安全与合规

- **非官方网关**：使用腾讯 CodeBuddy / WorkBuddy 账号作为上游，官方不提供 OpenAI 形态的开放 API。**仅限本人授权账号、本机 / 私有环境测试**；不要使用主账号，不要共享账号，不要用于商业转售。
- **账号风险自担**：因使用非官方客户端造成的风控、限流或封禁，由使用者自行承担（上游自 2026-10-23 起持续收紧识别）。
- **凭证不出本机**：运行时读取的账号凭证只保存在本机 `auths/` 目录，落盘走 AES-256-GCM 信封；本仓无任何凭证上报/遥测端点。若怀疑泄漏：立即关闭公网暴露 → 联系官方吊销全部 OAuth/设备授权 → 确认旧 token 返回 401 后再重新授权。
- **公开部署三件套**：改掉默认 `api_key`、`-set-panel-password` 设面板口令、前置 TLS 反代。
