// Package panel 内嵌式 Web 管理面板：账号池总览、单号运维（解冻/禁用/签到/
// 刷新余额/移除）、浏览器内 OAuth 添加账号（免重启热加载进池）、手动批量
// 签到/保活，以及运行日志环形缓冲（镜像 log 包与 chat 表格日志）。
//
// 设计约束：
//   - 前端 go:embed（index.html + 原生 ES modules：app.js 入口与 js/*.js），
//     无任何外部构建依赖，与二进制同体部署；
//   - 鉴权复用网关 api_key（Bearer），与 /v1/* 同一口径；api_key 为空 = 不鉴权
//     （仅本机/私网使用）。面板 HTML 本身无秘密，可匿名加载，密钥只发给 /panel/api/*；
//   - 不改写既有池语义：所有运维操作落到 pool 已有入口（Revive/Disable/Remove...），
//     添加账号走 auth.SaveAtomic + pool.Add，重启后与 auths/ 目录天然对齐。
package panel

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/balance"
	"github.com/justin0406/workbuddy2api-hub/internal/credithist"
	"github.com/justin0406/workbuddy2api-hub/internal/livecfg"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/proxypool"
	"github.com/justin0406/workbuddy2api-hub/internal/quotascan"
	"github.com/justin0406/workbuddy2api-hub/internal/ratelimit"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/scheduler"
	"github.com/justin0406/workbuddy2api-hub/internal/taskhist"
	"github.com/justin0406/workbuddy2api-hub/internal/updater"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
	"github.com/justin0406/workbuddy2api-hub/internal/usage"
)

// panelVerifiedCacheMax 已验证 token 缓存上限：面板口令的使用者是个位数，
// 超限视为「换了人/换了口令」，整体清空重验（下次首验重付一次 KDF）。
const panelVerifiedCacheMax = 8

// Config 面板依赖（main 装配注入）。
type Config struct {
	Pool      *pool.Pool
	ProxyPool *proxypool.Manager
	Upstream  *upstream.Client
	Scheduler *scheduler.Scheduler // 手动触发签到/保活；nil 时对应接口返回 501
	// AutoTasksEnabled 与成长任务开关共用热配置；nil 时只允许手动启动后台任务。
	AutoTasksEnabled func() bool
	AuthDir          string // OAuth 登录完成后凭证落盘目录
	APIKey           string // 空 = 不鉴权（与主服务同语义）；与 Live 同时给出时 Live 优先
	RedisMode        string // "upstash" / "noop"，仅观测透出
	Version          string // 面板版本号（展示用）
	Updater          *updater.Manager
	// PasswordHash 面板口令的 PBKDF2 信封（cmd -set-panel-password 写入）。
	// 空 = 维持旧行为（面板与 API 共用 api_key）。口令只在启动时读一次，
	// 改口令 = 改配置后重启（口令不是热配置：热改容易顺手把自己锁在门外）。
	PasswordHash string

	// PollIntervalSec 前端自动刷新间隔（秒）。0 = 用前端缺省值。
	// 面板每轮刷新会重建若干表格并打一批接口；账号多、或只是开着面板当监控用
	// 时，把间隔调大（乃至关闭）能显著降低浏览器与服务端的负担。透出到
	// /panel/api/overview 由前端读取。
	PollIntervalSec int

	// Live 运行期可变配置（在线改配置立即生效）。
	Live *livecfg.Holder

	// ConfigPath config.json 路径与加载器（配置页读写用）。
	// LoadConfig 返回解析后的配置对象（前端展示/校验用，具体类型由 main 注入的闭包决定）；
	// nil 时配置页返回 501。
	ConfigPath string
	LoadConfig func() (any, error)
	// SaveConfig 校验并落盘配置，返回需要重启才能生效的字段列表；随后由 main 注入的
	// ApplyConfig 闭包完成热生效（池参数/排程/密钥/脱敏）。error 时配置不写盘。
	SaveConfig func(raw []byte) (restartRequired []string, err error)

	// ReleaseRestriction 立即解除 11140 风控连坐的域级暂停，返回各域原本剩余时长。
	// nil 时面板按钮返回 501——网关自身只有自动解除，这是人工出口。
	ReleaseRestriction func() map[string]string

	// StickyCount 返回粘性会话绑定数；nil 时报告 0。
	StickyCount func() int
	// CacheStats 返回模型缓存时间统计快照（internal/cachestat.Tuner.Snapshot）；
	// nil 时 /panel/api/cache_stats 返回 501。
	CacheStats func() any

	// Tasks 任务历史读取源（见 internal/taskhist）；nil 时 /panel/api/tasks 返回 501。
	// 只读：写入在 scheduler，面板只管展示。
	Tasks *taskhist.Store
	// 主动配额扫描（见 internal/quotascan）：全部可为零值，视图随之降级。
	QuotaScan                *quotascan.Recorder
	RunQuotaScan             func() int
	QuotaScanEnabled         func() bool
	QuotaScanIntervalMinutes int
	QuotaScanBatch           int

	// RescueToday 今日各类救援次数（narration/toolonly/starved）；nil 时不上报。
	// 用来把「今天怎么突然多花了钱」变成面板上一眼能看到的数（issue #273）。
	RescueToday func() map[string]int

	// Usage 逐请求用量记录器（nil = 用量接口返回 501）。
	Usage *usage.Recorder
	// RequestLog 请求指标与归档（nil = 对应接口返回 501）。
	RequestLog *reqlog.Recorder
	// CreditHistory 积分变动账本（nil = 积分历史接口返回 501）。只读展示：
	// 留痕由余额查询路径（upstream.Client 的余额观察者）写入。
	CreditHistory *credithist.Ledger

	// ProbeFile 模型输出上限探测结果文件（scripts/probe_max_tokens.py --panel-out
	// 写入；空或文件不存在 = model_probes 端点返回空集，面板不显示任何实测标注）。
	// 只读展示：网关不解析、不依赖其内容做任何路由/出站决策。
	ProbeFile string
	// ErrorAckFile 错误汇总「确认」状态文件（服务端持久化，跨浏览器一致）。
	// 空 = 仅内存（进程重启后确认状态丢失）。
	ErrorAckFile string
	// Balance 余额趋势采样记录器（nil = 该视图返回 501）
	Balance *balance.Recorder
	// ModelFallback 模型降级路由表（读 live 快照，支持热更）。nil = 未配置。
	// 面板据它在限流提示里标注「已路由至 X」—— 否则用户看到「v4.1 限流」
	// 会以为服务断了，实际请求已被自动改道到等价模型继续服务。
	ModelFallback func() map[string]string
	// ModelLimits 模型限流映射（token/credit 配额 + 命中动作 + 降级链）的共享 tracker。
	// 与 internal/server 注入的是**同一个实例**：面板改策略、请求路径按同一份策略
	// 判定，两处各建一个就会出现「页面说还能跑、请求已经被拦」。
	// nil = 未启用（四个 model_limits 端点统一返回 503）。
	ModelLimits *ratelimit.Tracker
}

// Panel 管理面板 handler。挂载方式：外层 mux Handle("/panel/", panel)，
// 本 mux 的 pattern 均带 /panel 前缀（外层不做前缀剥离）。
type Panel struct {
	proxyAccountMu sync.Mutex
	cfg            Config
	// baseCtxMu/baseCtx 服务生命周期上下文（main 启动时注入）：面板手动触发的
	// 异步全量任务/补签 goroutine 都用它，停机时可取消，不等睡满。
	baseCtxMu  sync.RWMutex
	baseCtx    context.Context
	mux        *http.ServeMux
	started    time.Time
	logs       *Ring
	errAcks    *ErrorAckStore
	errCacheMu sync.Mutex
	errCache   map[string]*errSummaryCache
	// login 面板登录失败限速（只在 passwordHash 模式生效，见 loginlimit.go）。
	login *loginLimiter
	// passwordHash 面板口令 PBKDF2 信封（启动时从 Config 拷贝；面板保存配置后由
	// SetPasswordHash 热更新，读写都过 pwMu）。
	pwMu         sync.RWMutex
	passwordHash string
	// verified 已通过 PBKDF2 首验的 Bearer 摘要缓存（见 verifyPanelPassword）。
	verifiedMu sync.Mutex
	verified   map[[32]byte]struct{}

	// 账号目录热重载（issue #199，见 reload.go）。
	//   - reloadMu 同时保护下面几个字段与「一次重载的全程」：两次重载不并发，
	//     面板读状态也不会读到半更新的结果。
	//   - reloadMissing 是「连续几轮扫描都没见到」的缺席计数：删除要连续
	//     reloadDeleteConfirm 次确认，避免半写文件/临时移走把账号踢掉。
	//   - reloadFingerprint 是上次成功重载后的目录内容指纹，轮询据此跳过无变化的轮次。
	reloadMu            sync.Mutex
	reloadInterval      time.Duration
	reloadDeleteConfirm int
	reloadMissing       map[string]int
	reloadFingerprint   string
	reloadDirSig        string // 上次成功重载/确认后的目录集合指纹（先于内容指纹比对，免读文件）
	reloadLastAt        time.Time
	reloadLast          ReloadResult

	// logins 进行中的 OAuth 设备授权会话（state → 会话信息）。
	// poll 成功或超时（loginTTL）后剔除；面板常驻进程，容量天然有界。
	loginMu sync.Mutex
	logins  map[string]loginSession

	// quotaScanRun 手动触发的运行态（见 quotascan.go）。
	qsRun quotaScanRunState

	// taskMu/taskLocks 一键完成任务的 per-account 互斥：同一账号的任务动作
	// （单任务 / 全量）同时只允许一条在跑。重复点击直接返回 409"仍在执行"，
	// 而不是并发跑两遍浪费上游请求（动作虽幂等，expert 系每遍含 8 次真实对话）。
	// 不同账号之间不互斥（并行照旧）。TryLock 语义，锁条目常驻（账号数有界）。
	taskMu    sync.Mutex
	taskLocks map[string]*sync.Mutex

	// softRateMu/softRateUntil 上游软限流（429）的账号级冷却截止：撞过一次就记下来，
	// 同一轮里后续任务动作直接快失败，不每个动作都再睡一遍——一轮全量任务有几十个
	// 动作，逐个睡会让后台作业卡住几十分钟，还占着 taskLocks 把手动触发一起堵死。
	softRateMu    sync.Mutex
	softRateUntil map[string]time.Time

	// batchRunning 手动全量运维接口（签到/旅行/活跃/保活/余额）共用的防重入闸门：
	// 这些动作都是逐号打上游，并发跑两轮 = 每号至少翻倍上游请求，正是批间节流
	// 要避免的场景。TryLock 语义，见 tryStartBatch。
	batchRunning atomic.Bool

	// modelsMu/modelsCache* /panel/api/models 的短 TTL 结果缓存：该接口是
	// 「CN 目录直连 + global 目录 + 繁忙度」的实时上游聚合，前端自己都按
	// 「很贵」在节流——服务端再兜一层，挡住异常前端循环与外部脚本。
	modelsMu      sync.Mutex
	modelsCacheAt time.Time
	modelsCache   *modelsCacheEntry

	// 任务中心执行队列（taskcenter.go）。
	queueOnce sync.Once
	q         *queueState

	// 持久化的账号后台任务（taskjobs.go），由 main 管理生命周期。
	taskJobs *taskJobManager

	// growthConc 排程轮次的账号间并发（config schedule.growth_concurrency，热生效）。
	// 0 = 未配置 → 1。
	growthConc atomic.Int64
	// notifier 排程轮次结束后的汇总通知出口（main 装配期注入 alerting webhook；
	// nil = 只落面板日志）。装配期设定、运行期只读，不需要锁。
	notifier func(string)

	// campaignMu 活动查询与领奖同一时刻只跑一轮（campaign.go）。
	campaignMu sync.Mutex
	// campaignCacheMu/campaignCache 活动进度查询的短时缓存（campaign.go）。
	campaignCacheMu sync.Mutex
	campaignCache   campaignCacheEntry
	// campaignCodeMu/campaignCode 从官方横幅发现的活动码短时缓存（campaign.go）。
	campaignCodeMu sync.Mutex
	campaignCode   campaignCodeEntry
	// taskLive 实时任务快照与「同一时刻只跑一轮」的闸门（tasklive.go）。
	taskLive liveCache
}

// SetGrowthConcurrency 设置排程轮次的账号间并发（1-4；<=0 视为默认 1）。面板保存配置时热改。
func (p *Panel) SetGrowthConcurrency(n int) {
	p.growthConc.Store(int64(n))
}

// SetNotifier 注入汇总通知出口（nil = 关闭推送，只写日志）。装配期调用。
func (p *Panel) SetNotifier(fn func(string)) { p.notifier = fn }

// tryLockAccount 尝试锁定账号的任务执行；已在执行返回 false。
func (p *Panel) tryLockAccount(uid string) bool {
	p.taskMu.Lock()
	if p.taskLocks == nil {
		p.taskLocks = make(map[string]*sync.Mutex)
	}
	mu := p.taskLocks[uid]
	if mu == nil {
		mu = &sync.Mutex{}
		p.taskLocks[uid] = mu
	}
	p.taskMu.Unlock()
	return mu.TryLock()
}

// unlockAccount 释放账号任务锁（与 tryLockAccount 配对）。
func (p *Panel) unlockAccount(uid string) {
	p.taskMu.Lock()
	mu := p.taskLocks[uid]
	p.taskMu.Unlock()
	if mu != nil {
		mu.Unlock()
	}
}

// loginTTL 授权 URL 的最长有效期：超时的 state 直接回收，
// 防止"开了添加账号弹窗就走开"的会话永久滞留。
const loginTTL = 15 * time.Minute

// modelsCacheTTL 面板模型列表的结果缓存时长（测试可注入短值）。只缓存「零
// fetchErr」的完整成功响应；部分失败的结果每次照常重探，直到拿到干净目录。
var modelsCacheTTL = 60 * time.Second

// modelsCacheEntry 一次成功聚合的结果（global_source 一并冻结——它描述的就是
// 这份目录的来源，目录换源缓存必须跟着失效）。
type modelsCacheEntry struct {
	models       []map[string]any
	globalSource string
}

// loginSession 进行中的 OAuth 会话：创建时刻 + realm（cn/global，用于落盘与端点切换）。
type loginSession struct {
	created time.Time
	realm   string // "cn" / "global"，缺省 cn
	// site 登录站点（cn/intl/workbuddy，对齐官方域表）。决定 poll 用哪套端点：
	// 国际域 codebuddy.ai 与 workbuddy.ai 同后端不同主机，混用会把请求打到非签发域。
	// 空 = 老会话/未指定，按 cn 处理（siteOrDefault 归一）。
	site string
	// proxyID 本次登录出站钉住的号池节点（空 = 直连）。登录开始时选一次、poll 的
	// 三个端点都用它，账号落盘后再写成该号的固定绑定（见 bindLoginProxy）：加号用的
	// 出口与之后做任务用的出口必须是同一条，否则「先在这条 IP 上注册、再换一条用」
	// 本身就是风控眼里的强关联信号，也查不出这号是哪个出口注册的。
	proxyID string
	// proxyDirect 加号时用户显式选了「直连」：账号落盘后写成 direct 绑定。
	// 与「池里没有节点/开关关闭所以直连」区分开——后者不写绑定，保留默认规则。
	proxyDirect bool
	// proxyAuto 登录出口是自动挑选/按地区分配出来的：落盘绑定带 auto=true，
	// 开启 rebind_minutes 时允许自动改绑；手动指定节点为 false。
	proxyAuto bool
	// proxyRegion 加号时用户选了「固定地区」：落盘为 region 绑定，节点故障时
	// 只在本地区内自动换节点。
	proxyRegion string
	// processing 该 state 正在落盘（含签到/余额校验等副作用）。前端每 3s 轮询，而成功
	// 分支的副作用可能耗时数秒：没有这个闸门，第二个并发 poll 会把整段流程再跑一遍。
	processing bool
	// lastMsg 上一次落日志的上游结果。前端每 3s 一轮、最长 loginTTL，逐轮记日志会
	// 把 15 分钟刷成 300 行，真正的一次性错误反被淹掉；只在结果变化时记一行。
	lastMsg string
}

// New 构建面板。
func New(cfg Config) *Panel {
	if cfg.RedisMode == "" {
		cfg.RedisMode = "noop"
	}
	p := &Panel{
		cfg:          cfg,
		mux:          http.NewServeMux(),
		started:      time.Now(),
		logs:         NewRing(500),
		logins:       map[string]loginSession{},
		errAcks:      NewErrorAckStore(cfg.ErrorAckFile),
		errCache:     map[string]*errSummaryCache{},
		login:        newLoginLimiter(),
		passwordHash: cfg.PasswordHash,
		verified:     map[[32]byte]struct{}{},
		// 热重载（issue #199）：默认 2 次连续缺席才删；间隔由 main 按 config 注入。
		reloadDeleteConfirm: 2,
		reloadMissing:       map[string]int{},
	}
	p.routes()
	return p
}

// Logs 返回日志环形缓冲（main 经 MultiWriter 镜像 log 与 chat 表格日志进来）。
func (p *Panel) Logs() *Ring { return p.logs }

// currentPasswordHash 当前生效的面板口令信封（读锁保护）。
func (p *Panel) currentPasswordHash() string {
	p.pwMu.RLock()
	defer p.pwMu.RUnlock()
	return p.passwordHash
}

// SetPasswordHash 热更新面板口令信封（面板「配置」页保存后由 main 调用）。
//
// 同时清空已验证 token 缓存：旧口令签发的 Bearer 立刻失效，必须重新过 PBKDF2。
// h 为空 = 取消口令（回落 api_key 模式；此时 /panel/api/* 只允许回环直连，见 ServeHTTP）。
func (p *Panel) SetPasswordHash(h string) {
	p.pwMu.Lock()
	p.passwordHash = h
	p.pwMu.Unlock()
	p.verifiedMu.Lock()
	p.verified = map[[32]byte]struct{}{}
	p.verifiedMu.Unlock()
}

// SetBaseContext 注入服务生命周期 ctx（main 在信号 ctx 建立后调用）。
func (p *Panel) SetBaseContext(ctx context.Context) {
	if ctx == nil {
		return
	}
	p.baseCtxMu.Lock()
	p.baseCtx = ctx
	p.baseCtxMu.Unlock()
}

// baseContext 返回服务生命周期 ctx；未注入时退回 Background（测试/嵌入用法）。
func (p *Panel) baseContext() context.Context {
	p.baseCtxMu.RLock()
	ctx := p.baseCtx
	p.baseCtxMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
