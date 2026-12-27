// routes.go 面板 HTTP 路由表、公开路径与鉴权（WB-C-20 自 panel.go 按节拆出，逻辑未改）。
package panel

import (
	"crypto/sha256"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/httpauth"
)

func (p *Panel) routes() {
	p.mux.HandleFunc("GET /panel/{$}", p.index)
	p.mux.HandleFunc("GET /panel/panel.css", p.panelStyle)
	p.mux.HandleFunc("GET /panel/theme.js", p.themeScript)
	p.mux.HandleFunc("GET /panel/app.js", p.appScript)
	// 拆分后的 ES modules：按 panelScripts 白名单逐条注册（未知路径直接 404）。
	for name := range panelScripts {
		p.mux.HandleFunc("GET /panel/js/"+name, p.moduleScript(name))
	}
	p.mux.HandleFunc("GET /panel/api/overview", p.overview)
	// 账号目录热重载（issue #199）：脚本/编排服务的确定性入口；后台轮询走同一实现。
	p.mux.HandleFunc("POST /panel/api/accounts/reload", p.reloadAccounts)
	p.proxyRoutes()
	p.mux.HandleFunc("GET /panel/api/logs", p.logsHandler)
	// 落盘日志按区间导出（zip）：事故复盘「把最近三天发我」不必 SSH 上去翻文件。
	p.mux.HandleFunc("GET /panel/api/logs/export", p.logsExportHandler)
	p.mux.HandleFunc("GET /panel/api/error_summary", p.errorSummary)
	// 错误汇总「确认」（服务端持久化，见 errorack.go）：单行确认/取消、整表确认都走它。
	p.mux.HandleFunc("POST /panel/api/error_ack", p.errorAck)
	p.mux.HandleFunc("GET /panel/api/request_metrics", p.requestMetrics)
	p.mux.HandleFunc("GET /panel/api/request_logs", p.requestLogs)
	// 清空请求事件归档（issue #160）：日志留存归运营自己管，别只能等定期 prune。
	p.mux.HandleFunc("POST /panel/api/request_logs/clear", p.requestLogsClear)
	p.mux.HandleFunc("GET /panel/api/credit_history", p.creditHistory)
	p.mux.HandleFunc("GET /panel/api/tasks", p.taskHistory)
	p.mux.HandleFunc("GET /panel/api/quotascan", p.quotaScan)
	p.mux.HandleFunc("POST /panel/api/quotascan/run", p.quotaScanRun)
	p.mux.HandleFunc("GET /panel/api/models", p.models)
	// 单模型测试：把一次最小对话钉在指定账号上（issue #334）。旁路观测，不动选号状态。
	p.mux.HandleFunc("POST /panel/api/models/test", p.modelTest)
	// (账号 × 模型) 手动开关：运维显式禁用某账号的某模型（永久语义，仅手动解）。
	// 与上游触发的临时冷却（6004/11102）正交，且手动优先。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/model_toggle", p.modelToggle)
	// 模型规则（面板「模型规则」页）：一批模型的黑/白名单，挂到账号上即刻影响选号。
	// 与 model_toggle 的手动单点开关并存，两者任一命中都会把该 (账号, 模型) 判为不可用。
	p.mux.HandleFunc("GET /panel/api/model_rules", p.modelRules)
	p.mux.HandleFunc("POST /panel/api/model_rules", p.modelRuleSave)
	p.mux.HandleFunc("POST /panel/api/model_rules/delete", p.modelRuleDelete)
	p.mux.HandleFunc("POST /panel/api/model_rules/apply", p.modelRuleApply)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/model_rules", p.accountModelRules)
	// 模型限流映射（面板「模型限流映射」页）：额度策略、命中动作、降级链、导出。
	// 全部转发到 internal/ratelimit 的 tracker，面板不自己算额度。
	p.mux.HandleFunc("GET /panel/api/model_limits", p.modelLimits)
	p.mux.HandleFunc("POST /panel/api/model_limits/policy", p.modelLimitsPolicy)
	p.mux.HandleFunc("POST /panel/api/model_limits/preview", p.modelLimitsPreview)
	p.mux.HandleFunc("POST /panel/api/model_limits/export", p.modelLimitsExport)
	// 封禁账号探活：只读探测上游是否已解封，不 revive、不参与选号。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/probe_ban", p.accountProbeBan)
	p.mux.HandleFunc("POST /panel/api/login/start", p.loginStart)
	p.mux.HandleFunc("GET /panel/api/login/poll", p.loginPoll)
	p.mux.HandleFunc("GET /panel/api/login/regions", p.loginRegions)
	p.mux.HandleFunc("POST /panel/api/import/cockpit", p.importCockpit)
	// 凭证导出改 POST：GET 会被浏览器跨站顶层导航（SameSite=Lax）直接触发下载，
	// 也不再能靠「只读语义」误用。参数仍走 query（前端零改动之外只改方法）。
	p.mux.HandleFunc("POST /panel/api/accounts/export", p.accountsExport)
	// 账号搬运的批次备份 / 回滚：导入前留原件快照，导错了能整批还原（见 import.go 末尾的搬运段）。
	p.mux.HandleFunc("GET /panel/api/accounts/transfer/backups", p.transferBackups)
	p.mux.HandleFunc("POST /panel/api/accounts/transfer/rollback", p.transferRollback)
	p.mux.HandleFunc("POST /panel/api/accounts/add_apikey", p.addAPIKey)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/revive", p.accountRevive)
	// 只清冷却域（不动禁用/暂停/熔断/降权）：与 revive「无条件恢复」是两个粒度。
	// 冷却的误判来源很多（上游把抖动报成 429、6004 墙钟给得很远），此前只能靠
	// pause+resume 或过重的 revive 绕开。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/clear_cooldown", p.accountClearCooldown)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/clear_model_cooldowns", p.accountClearModelCooldowns)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/no_cooldown", p.accountNoCooldown)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/disable", p.accountDisable)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/pause", p.accountPause)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/resume", p.accountResume)
	p.mux.HandleFunc("POST /panel/api/restriction/release", p.restrictionRelease)
	// 账号分组标签（issue #159）：纯管理维度，落 state.json，供面板按组筛选与组内批量。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/group", p.accountGroup)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/remark", p.accountRemark)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/checkin", p.accountCheckin)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/balance", p.accountBalance)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/remove", p.accountRemove)
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/tasks", p.accountTasks)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/accept", p.accountTaskAccept)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/accept_all", p.taskAcceptAll)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/claim", p.accountTaskClaim)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/auto", p.accountTaskAuto)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/tasks/auto_all", p.accountTaskAutoAll)
	p.mux.HandleFunc("POST /panel/api/tasks/scan_all", p.tasksScanAll)
	p.mux.HandleFunc("POST /panel/api/tasks/run_queue", p.tasksRunQueue)
	p.mux.HandleFunc("GET /panel/api/tasks/queue", p.tasksQueueStatus)
	p.mux.HandleFunc("GET /panel/api/tasks/jobs", p.taskJobsHandler)
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/tasks/job", p.taskJobStatus)
	p.mux.HandleFunc("POST /panel/api/checkin_all", p.checkinAll)
	p.mux.HandleFunc("POST /panel/api/travel_all", p.travelAll)
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/travel", p.accountTravel)
	p.mux.HandleFunc("POST /panel/api/activity_all", p.activityAll)
	p.mux.HandleFunc("POST /panel/api/keepalive_all", p.keepaliveAll)
	p.mux.HandleFunc("POST /panel/api/balance_all", p.balanceAll)
	p.mux.HandleFunc("GET /panel/api/packages", p.packages)
	p.mux.HandleFunc("GET /panel/api/balance_history", p.balanceHistory)
	p.mux.HandleFunc("GET /panel/api/school/vouchers", p.schoolVouchers)
	// 运营活动（星巴克等）：批量读进度 + 批量领已达标的奖励。
	// 只做「读 + 领」——任务本身要客户端真实会话，服务端侧伪造不计数（见 docs/campaign-probe.md）。
	p.mux.HandleFunc("GET /panel/api/campaign", p.campaignStatus)
	p.mux.HandleFunc("POST /panel/api/campaign/claim", p.campaignClaim)
	// 实时任务：直接向每个账号查一次任务表并按 TTL 缓存，供看板定时轮询。
	// 与 tasks/jobs（后台作业结果）、tasks/scan_all（手动扫描）互补：那两个都要
	// 有人先动一下，这里不需要。
	p.mux.HandleFunc("GET /panel/api/tasks/live", p.tasksLive)
	p.mux.HandleFunc("GET /panel/api/usage", p.usage)
	p.mux.HandleFunc("POST /panel/api/usage/save", p.usageSave)
	p.mux.HandleFunc("GET /panel/api/model_probes", p.modelProbes)
	// 外部设备令牌（X-Device-Token）内存推送 API（见 device_token.go）。
	p.mux.HandleFunc("GET /panel/api/device_token", p.deviceTokenGet)
	p.mux.HandleFunc("PUT /panel/api/device_token", p.deviceTokenPut)
	p.mux.HandleFunc("DELETE /panel/api/device_token", p.deviceTokenDelete)
	p.mux.HandleFunc("POST /panel/api/device_token/refresh", p.deviceTokenRefresh)
	p.mux.HandleFunc("PUT /panel/api/accounts/{uid}/device_token", p.accountDeviceTokenPut)
	p.mux.HandleFunc("DELETE /panel/api/accounts/{uid}/device_token", p.accountDeviceTokenDelete)
	p.mux.HandleFunc("GET /panel/api/config", p.getConfig)
	// 客户端接入：只生成「路径 + 片段」，不写盘（面板可能在容器里，碰不到客户端机器）。
	p.mux.HandleFunc("GET /panel/api/agent_config", p.agentConfig)
	p.mux.HandleFunc("POST /panel/api/config", p.saveConfig)
	// 模型缓存时间统计（辅助设置会话粘性）：每模型样本统计与建议 TTL。
	p.mux.HandleFunc("GET /panel/api/cache_stats", p.cacheStats)
	p.mux.HandleFunc("POST /panel/api/model_hidden", p.setModelHidden)
	p.mux.HandleFunc("POST /panel/api/model_effort", p.setModelEffort)
	p.mux.HandleFunc("GET /panel/api/update", p.updateStatus)
	p.mux.HandleFunc("POST /panel/api/update/check", p.checkUpdate)
	p.mux.HandleFunc("POST /panel/api/update/install", p.installUpdate)
	// 更新通道探测（issue #198）：分别探版本元数据与资产下载两条路。
	p.mux.HandleFunc("POST /panel/api/update/probe", p.probeUpdate)
}

// publicPanelPaths 免鉴权的精确路径：静态页面与脚本本身不含秘密，其余一律要密钥。
var publicPanelPaths = map[string]struct{}{
	"/panel/":          {},
	"/panel/panel.css": {},
	"/panel/theme.js":  {},
	"/panel/app.js":    {},
}

// init 把拆分后的 js 模块路径登记为免鉴权静态资源（只登记嵌入白名单里的名字）。
func init() {
	for name := range panelScripts {
		publicPanelPaths["/panel/js/"+name] = struct{}{}
	}
}

// ServeHTTP 统一入口：先写安全响应头再分发，保证页面、静态资源、API
// 与 401 错误响应全都带上（API 也可能在浏览器里被直接打开）。
//
// 鉴权在这里默认拒绝，而不是逐条包在路由上：逐条包的话，新增一条路由忘了包
// 就是静默公开；这里的失效方向是「忘了登记白名单 → 401」，看得见。
//
// 凭证两级（本仓新增）：
//   - config 配了 panel.password_hash（PBKDF2 信封）→ 面板认**口令**，失败按
//     IP 计数限速（loginLimiter）——面板口令是人脑凭据，爆破面远大于高熵 key；
//   - 未配置 → 认 api_key 的 Bearer，但**只允许回环直连**（不带任何代理转发头）：
//     面板与 /v1 共用一把 key 时，任何拿到网关 key 的客户端都能开面板并导出凭证，
//     因此反代后面板不再因为「来源是 127.0.0.1」而放行（fail-closed）；
//     逃生开关 WB2A_ALLOW_INSECURE=1 退回旧行为。
//
// 高危端点（导出凭证 / 移除账号 / 改配置 / 装更新 / 导入 / 回滚）在口令模式下还要过一次
// requirePanelPassword（不走已验证缓存，用当前信封重算 PBKDF2）。
func (p *Panel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	// 跨站写闸：浏览器对任何跨站 POST 必带 Origin（fetch/XHR/表单 text/plain 一样）
	// 或 Sec-Fetch-Site: cross-site；拦掉即可挡住「空 api_key 部署」下的 CSRF——
	// 恶意网页用 no-cors POST 也带不上 Authorization，带 key 的部署本就过不了鉴权。
	// 脚本/curl 不带这些头，照常工作。
	if r.Method != http.MethodGet && r.Method != http.MethodHead && crossSiteRequest(r) {
		writeErr(w, http.StatusForbidden, "cross_site_request_blocked")
		return
	}
	if _, ok := publicPanelPaths[r.URL.Path]; !ok {
		// 限速只在口令模式下生效：api_key 是机器生成的高熵凭据，逐条爆破不可行；
		// 且基座面板/客户端在 401 后会原样重试，按 key 计失败会把正常重试也拦住。
		if auth.PanelPasswordConfigured(p.currentPasswordHash()) {
			ip := remoteIP(r)
			if ok, wait := p.login.allow(ip); !ok {
				// 封禁中的请求不再做任何凭证比较：不给爆破方计时/反馈。
				w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
				writeErr(w, http.StatusTooManyRequests, "login_throttled")
				return
			}
			if !p.verifyPanelPassword(bearerOf(r)) {
				p.login.recordFailure(ip)
				writeErr(w, http.StatusUnauthorized, "invalid_api_key")
				return
			}
			p.login.recordSuccess(ip)
		} else {
			// 未配 panel.password_hash：面板与 /v1 共用一把 api_key，等于任何拿到网关
			// key 的客户端都能开面板（导出凭证、移除账号、改配置、装更新）。fail-closed：
			// 这一模式只允许**回环直连**（且不带任何代理转发头），反代后面板不再因为
			// 「来源是 127.0.0.1」而放行。要从公网开面板就配 panel.password_hash
			// （docker run … -set-panel-password）。逃生开关 WB2A_ALLOW_INSECURE=1 退回旧行为。
			if !httpauth.AllowInsecure() && !loopbackDirect(r) {
				writeErr(w, http.StatusForbidden, "panel_loopback_only")
				return
			}
			if !httpauth.VerifyBearer(r, p.apiKey()) {
				// 密钥经 livecfg 快照读取：面板里改了 api_key，下一个请求即用新值。
				writeErr(w, http.StatusUnauthorized, "invalid_api_key")
				return
			}
		}
	}
	p.mux.ServeHTTP(w, r)
}

// loopbackDirect 报告请求是否「回环直连」：TCP 对端是回环地址，且不带任何代理转发头。
//
// 反代（Caddy/Nginx/Cloudflare）把公网请求送到 127.0.0.1 时 RemoteAddr 恒为回环，
// 只看地址等于把公网当本机；带转发头即视为经过代理，一律不算直连。
func loopbackDirect(r *http.Request) bool {
	if httpauth.RequestForwarded(r) {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	ip, perr := netip.ParseAddr(host)
	return perr == nil && ip.IsLoopback()
}

// requirePanelPassword 高危端点的口令二次校验（导出凭证 / 移除账号 / 改配置 / 装更新 / 导入 / 回滚）。
//
// 不走已验证 token 缓存，用**当前**信封重新过一遍 PBKDF2：口令轮换后旧 Bearer 在这些
// 端点上立刻失效。未配置口令时无口令可验，直接放行——那一模式的闸门是「只允许回环
// 直连」（见 ServeHTTP）。
func (p *Panel) requirePanelPassword(w http.ResponseWriter, r *http.Request) bool {
	h := p.currentPasswordHash()
	if !auth.PanelPasswordConfigured(h) {
		return true
	}
	if auth.VerifyPanelPassword(bearerOf(r), h) {
		return true
	}
	writeErr(w, http.StatusForbidden, "panel_password_reconfirm_failed")
	return false
}

// verifyPanelPassword 口令校验 + 已验证 token 的内存缓存。
//
// 为什么缓存：PBKDF2 的意义是让「逐条猜测」变得昂贵，而不是让**每一次**请求都
// 付一次 KDF——面板 5s 轮询 × 210k 轮次会把低功耗设备打满。首验通过后把该
// Bearer 的 SHA-256 摘要记进内存（进程重启即清），后续请求走常量时间摘要比对。
// 爆破者面对的仍是逐猜测的 PBKDF2；能读到进程内存的攻击者已经赢了，不因缓存多输。
func (p *Panel) verifyPanelPassword(token string) bool {
	sum := sha256.Sum256([]byte(token))
	p.verifiedMu.Lock()
	_, ok := p.verified[sum]
	p.verifiedMu.Unlock()
	if ok {
		return true
	}
	if !auth.VerifyPanelPassword(token, p.currentPasswordHash()) {
		return false
	}
	p.verifiedMu.Lock()
	if _, full := p.verified[sum]; !full {
		if len(p.verified) >= panelVerifiedCacheMax {
			p.verified = map[[32]byte]struct{}{} // 换面板口令/换人登录的兜底：超限整体重验
		}
		p.verified[sum] = struct{}{}
	}
	p.verifiedMu.Unlock()
	return true
}

// bearerOf 提取 Bearer 原文（口令模式的 KDF 校验需要原文，不能先摘要）。
func bearerOf(r *http.Request) string {
	tok, _ := httpauth.BearerToken(r)
	return tok
}

// remoteIP 取客户端 IP，用于登录限速分桶。
//
// 信任口径与 server 侧 requestClientIP（logging.go）一致：**直连对端是回环/私网**
// 时才采信 X-Forwarded-For——常规反代（Caddy 同机、Docker 桥接）的 TCP 对端恒为代理，
// XFF 才是真实客户端。Docker Desktop 实测里容器看到的对端恒为 192.168.65.1，不采信
// XFF 的话所有用户共享一个限速桶，一个人试错五次把全家锁在门外（2026-11-29 实锤）。
//
// 取的是 XFF **末段**而不是首段（#P1）：反代（Caddy 默认 append）把真实对端追加在
// 末尾，首段是客户端自己就能填的——每请求换一个假首段即换一个新桶，限速形同虚设。
// 末段由代理写，客户端伪造不了。若前面还有一层可信代理（CDN → Caddy），末段会变成
// 那一层的 IP，所有人共享一个桶：那种部署请把 CDN 的回源 IP 段加白名单或改走回环。
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	if ip, perr := netip.ParseAddr(host); perr == nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if fwd := lastForwardedHop(r); fwd != "" {
			return fwd
		}
	}
	return host
}

// lastForwardedHop 取 X-Forwarded-For 末段（代理追加的真实对端）；没有 XFF 时回落
// X-Real-IP（nginx 风格，单值）。取到的不是合法 IP 就当没有（回落对端地址）。
func lastForwardedHop(r *http.Request) string {
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		xff = r.Header.Get("X-Real-IP")
	} else if i := strings.LastIndexByte(xff, ','); i >= 0 {
		xff = xff[i+1:]
	}
	hop := strings.TrimSpace(xff)
	if hop == "" {
		return ""
	}
	if _, err := netip.ParseAddr(hop); err != nil {
		return ""
	}
	return hop
}

// crossSiteRequest 判定是否浏览器跨站写请求：只认浏览器必带的跨站证据
// （Sec-Fetch-Site / Origin / Referer 与 Host 不符），证据缺失不拦。
//
// Sec-Fetch-Site 存在时以它为准、不再比对 Origin 与 r.Host：浏览器对同源请求必带
// same-origin，而反代改写 Host（nginx 默认 $proxy_host）时 Origin 与 r.Host 天然不等，
// 再比会把正常的同源保存全部 403。
func crossSiteRequest(r *http.Request) bool {
	if fs := r.Header.Get("Sec-Fetch-Site"); fs != "" {
		return fs != "same-origin" && fs != "same-site" && fs != "none"
	}
	if o := r.Header.Get("Origin"); o != "" {
		// sandboxed iframe / file:// 页面会发 "null"：无法与 Host 比对，按跨站处理。
		if o == "null" {
			return true
		}
		if u, err := url.Parse(o); err == nil && u.Host != "" && u.Host != r.Host {
			return true
		}
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		if u, err := url.Parse(ref); err == nil && u.Host != "" && u.Host != r.Host {
			return true
		}
	}
	return false
}

// apiKey 当前生效密钥（Live 优先，回落静态字段）。
func (p *Panel) apiKey() string {
	if p.cfg.Live != nil {
		return p.cfg.Live.Load().APIKey
	}
	return p.cfg.APIKey
}
