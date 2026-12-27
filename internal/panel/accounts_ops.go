// accounts_ops.go 账号运维动作（禁用/暂停/恢复/分组/备注/签到/余额/移除/模型开关/解禁）（WB-C-20 自 panel.go 拆出，逻辑未改）。
package panel

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// ---------------------------------------------------------------------------
// 账号运维
// ---------------------------------------------------------------------------

// accountRevive 手动复活：清禁用 + 冷却 + 熔断（运维口径无条件恢复）。
func (p *Panel) accountRevive(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if _, ok := p.cfg.Pool.Status(uid); !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	p.cfg.Pool.Revive(uid)
	log.Printf("panel: revive uid=%s（人工清除禁用/冷却/熔断）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountClearCooldown 清账号级冷却（含软退避计数与模型级独立冷却）。
//
// 与 revive 的分界见 pool.ClearCooldown 注释：这里不动 disabled / paused / 熔断 /
// 降权——号若仍被禁用，清完冷却照样不可用。响应里的 cleared 让前端能区分「已清除」
// 与「本来就没冷却」，比统一回「成功」诚实。
func (p *Panel) accountClearCooldown(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	exists, cleared := p.cfg.Pool.ClearCooldown(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if cleared {
		log.Printf("panel: clear_cooldown uid=%s（人工清除账号级/模型级冷却）", uid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared})
}

// accountClearModelCooldowns 只清模型级独立冷却（6004 限流 / 11102 负缓存）。
// 用于「账号本身健康，只是某个模型被判了很远的墙钟」——清账号级会是过度操作。
func (p *Panel) accountClearModelCooldowns(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	exists, n := p.cfg.Pool.ClearModelCooldowns(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if n > 0 {
		log.Printf("panel: clear_model_cooldowns uid=%s（清掉 %d 条模型级冷却）", uid, n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": n})
}

// accountNoCooldown 开关该账号的「豁免软冷却」。
//
// 请求体 {"on": true|false}。打开时顺手清掉已生效的软冷却（语义见 pool.SetNoCooldown）：
// 「开了还是要等」会让运维以为开关没生效。
func (p *Panel) accountNoCooldown(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	var req struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: 需要 {\"on\": true|false}")
		return
	}
	exists, cleared := p.cfg.Pool.SetNoCooldown(uid, req.On)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: no_cooldown uid=%s on=%v cleared=%v", uid, req.On, cleared)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "no_cooldown": req.On, "cleared": cleared})
}

// accountDisable 人工禁用（不再参与选号，需面板 revive 或重登恢复）。
func (p *Panel) accountDisable(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if _, ok := p.cfg.Pool.Status(uid); !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	// reason 可选：面板人工禁用默认记「管理员操作」，但允许调用方指定真实原因
	// （例：补录历史禁用、脚本按上游判定结果禁用）。不带则沿用默认文案。
	reason := "面板手动禁用（管理员操作）"
	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = decodeJSONBody(w, r, panelJSONBodyMax, &req) // 空 body/非法 JSON 不算错：保持默认
	}
	if v := strings.TrimSpace(req.Reason); v != "" {
		reason = v
	}
	p.cfg.Pool.Disable(uid, reason)
	log.Printf("panel: disable uid=%s（人工禁用）reason=%s", uid, reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountPause 暂停选号：账号退出选号候选，但**照常参与**签到 / 活跃上报 / 保活 /
// 余额刷新。与 disable 的区别：不写 reason、不清冷却域、不重置计数——账号是「临时
// 让位」而非「判死」，点「恢复选号」即可立刻回到池子（无需重登或解冻）。
// （吸收上游 fd835df）
func (p *Panel) accountPause(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if !p.cfg.Pool.Pause(uid) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: pause uid=%s（暂停选号，保号任务照常）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountResume 解除暂停选号（幂等，对未暂停账号为空操作）。
// restrictionRelease 立即解除 11140 风控连坐的域级暂停（人工判断「这一波过去了」）。
// 幂等：没有暂停时返回空 map。回显被解除的域与原本剩余时长，前端据此提示。
func (p *Panel) restrictionRelease(w http.ResponseWriter, r *http.Request) {
	if p.cfg.ReleaseRestriction == nil {
		writeErr(w, http.StatusNotImplemented, "restriction release unavailable")
		return
	}
	released := p.cfg.ReleaseRestriction()
	log.Printf("panel: 手动解除风控连坐暂停 %v", released)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "released": released})
}

func (p *Panel) accountResume(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if !p.cfg.Pool.Resume(uid) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: resume uid=%s（恢复参与选号）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// accountGroup 设置 / 清除账号分组标签（body: {"group":"..."}，空串 = 取消分组）。
// 纯管理维度：不参与选号 / 计费 / 鉴权，只影响面板按组筛选与组内批量操作。
// 返回库里真正落下的值——超长会被池层截断，前端据此回显而不是显示用户输入的原值。
func (p *Panel) accountGroup(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	var req struct {
		Group string `json:"group"`
	}
	if err := decodeJSONBody(w, r, panelJSONBodyMax, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if !p.cfg.Pool.SetGroup(uid, req.Group) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	group := ""
	if st, ok := p.cfg.Pool.Status(uid); ok {
		group = st.Group
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": group})
}

// accountRemark 设置 / 清除账号备注（body: {"remark":"..."}，空串 = 清除）。
// 纯管理维度：落 state.json，跨浏览器保留；与 accountGroup 同形。
func (p *Panel) accountRemark(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	var req struct {
		Remark string `json:"remark"`
	}
	if err := decodeJSONBody(w, r, panelJSONBodyMax, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if !p.cfg.Pool.SetRemark(uid, req.Remark) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	remark := ""
	if st, ok := p.cfg.Pool.Status(uid); ok {
		remark = st.Remark
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "remark": remark})
}

// accountCheckin 单号签到：DailyCheckin + 余额查询解冻（已签到等业务错误不阻塞余额刷新），
// 与 scheduler.RunCheckinNow 的单号语义一致。国际版（global）2026-12-16 起活动已开放
// （每日 25 积分 + 3/7/14 天累计里程碑），不再按 realm 跳过（吸收上游 a81092f / issue #391）。
func (p *Panel) accountCheckin(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	checkinMsg := ""
	checkinDone := false
	// checkin_state 是「这次签到到底发生了什么」的权威答复，四态见 upstream.CheckinState：
	// checked（本次真签到、上游发了积分）/ already（今天早就签过、一个积分都没发）/
	// pending（上游处理中，可稍后重试）/ failed。前端据此出文案与配色——只凭
	// checkin_done 会把 already 和 checked 说成同一句话（同类项目 hub#875 的坑）。
	checkinState := ""
	checkinCredit, checkinCreditKnown := 0, false
	// 企业版无签到体系（上游 400 code 10001「企业账号不支持该操作」）：不发起该调用，
	// 端点退化为「刷新额度」——企业额度走 get-enterprise-user-usage 口径（见 upstream）。
	// 前端对企业号不渲染「签到」按钮；此处是 API 侧防御（外部脚本/旧缓存前端仍可能调用）。
	if !a.SupportsPersonalGrowth() {
		checkinState = "skipped"
		// 静态 API Key 与企业版同列：都没有签到端点可调，但余额照旧刷新（企业口径）。
		if a.IsAPIKey() {
			checkinMsg = "API Key 账号无签到体系（已跳过签到，仅刷新额度）"
		} else {
			checkinMsg = "企业账号无签到体系（已跳过签到，仅刷新额度）"
		}
	} else {
		receipt, err := p.cfg.Upstream.CheckinReceipt(a)
		checkinState = string(receipt.State)
		checkinMsg = receipt.Msg
		if err != nil && checkinMsg == "" {
			checkinMsg = err.Error()
		}
		// 幂等拒绝（already）同样是「今日已签」，标记后按钮显示「已签」。
		if receipt.State == upstream.CheckinChecked || receipt.State == upstream.CheckinAlready {
			p.cfg.Pool.NoteCheckinDone(uid)
			checkinDone = true
		}
		// 积分只取上游这次真实发放的数：already 没发、失败没发，都不能给数字。
		if receipt.State == upstream.CheckinChecked && receipt.CreditKnown {
			checkinCredit, checkinCreditKnown = receipt.Credit, true
		}
	}
	// realm 取账号真值，不写字面量：CN 与国际号走同一条签到链，硬写 "cn" 会让国际号拿到错误回显。
	// （历史：曾有 global 提前返回分支，判据曾依赖它；现已移除。）
	resp := map[string]any{"ok": checkinDone, "realm": a.Realm(), "checkin_done": checkinDone, "checkin_state": checkinState}
	if checkinCreditKnown {
		resp["checkin_credit"] = checkinCredit
	}
	if a.IsEnterprise() {
		resp["enterprise"] = true
	}
	if a.IsAPIKey() {
		resp["api_key"] = true
	}
	if checkinMsg != "" {
		resp["checkin_message"] = checkinMsg
		if !checkinDone {
			resp["checkin_error"] = checkinMsg
		}
	}
	remain, total, expiring, earliestAt, earliestRemaining, buckets, err := p.cfg.Upstream.UserResourceSnapshot(a, p.expiringSoonWindow())
	if err != nil {
		resp["balance_error"] = err.Error()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	p.cfg.Pool.ReenableIfCredits(uid, remain, total)
	p.cfg.Pool.SetCreditsSnapshot(uid, pool.CreditsSnapshot{
		Remain:            remain,
		Total:             total,
		Expiring:          expiring,
		EarliestAt:        earliestAt,
		EarliestRemaining: earliestRemaining,
		ExpiryBuckets:     poolExpiryBuckets(buckets),
	})
	resp["credits"] = remain
	resp["credits_total"] = total
	log.Printf("panel: checkin uid=%s msg=%q credits=%d/%d", uid, checkinMsg, remain, total)
	writeJSON(w, http.StatusOK, resp)
}

// accountBalance 单号余额刷新：更新余额与到期快照，不触碰冷却状态。
func (p *Panel) accountBalance(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	remain, total, expiring, earliestAt, earliestRemaining, buckets, err := p.cfg.Upstream.UserResourceSnapshot(a, p.expiringSoonWindow())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "user resource: "+err.Error())
		return
	}
	p.cfg.Pool.SetCreditsSnapshot(uid, pool.CreditsSnapshot{
		Remain:            remain,
		Total:             total,
		Expiring:          expiring,
		EarliestAt:        earliestAt,
		EarliestRemaining: earliestRemaining,
		ExpiryBuckets:     poolExpiryBuckets(buckets),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "credits": remain, "credits_total": total})
}

// accountRemove 移除账号：先出池（立即落盘 state），再删 auth 文件。
func (p *Panel) accountRemove(w http.ResponseWriter, r *http.Request) {
	// 高危端点：口令模式下二次校验（不走已验证 token 缓存）。
	if !p.requirePanelPassword(w, r) {
		return
	}
	p.proxyAccountMu.Lock()
	defer p.proxyAccountMu.Unlock()
	// 与目录热重载串行化（issue #199 风险 3）：重载正在对齐池时插入一次移除，
	// 可能出现「重载刚按扫描结果 upsert 回来、这边又删掉」的交错，两边都以为
	// 自己是对的。锁序固定为 proxyAccountMu → reloadMu → pool.mu：全仓只有本函数
	// 同时持有前两个（proxies.go 那两处只取 proxyAccountMu），不存在反向路径。
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	uid := r.PathValue("uid")
	if p.cfg.Pool.AuthByUID(uid) == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if p.cfg.ProxyPool != nil {
		if err := p.cfg.ProxyPool.Unbind(uid); err != nil {
			writeErr(w, http.StatusInternalServerError, "save account proxy binding failed")
			return
		}
	}
	a := p.cfg.Pool.Remove(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	// 账号删除时清掉它对应的内存推送设备令牌（社区口径：随账号清理，防残留串号）。
	if p.cfg.Upstream != nil {
		p.cfg.Upstream.ClearPushedDeviceToken(uid)
	}
	fileMsg := ""
	if a.FilePath != "" {
		if err := os.Remove(a.FilePath); err != nil && !os.IsNotExist(err) {
			fileMsg = err.Error()
		}
	}
	if fileMsg != "" {
		log.Printf("panel: remove uid=%s（auth 文件删除失败: %s）", uid, fileMsg)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file_error": fileMsg})
		return
	}
	log.Printf("panel: remove uid=%s（已出池并删除凭证文件）", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// modelToggle 手动开关某 (账号, 模型) 组合。
//
// 语义：这是**人工意图**（永久），与 modelCooldowns（上游触发、临时、过期自动删）
// 正交。手动关掉的组合自动机制不能恢复 —— 见 internal/pool/toggle.go 的说明。
//
// model 接受带前缀形式（cn:gpt-4）也接受裸名；入库前统一剥前缀，与出站口径一致
// （上游只认裸名，且带前缀存会在模型改名/换域时对不上）。
func (p *Panel) modelToggle(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if _, ok := p.cfg.Pool.Status(uid); !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	var req struct {
		Model string `json:"model"`
		Off   bool   `json:"off"`
		Note  string `json:"note"`
	}
	if err := decodeJSONBody(w, r, panelJSONBodyMax, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json: "+err.Error())
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		writeErr(w, http.StatusBadRequest, "model is required")
		return
	}
	// 剥 realm 前缀（与出站口径一致：上游只认裸名）
	if i := strings.Index(model, ":"); i >= 0 {
		model = model[i+1:]
	}
	if req.Off {
		if !p.cfg.Pool.SetModelOff(uid, model, req.Note) {
			writeErr(w, http.StatusBadRequest, "set model off failed")
			return
		}
	} else {
		p.cfg.Pool.SetModelOn(uid, model)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": uid, "model": model, "off": req.Off,
		"list": p.cfg.Pool.ModelOffOf(uid),
	})
}

// modelFallbackSnapshot 返回当前降级路由表（nil 安全）。
// 走回调而非持有 map：live 快照会随面板保存配置替换，持有旧 map 会读到过期表。
func (p *Panel) modelFallbackSnapshot() map[string]string {
	if p.cfg.ModelFallback == nil {
		return nil
	}
	return p.cfg.ModelFallback()
}

// accountProbeBan 探测被封禁账号在上游是否已解封（**只读**，不改池状态）。
//
// 为什么需要（用户需求）：账号被 11140「账号存在异常行为」判死后，唯一的确认方式
// 是反复 revive —— 但每次 revive 都会让账号重新参与选号、立刻再撞 11140，
// 反复触发可能加重上游风控判定。需要一个「不惊动它」的问法。
//
// 用什么探：UserResource（余额查询）是最轻的只读端点，且 11140 会在这里原样返回
// （上游 auth/auth_forbidden 在 billing 侧同样生效）。不用 chat —— 那会占在途、
// 记连败、可能被计入风控。
//
// 判据：
//   - 200            → 已解封（可以 revive 了）
//   - 11140/封禁类   → 仍被封（继续等）
//   - 401/session    → 不是封禁问题，是登录失效（该重登）
//   - 其它           → 无结论（网络/限流等，稍后再试）
//
// 不写任何池状态：探测是观测行为，不该改变账号的可用性判断 —— 否则运维点一下
// 探活就把号放回池子，等于变相 revive。
func (p *Panel) accountProbeBan(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	st, ok := p.cfg.Pool.Status(uid)
	if !ok {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account credentials not found")
		return
	}
	resp := map[string]any{
		"ok":           true,
		"uid":          uid,
		"nickname":     st.Nickname,
		"was_disabled": st.Disabled,
		"was_reason":   st.DisabledReason,
		"probed_at":    time.Now().Format(time.RFC3339),
	}
	if p.cfg.Upstream == nil {
		resp["verdict"] = "unknown"
		resp["detail"] = "upstream client not configured"
		writeJSON(w, http.StatusOK, resp)
		return
	}
	_, _, err := p.cfg.Upstream.UserResource(a)
	// 302/401 的求证与 chat 路径同一套逻辑（见 server/handler.go 的网关 401 分支）：
	// 网关 401 的响应体是 APISIX 的 HTML 页，**封禁（11140）与登录失效看起来完全一样**，
	// 单看 401 分不出来。refresh 才是权威判词：refresh 成功 = 会话仍活（那 401 就是
	// 风控拦截，含 11140 封禁）；refresh 被明确拒绝 = 登录态真失效。
	// 网关 401 的求证与 chat 路径同一套判据（upstream.VerifySessionByRefresh）：
	// 封禁（11140）与登录失效的响应体都是 APISIX HTML 页，单看 401 分不出来。
	if err != nil && isSessionDeadErr(err) {
		switch p.cfg.Upstream.VerifySessionByRefresh(a) {
		case upstream.VerifyAlive:
			// refresh 已在上游轮换 RT：必须立刻落盘，否则进程在此之后重启，
			// 磁盘上留的是已作废的旧 RT，下一次刷新直接判死（与 server 网关 401
			// 求证路径同一口径）。落盘失败不改变判定结论，但要让运维看见。
			if serr := a.SaveAtomicRetry(); serr != nil {
				log.Printf("ERR: panel: probe_ban uid=%s refresh 成功但落盘失败: %v", uid, serr)
				resp["save_error"] = serr.Error()
			}
			resp["verdict"] = "blocked"
			resp["detail"] = err.Error()
			resp["advice"] = "会话仍有效，但请求被上游风控拦截（可能仍是 11140 封禁）—— 继续观察，勿反复 revive"
			log.Printf("panel: probe_ban uid=%s → 被拦截但会话有效（refresh ok）", uid)
			writeJSON(w, http.StatusOK, resp)
			return
		case upstream.VerifyInconclusive:
			resp["verdict"] = "inconclusive"
			resp["detail"] = err.Error()
			resp["advice"] = "refresh 未给出明确判词（网络/限流等），稍后再试"
			log.Printf("panel: probe_ban uid=%s → 无明确结论", uid)
			writeJSON(w, http.StatusOK, resp)
			return
		}
		// VerifyDead：落到下面的 session_dead 分支。
	}
	switch {
	case err == nil:
		resp["verdict"] = "lifted"
		resp["advice"] = "上游已解封，可以点「解冻」恢复使用"
		log.Printf("panel: probe_ban uid=%s → 已解封", uid)
	case isAccountFaultErr(err):
		resp["verdict"] = "still_banned"
		resp["detail"] = err.Error()
		resp["advice"] = "仍被封禁，继续等待；勿反复 revive（可能加重风控）"
		log.Printf("panel: probe_ban uid=%s → 仍被封", uid)
	case isSessionDeadErr(err):
		resp["verdict"] = "session_dead"
		resp["detail"] = err.Error()
		resp["advice"] = "不是封禁问题，是登录态失效 —— 需重新登录"
		log.Printf("panel: probe_ban uid=%s → 登录失效（非封禁）", uid)
	default:
		resp["verdict"] = "inconclusive"
		resp["detail"] = err.Error()
		resp["advice"] = "无明确结论（网络/限流等），稍后再试"
		log.Printf("panel: probe_ban uid=%s → 无结论: %v", uid, err)
	}
	writeJSON(w, http.StatusOK, resp)
}

// isAccountFaultErr 判断错误是否为账号级封禁/风控（11140 request illegal 等）。
func isAccountFaultErr(err error) bool {
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		return false
	}
	return ue.Kind == upstream.ErrAccountFault
}

// isSessionDeadErr 判断错误是否为登录态失效。
func isSessionDeadErr(err error) bool {
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		return false
	}
	return ue.Kind == upstream.ErrSessionDead
}
