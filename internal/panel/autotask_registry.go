// autotask_registry.go 自动任务动作注册表、任务码查询与软限流重试（WB-C-20 自 autotask.go 按节拆出，逻辑未改）。
package panel

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/logfmt"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// autoAction 一个可自动化的任务动作。
type autoAction struct {
	TaskCode string // 目标任务 code
	Desc     string // 展示用说明
	Attempt  bool   // true = 尝试型（上游未证实可脚本化，跑了可能不点亮）
	// ClaimOnly 只领奖不做动作（issue #174）：白名单外的任务达标后没人领，积分就永久卡住。
	// 执行器看到 progress 已达标直接 claim；未达标则跳过（"没有可执行的自动动作"），
	// 不消耗对话配额、不发任何上游动作请求。
	ClaimOnly bool
	run       func(p *Panel, a *auth.Auth) (string, error)
}

const globalTaskWriteMessage = "国际区任务暂仅支持查询，请在官方客户端操作"

// autoTaskOutcome 是统一任务执行器的结果。Status 是任务状态机的唯一完成判据：
// done 只表示服务端已确认领取或领奖请求已成功；未入账、领奖失败、读错均保留各自状态。
type autoTaskOutcome struct {
	Status         string
	Message        string
	ProgressBefore string
	ProgressAfter  string
	Claimable      bool
	Claimed        bool
	Credit         int64
	Energy         int64
	ClaimError     string
	Attempt        bool
	ActionRun      bool
}

// autoActions 已实现的任务动作表（顺序即执行顺序：先解锁依赖项）。
// first_buddy 依赖活跃上报解锁，故 chat_5/first_buddy 的执行都自带 report 步骤。
var autoActions = []autoAction{
	{
		TaskCode: "chat_5",
		Desc:     "上报 5 条对话活跃事件（自动补足差额）",
		run:      runChat5,
	},
	{
		TaskCode: "first_buddy",
		Desc:     "上报解锁 → 同意协议 → 领取第一只 Buddy（+300 分）",
		run:      runFirstBuddy,
	},
	{
		TaskCode: "RichMeow_Chat",
		Desc:     "桌面指纹事件链上报（已验证：纯 API 可点亮，三账号实测）",
		run:      runRichMeow,
	},
	{
		TaskCode: "Buddy_App",
		Desc:     "上报「进入 Buddy 应用」事件链（已验证：纯 API 可点亮）",
		run:      runBuddyApp,
	},
	{
		TaskCode: "Buddy_APP_Click",
		Desc:     "上报「体验发现应用」事件链（buddyapp 五连，与 Buddy_App 同一组事件）",
		run:      runBuddyApp,
	},
	{
		TaskCode: "automation_1",
		Desc:     "上报「定时任务创建」事件（已验证：纯 API 可点亮）",
		run:      runAutomationCreate,
	},
	{
		TaskCode: "Library_read",
		Desc:     "上报「读资料库介绍」事件（已验证：纯 API 可点亮）",
		run:      runLibraryRead,
	},
	{
		TaskCode: "template_5",
		Desc:     "上报「使用模板创建任务」事件组 ×5（已验证：三账号点亮）",
		run:      runTemplateUse,
	},
	{
		TaskCode: "playbook_prompt",
		Desc:     "上报「灵感案例做同款发送 Prompt」事件组（已验证：三账号点亮）",
		run:      runPlaybookPrompt,
	},
	{
		TaskCode: "expert_5",
		Desc:     "真实专家召唤+使用链 ×5（专家市场列表+真实 chat，已验证：三账号点亮）",
		run:      runExpertUse,
	},
	{
		TaskCode: "Expert_team_use_3",
		Desc:     "真实专家团召唤+使用链 ×3（已验证：三账号点亮）",
		run:      runExpertTeamUse,
	},
	{
		TaskCode: "Hp_Appearance",
		Desc:     "设置主题 API + 皮肤生效事件（已验证：两账号点亮）",
		run:      runAppearance,
	},
	{
		TaskCode: "skill_1",
		Desc:     "真实对话 + skill_info 技能加载事件（已验证：人杰2 点亮）",
		run:      runSkillFresh,
	},
	{
		TaskCode: "Expert_lighthouse",
		Desc:     "真实轻量云专家召唤+使用链（chat 链带 has_expert，已验证：两账号点亮）",
		run:      runExpertLighthouse,
	},
	{
		TaskCode: "WorkBuddy_Valorant",
		Desc:     "无畏契约拼豆专家召唤+使用链（判据同 Expert_lighthouse；活动截止 2026-11-15）",
		run:      runValorantExpert,
	},
	{
		TaskCode: "expert_use_maidehao",
		Desc:     "中国电商运营专家召唤+使用链（专家页搜索口径；活动截止 2026-11-20，+50c+5e）",
		run:      runExpertExperienceFor("expert_use_maidehao"),
	},
	{
		TaskCode: "expert_use_douyinyin",
		Desc:     "抖音策略师召唤+使用链（专家页搜索口径；活动截止 2026-11-20，+50c+5e）",
		run:      runExpertExperienceFor("expert_use_douyinyin"),
	},
	{
		TaskCode: "expert_use_shangjia_xuanchuan",
		Desc:     "商家宣传页与海报设计师召唤+使用链（专家页搜索口径；活动截止 2026-11-20，+50c+5e）",
		run:      runExpertExperienceFor("expert_use_shangjia_xuanchuan"),
	},
	{
		TaskCode: "expert_use_bowangwang",
		Desc:     "直播电商教练召唤+使用链（专家页搜索口径；活动截止 2026-11-20，+50c+5e）",
		run:      runExpertExperienceFor("expert_use_bowangwang"),
	},
	{
		TaskCode: "Sequential_Tasks_1",
		Desc:     "小程序首对话（小程序口径）：accept → mini 对话上报 → 领奖（+100c+5e）",
		run:      runSequentialChat,
	},
	{
		TaskCode: "Sequential_Tasks_2",
		Desc:     "小程序选专家对话（小程序口径）：市场专家 id → accept → expert_actual_use 上报 → 领奖（+200c+5e）",
		run:      runMiniExpert,
	},
	{
		TaskCode: "Sequential_Tasks_3",
		Desc:     "小程序五次对话（小程序口径）：accept → mini 对话上报 ×5（自动补差额）→ 领奖（+300c+5e）",
		run:      runSequentialChat5,
	},
	{
		TaskCode: "Sequential_Tasks_4",
		Desc:     "小程序定时任务（预留，每日零点解锁一环）：accept → 定时任务创建事件（PC 同源）→ 领奖（判据待解锁验证）",
		run:      runSequentialAutomation,
	},
	{
		TaskCode: "Sequential_Tasks_5",
		Desc:     "小程序使用 GLM5.2（预留）：accept → 带模型字段的 mini 对话上报 → 领奖（判据待解锁验证）",
		run:      runSequentialModelChat,
	},
	{
		TaskCode: "Sequential_Tasks_6",
		Desc:     "小程序十次对话（预留）：accept → mini 对话上报 ×target（自动补差额）→ 领奖",
		run:      runSequentialChat10,
	},
	{
		TaskCode: "Sequential_Tasks_7",
		Desc:     "体验灵感功能（预留，疑 PC 口径 +500c+5e）：accept → 灵感事件组（PC+mp 双形态）→ 领奖（判据待解锁验证）",
		run:      runSequentialPlaybook,
	},
}

// autoActionFor 查任务对应的动作；无则返回 nil（不可自动化）。
func autoActionFor(code string) *autoAction {
	for i := range autoActions {
		if autoActions[i].TaskCode == strings.TrimSpace(code) {
			return &autoActions[i]
		}
	}
	return nil
}

// autoActionIndex 任务在 autoActions 中的顺序（队列执行按依赖序排；未知返回大值）。
// claimOnlyAction 为「已达标但无自动化动作」的任务合成只领奖动作（issue #174）。
// run == nil：不执行任何动作，执行器只在 progress 已达标时 claim。
func claimOnlyAction(code string) *autoAction {
	return &autoAction{TaskCode: code, Desc: "补领：已达标未领奖（无自动动作）", ClaimOnly: true}
}

// queuedActionFor 队列执行用的动作解析：白名单有动作就用白的；否则合成只领奖动作。
//
// 为什么不在入队前过滤：白名单外任务的「达标」判定要等扫描拿到 progress 才知道，
// 而入队与执行共享同一份扫描结果（scanAccountGrowth → it.Growth）。合成动作后，
// 未达标的任务在执行器里按「没有可执行的自动动作」跳过，等价于旧的入队过滤，
// 但达标未领的那部分被捞回来了。
func queuedActionFor(code string) *autoAction {
	if a := autoActionFor(code); a != nil {
		return a
	}
	return claimOnlyAction(code)
}

func autoActionIndex(code string) int {
	for i := range autoActions {
		if autoActions[i].TaskCode == code {
			return i
		}
	}
	return 1 << 20
}

// mpTaskCodes 小程序口径专属下发的成长任务：默认（无 mp 头）列表不出现，
// accept/claim 均要求 X-Client-Platform: miniprogram。新任务出现时在此登记。
var mpTaskCodes = map[string]bool{
	"Sequential_Tasks_1": true, // 小程序首对话（mini chat，无 activityId）
	"Sequential_Tasks_2": true, // 小程序选中专家并完成有效对话（mp 指纹 expert_actual_use）
	"Sequential_Tasks_3": true, // 小程序完成 5 次对话（与 Tasks_1 同形状，target=5 逐条累加）
	// Tasks_4..7 存在性已实测（accept 返回 prerequisite not met 链式依赖；Tasks_8 not
	// found 封顶）。链条每日零点解锁一环（task locked until 次日），判据为 issue #42
	// 描述 + mpsrc 事件形状预置，解锁后逐个实测校正。
	"Sequential_Tasks_4": true,
	"Sequential_Tasks_5": true,
	"Sequential_Tasks_6": true,
	"Sequential_Tasks_7": true,
	// 关注「腾讯 WorkBuddy」公众号满 24h（上游 growth 文档归 mp 专属，见
	// upstream.ListTasksMP 注释）：进度由服务端计时发放，没有可上报的客户端动作，
	// 只能等它自然达标后领奖；登记在此是为了 accept/claim 走 mp 口径（issue #243）。
	"wb_wechat_oa_subscribe_task": true,
}

// isMPTaskCode 报告任务是否小程序口径专属（决定回读/接受/领奖走 mp 变体）。
func isMPTaskCode(code string) bool { return mpTaskCodes[code] }

// 上游软限流（429 soft_rate）重试预算：growth 域频控是分钟级窗口，而一轮全量任务
// 要连打几十次 ListTasks/accept/claim——撞上一次就把整条链断在「查询任务失败」，
// 用户只看到失败，实际等一会儿就能过去（任务动作都是幂等读/写）。
// softRateRetries 是首次之外的重试次数；单次等待取上游 Retry-After（封顶
// softRateGapMax，防一个头把后台作业拖住），没给就按 softRateGap 线性递增。
var (
	softRateRetries = 2
	softRateGap     = 15 * time.Second
	softRateGapMax  = 60 * time.Second
)

// isSoftRateErr 是否上游软限流（429）。只对这一类重试——其它错误等不来。
func isSoftRateErr(err error) bool {
	var ue *upstream.Error
	return errors.As(err, &ue) && ue.Kind == upstream.ErrSoftRate
}

// softRateWait 本次重试前应等待的时长：上游 Retry-After 优先，缺省按次数递增并封顶。
func softRateWait(err error, attempt int) time.Duration {
	d := time.Duration(attempt) * softRateGap
	var ue *upstream.Error
	if errors.As(err, &ue) && ue.RetryAfter > d {
		d = ue.RetryAfter
	}
	if d > softRateGapMax {
		d = softRateGapMax
	}
	return d
}

// softRateGate 该账号距限流窗口结束还剩多久（0 = 未限流，过期自动清）。
func (p *Panel) softRateGate(uid string) time.Duration {
	p.softRateMu.Lock()
	defer p.softRateMu.Unlock()
	until, ok := p.softRateUntil[uid]
	if !ok {
		return 0
	}
	d := time.Until(until)
	if d <= 0 {
		delete(p.softRateUntil, uid)
		return 0
	}
	return d
}

func (p *Panel) noteSoftRate(uid string, d time.Duration) {
	p.softRateMu.Lock()
	defer p.softRateMu.Unlock()
	if p.softRateUntil == nil {
		p.softRateUntil = make(map[string]time.Time)
	}
	p.softRateUntil[uid] = time.Now().Add(d)
}

// listTasksSoftRate 拉任务列表，软限流时按窗口等待重试（mp 走小程序口径）。
// 冷却窗口内不重试直接快失败：此时上游还没放开，再打只会把窗口续得更长。
func (p *Panel) listTasksSoftRate(a *auth.Auth, mp bool) ([]upstream.Task, error) {
	if d := p.softRateGate(a.UID); d > 0 {
		return nil, fmt.Errorf("上游限流（429），约 %s 后恢复，请稍后重跑该任务", d.Round(time.Second))
	}
	for attempt := 0; ; attempt++ {
		var tasks []upstream.Task
		var err error
		if mp {
			tasks, err = p.cfg.Upstream.ListTasksMP(a)
		} else {
			tasks, err = p.cfg.Upstream.ListTasks(a)
		}
		if err == nil {
			return tasks, nil
		}
		if !isSoftRateErr(err) {
			return nil, err
		}
		if attempt >= softRateRetries {
			p.noteSoftRate(a.UID, softRateGapMax)
			return nil, fmt.Errorf("上游限流（429），已重试 %d 次仍未恢复，约 %s 后再试：%w",
				softRateRetries, softRateGapMax.Round(time.Second), err)
		}
		d := softRateWait(err, attempt+1)
		log.Printf("autotask %s: 上游软限流，等 %s 后重试（第 %d/%d 次）",
			logfmt.Label(a.UID, a.Nickname), d.Round(time.Second), attempt+1, softRateRetries)
		time.Sleep(d)
	}
}

// taskByCode 拉取任务列表并定位单个任务；未找到返回 nil（不视为错误）。
// 双口径：mp 专属任务在默认列表查不到，自动回落 mp 列表（仅对已登记的 mp 码，
// 未知码不多打一次上游）。
func (p *Panel) taskByCode(a *auth.Auth, code string) (*upstream.Task, error) {
	tasks, err := p.listTasksSoftRate(a, false)
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		if tasks[i].TaskCode == code {
			return &tasks[i], nil
		}
	}
	// 默认列表没找到就再按 mp 口径找一次：改版后常规任务也可能只在 mp 列表下发
	// （issue #243 的 Library_read 就是这样），不回落会把存在的任务判成「该账号没有此任务」。
	// 每次未命中多一次列表调用，只在未命中时发生（runAutoAll 的 have 快照已先挡掉不存在
	// 的任务，那里不会走到这）。
	return p.taskByCodeMP(a, code)
}

// claimPollAttempts / claimPollGap 达标回读的有界轮询参数。
// 背景：上游计分是**异步**的——行为事件上报后进度要数秒才刷新（实测 Model_chat
// 对话完成后立即回读仍是 0/1，约 5-8 秒后才变 1/1）。一次性回读会误判"未达标"，
// 从而跳过自动领奖。这里最多轮询 N 次、每次间隔 gap，总预算约 12 秒。
var (
	claimPollAttempts = 4
	claimPollGap      = 3 * time.Second
)

// taskByCodeWaiting 回读任务，若未达标则在有界预算内轮询等待（上游异步计分）。
// 已达标（claimable）立即返回；预算耗尽返回最后一次结果（可能仍未达标）。
func (p *Panel) taskByCodeWaiting(a *auth.Auth, code string) (*upstream.Task, error) {
	t, err := p.taskByCode(a, code)
	if err != nil || t == nil {
		return t, err
	}
	if t.Claimable || t.Claimed {
		return t, nil
	}
	for i := 1; i < claimPollAttempts; i++ {
		time.Sleep(claimPollGap)
		t2, err2 := p.taskByCode(a, code)
		if err2 != nil {
			return t, err2 // 回读失败不能把旧进度当作本轮已确认结果
		}
		if t2 != nil {
			t = t2
			if t.Claimable || t.Claimed {
				return t, nil
			}
		}
	}
	return t, nil
}

// taskByCodeMP 以小程序口径拉取任务列表并定位单个任务；未找到返回 nil。
// 小程序限定任务（Sequential_Tasks_*）在默认口径列表不出现。
func (p *Panel) taskByCodeMP(a *auth.Auth, code string) (*upstream.Task, error) {
	tasks, err := p.listTasksSoftRate(a, true)
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		if tasks[i].TaskCode == code {
			return &tasks[i], nil
		}
	}
	return nil, nil
}

// acceptWithVerifyMP accept 并回读验证登记生效：上游存在 200+OK 但 accept 未真正
// 登记的形态（此时上报事件全部不归账，任务永远点不亮，上游 task_runner c793ae3
// 实测）——判定以回读 accept_status 为准，未生效重试一次。
func (p *Panel) acceptWithVerifyMP(a *auth.Auth, code string) bool {
	for attempt := 1; attempt <= 2; attempt++ {
		if err := p.cfg.Upstream.AcceptTasksMP(a, []string{code}); err != nil {
			log.Printf("autotask %s %s: accept 尝试%d: %v", logfmt.Label(a.UID, a.Nickname), code, attempt, err)
			continue
		}
		time.Sleep(mpActionGap)
		t, err := p.taskByCodeMP(a, code)
		if err == nil && t != nil && t.AcceptStatus != "not_accepted" && t.AcceptStatus != "" {
			return true
		}
		log.Printf("autotask %s %s: accept 尝试%d 未登记生效（回读=%q）", logfmt.Label(a.UID, a.Nickname), code, attempt, acceptStatusOr(t))
	}
	return false
}

// acceptStatusOr 安全读取任务 accept_status（nil 任务返回 "?"）。
func acceptStatusOr(t *upstream.Task) string {
	if t == nil {
		return "?"
	}
	if t.AcceptStatus == "" {
		return "?"
	}
	return t.AcceptStatus
}
