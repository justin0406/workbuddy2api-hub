// autotask_exec.go 自动任务执行器、单号/全量入口与 HTTP handler（WB-C-20 自 autotask.go 拆出，逻辑未改）。
package panel

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// accountTaskAuto 一键完成单个任务：执行对应动作 → 回读进度 → 汇报结果。
func (p *Panel) accountTaskAuto(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.accountByUID(w, uid)
	if a == nil {
		return
	}
	if a.IsGlobal() {
		writeErr(w, http.StatusNotImplemented, globalTaskWriteMessage)
		return
	}
	// 无个人成长体系的账号直接拒绝：企业版成长端点上游 403（「growth system is only
	// available for personal users」）；静态 API Key 账号（ck_/pt_）根本没有个人
	// 账号身份。两者执行任何成长任务都是零收益白跑。
	if !a.SupportsPersonalGrowth() {
		writeErr(w, http.StatusUnprocessableEntity,
			"该账号无个人成长体系（企业版或静态 API Key）；请改用个人账号")
		return
	}
	var body struct {
		TaskCode string `json:"task_code"`
	}
	if err := decodeJSONBody(w, r, panelJSONBodyMax, &body); err != nil || body.TaskCode == "" {
		writeErr(w, http.StatusBadRequest, "task_code required")
		return
	}
	act := autoActionFor(body.TaskCode)
	if act == nil {
		writeErr(w, http.StatusNotImplemented,
			"该任务需要客户端内交互（无对应接口），无法自动完成；请按任务说明在官方客户端操作")
		return
	}
	// per-account 互斥：同账号的任务动作正在跑（单任务或全量）时直接 409，
	// 不并发重跑（动作幂等但 expert/skill 系含真实对话，重跑浪费配额）。
	if !p.tryLockAccount(uid) {
		writeErr(w, http.StatusConflict, "该账号有任务动作正在执行中，请等本轮结束后再试")
		return
	}
	defer p.unlockAccount(uid)
	outcome := p.executeAutoTask(a, act)
	log.Printf("panel: 任务动作 uid=%s code=%s status=%s progress %s -> %s claimed=%v",
		uid, act.TaskCode, outcome.Status, outcome.ProgressBefore, outcome.ProgressAfter, outcome.Claimed)
	writeJSON(w, http.StatusOK, outcome.resultMap(act))
}

// taskProgressText 任务进度的可读表示（回读对比用）。
func taskProgressText(t *upstream.Task) string {
	if t == nil {
		return "?"
	}
	if t.Target > 0 {
		return fmt.Sprintf("%d/%d", t.Current, t.Target)
	}
	if t.Claimed {
		return "claimed"
	}
	return t.AcceptStatus
}

func (o autoTaskOutcome) resultMap(act *autoAction) map[string]any {
	result := map[string]any{
		"ok":               o.Status != "error",
		"status":           o.Status,
		"message":          o.Message,
		"progress_before":  o.ProgressBefore,
		"progress_after":   o.ProgressAfter,
		"claimable":        o.Claimable,
		"claimed":          o.Claimed,
		"attempt":          o.Attempt,
		"verify_supported": true,
	}
	if act != nil {
		result["task_code"] = act.TaskCode
		result["desc"] = act.Desc
	}
	if o.Credit != 0 || o.Energy != 0 {
		result["credit"] = o.Credit
		result["energy"] = o.Energy
	}
	if o.ClaimError != "" {
		result["claim_error"] = o.ClaimError
	}
	return result
}

func taskProgressReached(t *upstream.Task) bool {
	return t != nil && (t.Target > 0 && t.Current >= t.Target ||
		t.AcceptStatus == "completed" || strings.EqualFold(t.Status, "complete"))
}

// executeAutoTask 统一执行任务：只在服务端确认进度达标后领奖，只有服务端确认已领
// 或领奖接口成功才返回 done。已达标未领取时先领奖，避免重复执行真实对话动作。
func (p *Panel) executeAutoTask(a *auth.Auth, act *autoAction) (out autoTaskOutcome) {
	taskCode := "?"
	uid := "?"
	if act != nil {
		taskCode = act.TaskCode
	}
	if a != nil {
		uid = a.UID
	}
	defer func() {
		log.Printf("panel: task auto uid=%s code=%s status=%s progress=%s->%s claimed=%v claim_error=%q",
			uid, taskCode, out.Status, truncateStr(out.ProgressBefore, 64),
			truncateStr(out.ProgressAfter, 64), out.Claimed, truncateStr(out.ClaimError, 180))
	}()
	if a == nil {
		return autoTaskOutcome{Status: "error", Message: "账号凭证不可用"}
	}
	if a.IsGlobal() {
		return autoTaskOutcome{Status: "error", Message: globalTaskWriteMessage}
	}
	if !a.SupportsPersonalGrowth() {
		return autoTaskOutcome{Status: "skipped", Message: noPersonalTaskMessage}
	}
	if act == nil {
		return autoTaskOutcome{Status: "skipped", Message: "未配置该任务的自动动作"}
	}
	out = autoTaskOutcome{Attempt: act.Attempt}
	before, err := p.taskByCode(a, act.TaskCode)
	if err != nil {
		out.Status = "error"
		out.Message = "查询任务失败: " + err.Error()
		return out
	}
	if before == nil {
		out.Status = "skipped"
		out.Message = "该账号没有此任务"
		return out
	}
	out.ProgressBefore = taskProgressText(before)
	if before.Locked {
		out.Status = "skipped"
		out.Message = "任务尚未解锁"
		return out
	}
	if before.Claimed {
		out.Status = "done"
		out.Claimed = true
		out.Message = "该任务已领取过奖励"
		out.ProgressAfter = taskProgressText(before)
		return out
	}
	if taskProgressReached(before) && act.TaskCode != "first_buddy" {
		return p.claimAutoTask(a, act, "任务已达标", before, before)
	}
	// ponytail: first_buddy 是例外——进度满只说明对话做过，奖励在 agreement +
	// buddy/first 动作链里。按进度直接去领会永远领不到，所以进度满仍走领养。
	if act.run == nil {
		out.Status = "skipped"
		out.Message = "该任务没有可执行的自动动作"
		return out
	}
	message, err := act.run(p, a)
	// 软限流（429）时动作根本没被执行，等窗口过去重发一次；任务动作幂等，重发不加重。
	if err != nil && isSoftRateErr(err) {
		d := softRateWait(err, 1)
		log.Printf("autotask %s: 动作 %s 撞上游软限流，等 %s 后重试一次",
			logfmt.Label(a.UID, a.Nickname), act.TaskCode, d.Round(time.Second))
		time.Sleep(d)
		message, err = act.run(p, a)
	}
	out.ActionRun = true
	if err != nil {
		out.Status = "error"
		out.Message = "执行失败: " + err.Error()
		return out
	}
	after, err := p.taskByCodeWaiting(a, act.TaskCode)
	if err != nil {
		out.Status = "error"
		out.Message = message + "；回读进度失败: " + err.Error()
		if after != nil {
			out.ProgressAfter = taskProgressText(after)
			out.Claimable = taskProgressReached(after)
		}
		return out
	}
	if after == nil {
		out.Status = "awaiting_progress"
		out.Message = message + "；回读时未找到该任务，暂不能确认完成"
		return out
	}
	out.ProgressAfter = taskProgressText(after)
	out.Claimable = taskProgressReached(after)
	if after.Claimed {
		out.Status = "done"
		out.Claimed = true
		out.Message = message + "；服务端已确认领取"
		return out
	}
	if !out.Claimable {
		out.Status = "awaiting_progress"
		out.Message = message + "；服务端进度尚未达标，等待入账后再确认"
		return out
	}
	return p.claimAutoTask(a, act, message, before, after)
}

func (p *Panel) claimAutoTask(a *auth.Auth, act *autoAction, message string, before, after *upstream.Task) autoTaskOutcome {
	out := autoTaskOutcome{
		Status:         "done",
		Message:        message,
		ProgressBefore: taskProgressText(before),
		ProgressAfter:  taskProgressText(after),
		Claimable:      true,
		Attempt:        act.Attempt,
	}
	var credit, energy int64
	var err error
	if isMPTaskCode(act.TaskCode) {
		credit, energy, err = p.cfg.Upstream.ClaimRewardMP(a, act.TaskCode)
	} else {
		credit, energy, err = p.cfg.Upstream.ClaimReward(a, act.TaskCode)
	}
	if err != nil {
		out.Status = "claim_pending"
		out.ClaimError = err.Error()
		out.Message = message + "；任务已达标，但领奖失败: " + err.Error()
		return out
	}
	out.Claimed = true
	out.Credit, out.Energy = credit, energy
	if credit > 0 || energy > 0 {
		out.Message = message + fmt.Sprintf("；已自动领奖 +%d 分 +%d 能", credit, energy)
	} else {
		out.Message = message + "；领奖接口已确认（奖励此前可能已领取）"
	}
	return out
}

// truncateStr 截断错误文本（避免把上游长响应原样透给前端）。
func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ---------------------------------------------------------------------------
// 各任务动作实现
// ---------------------------------------------------------------------------

// reportGap 连续上报之间的间隔（对齐上游脚本实测的 1.05s 口径，避免风控）。
var reportGap = 1050 * time.Millisecond

// 以下动作内等待同为可注入变量（生产值来自实测节奏，测试里压到 0 提速）：
// appearanceThemeGap 换主题后等上游生效；templateUseGap 模板事件组之间的停顿；
// expertSummonGap 专家召唤链间隔。
var (
	appearanceThemeGap = 2 * time.Second
	templateUseGap     = 300 * time.Millisecond
	expertSummonGap    = 6 * time.Second
)

// ---------------------------------------------------------------------------
// 全量自动完成
// ---------------------------------------------------------------------------

// runAutoAll 对单账号依次执行所有可自动化任务，返回逐项结果。
// 供「一键完成全部可自动任务」使用；单项失败不影响后续项。
//
// 流程：先把所有未接受的任务批量 accept（规范状态机；上游脚本建议"先 accept"），
// 再逐项执行行为链路。accept 不是进度产生的必要条件，但让后续状态流转规范。
func (p *Panel) runAutoAll(a *auth.Auth) []map[string]any {
	return p.runAutoAllObserved(context.Background(), a, nil)
}

type autoTaskRunEvent struct {
	Kind      string // phase, task_start, result
	TaskCode  string
	Result    map[string]any
	Completed bool // true only for an autoAction result, not batch acceptance
}

// runAutoAllObserved 对全量任务执行流程提供进度事件。ctx 在每个网络阶段、
// 自动任务项开始前检查；已有上游调用本身保持原超时语义，取消后不再发起下一项。
func (p *Panel) runAutoAllObserved(ctx context.Context, a *auth.Auth, observe func(autoTaskRunEvent)) []map[string]any {
	var out []map[string]any
	if ctx == nil {
		ctx = context.Background()
	}
	emit := func(event autoTaskRunEvent) {
		if observe != nil {
			observe(event)
		}
	}
	if a == nil {
		return []map[string]any{{"task_code": "(全部)", "status": "error", "message": "账号凭证不可用"}}
	}
	if a.IsGlobal() {
		return []map[string]any{{"task_code": "(全部)", "status": "error", "message": globalTaskWriteMessage}}
	}
	// 兜底门控：企业版 / 静态 API Key 无个人成长体系。正常情况下作业入口已拒绝，
	// 但直接调用 runAutoAll 的路径也必须不发起任何上游请求。
	if !a.SupportsPersonalGrowth() {
		return []map[string]any{{"task_code": "(全部)", "status": "skipped", "message": noPersonalTaskMessage}}
	}
	if ctx.Err() != nil {
		return out
	}

	// have 本账号任务 code 全集，必须由默认 + mp 两份列表**合并**（去重）。上游任务中心
	// 改版后 mp 口径已不再是默认口径的超集，只拿 mp 列表会把默认列表里的任务全判成
	// 「该账号没有此任务」，一项都不做（issue #243 的 Library_read）。
	// nil = 两份都没拿到 → 不筛选，全部照旧跑（宁可白跑也不能因为一次读失败把所有任务跳过）。
	// done 同源：阶段 0 已确认「已领奖/已锁定/已完成」的 code，逐项阶段直接跳过，
	// 不再让 executeAutoTask 每项重新拉一次列表（issue #149：17 个任务 24 次列表查询，
	// 背靠背打出后撞 429）。只信「明确已完成」的判定，进度未知的照旧逐项回读。
	var have, done map[string]bool
	absorb := func(tasks []upstream.Task) {
		if have == nil {
			have = make(map[string]bool, len(tasks))
			done = make(map[string]bool, len(tasks))
		}
		for _, t := range tasks {
			have[t.TaskCode] = true
			if t.Claimed || t.Locked {
				done[t.TaskCode] = true
			}
		}
	}

	// 阶段 0：批量接受尚未接受的任务（失败不阻塞——行为事件才是进度唯一判据）。
	emit(autoTaskRunEvent{Kind: "phase", TaskCode: "(批量接受)"})
	if ctx.Err() == nil {
		if tasks, err := p.cfg.Upstream.ListTasks(a); err == nil && ctx.Err() == nil {
			absorb(tasks)
			codes := acceptPendingCodes(tasks)
			if len(codes) > 0 && ctx.Err() == nil {
				emit(autoTaskRunEvent{Kind: "phase", TaskCode: "(批量接受)"})
				if ctx.Err() != nil {
					return out
				}
				if err := p.cfg.Upstream.AcceptTasks(a, codes); err != nil {
					result := map[string]any{
						"task_code": "(批量接受)", "status": "error",
						"message": "接受任务失败（不阻塞后续）: " + err.Error(),
					}
					out = append(out, result)
					emit(autoTaskRunEvent{Kind: "result", TaskCode: "(批量接受)", Result: result})
				} else {
					result := map[string]any{
						"task_code": "(批量接受)", "status": "accepted",
						"message": fmt.Sprintf("已接受 %d 个任务", len(codes)),
					}
					out = append(out, result)
					emit(autoTaskRunEvent{Kind: "result", TaskCode: "(批量接受)", Result: result})
					waitForContext(ctx, reportGap)
				}
			}
		}
	}

	// 阶段 0b：小程序口径任务单独接受（默认列表不含 mp 码；失败不阻塞）。
	if ctx.Err() == nil {
		emit(autoTaskRunEvent{Kind: "phase", TaskCode: "(批量接受-mp)"})
		if ctx.Err() == nil {
			if mpTasks, err := p.cfg.Upstream.ListTasksMP(a); err == nil && ctx.Err() == nil {
				absorb(mpTasks)
				mpCodes := acceptPendingCodes(mpTasks)
				if len(mpCodes) > 0 && ctx.Err() == nil {
					emit(autoTaskRunEvent{Kind: "phase", TaskCode: "(批量接受-mp)"})
					if ctx.Err() != nil {
						return out
					}
					if err := p.cfg.Upstream.AcceptTasksMP(a, mpCodes); err != nil {
						result := map[string]any{
							"task_code": "(批量接受-mp)", "status": "error",
							"message": "接受小程序任务失败（不阻塞后续）: " + err.Error(),
						}
						out = append(out, result)
						emit(autoTaskRunEvent{Kind: "result", TaskCode: "(批量接受-mp)", Result: result})
					} else {
						result := map[string]any{
							"task_code": "(批量接受-mp)", "status": "accepted",
							"message": fmt.Sprintf("已接受 %d 个小程序任务", len(mpCodes)),
						}
						out = append(out, result)
						emit(autoTaskRunEvent{Kind: "result", TaskCode: "(批量接受-mp)", Result: result})
						waitForContext(ctx, reportGap)
					}
				}
			}
		}
	}

	for _, act := range autoActions {
		if ctx.Err() != nil {
			break
		}
		// 两个跳过条件共用一处输出：①本账号没有这个任务——上游下架或调走某任务后
		// account 列表里消失、autoActions 还在，此前每轮为它白打一次上游调用（26 个
		// 号 × 每个下架任务，还会撞软限流）；②阶段 0 快照已确认「已领奖 / 已锁定」
		// ——不再每项重拉一次列表（issue #149：17 个任务 24 次列表查询），快照之后
		// 的进度变化由下一轮补上（任务动作幂等，晚一轮无损失）。
		// 这两类跳过都不打上游，所以不占 reportGap；节流留给真发请求的项。
		if msg := autoSkipReason(act.TaskCode, have, done); msg != "" {
			result := map[string]any{"task_code": act.TaskCode, "status": "skipped", "message": msg}
			out = append(out, result)
			emit(autoTaskRunEvent{Kind: "result", TaskCode: act.TaskCode, Result: result, Completed: true})
			continue
		}
		emit(autoTaskRunEvent{Kind: "task_start", TaskCode: act.TaskCode})
		if ctx.Err() != nil {
			break
		}
		outcome := p.executeAutoTask(a, &act)
		result := outcome.resultMap(&act)
		out = append(out, result)
		emit(autoTaskRunEvent{Kind: "result", TaskCode: act.TaskCode, Result: result, Completed: true})
		// 每项之间统一留 reportGap：原来只在「真的执行了动作」后等，跳过/查询类
		// 结果背靠背连发（issue #149）。统一节流后一轮多花十几秒，换来不打 429。
		if !waitForContext(ctx, reportGap) {
			break
		}
	}
	return out
}

// autoSkipReason 逐项执行前的快照判据：账号没有此任务 / 已完成或未解锁 → 跳过
// 原因；空串 = 照旧执行。have 为 nil（列表没拿到）时不按「没有此任务」筛，一次
// 读失败不该把所有任务跳过。
func autoSkipReason(code string, have, done map[string]bool) string {
	if have != nil && !have[code] {
		return "该账号没有此任务"
	}
	if done[code] {
		return "任务已完成或尚未解锁（快照）"
	}
	return ""
}

func waitForContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// accountTaskAutoAll 一键完成该账号全部可自动任务。
func (p *Panel) accountTaskAutoAll(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.accountByUID(w, uid)
	if a == nil {
		return
	}
	if a.IsGlobal() {
		writeErr(w, http.StatusNotImplemented, globalTaskWriteMessage)
		return
	}
	job, started, err := p.StartAccountTaskJob(uid, "manual")
	if err != nil {
		writeTaskJobError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "started": started, "job": job})
}
