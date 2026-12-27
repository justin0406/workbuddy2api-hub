// Package usage 记录并聚合逐请求 token 用量，供面板「用量」视图展示。
//
// 与 internal/pool 的 TokenUsage 的区别：
//   - pool 的 TokenUsage 是**每账号一个累计计数器**，只保留总量与「最近一次」，
//     没有时间维度，也无法按模型/时间下钻；
//   - 本包按 (时间片, realm, uid, model, rate) 分桶累计，因此可以出「今天各模型各用了多少」
//     「这一小时 prompt 涨得多快」这类问题，且能长期保留。
//
// 保留策略（分片粒度自动降级，总量因此有界）：
//   - 近 hourlyKeep 小时内：小时桶（细粒度，看尖峰）
//   - 更早：折叠为日桶
//   - 日桶保留 dayKeep（默认 400 天）：超出即淘汰，内存与落盘体积因此有上界。
//     取舍见 dayKeep 的注释——预测与统计回看多远的数据。
//
// 落盘：按本地日历日分片到 data/usage-YYYYMMDD.json（只重写变脏的日期分片），
// 分片文件保留最近 shardKeepDays 天（默认 14，WB2A_USAGE_SHARD_DAYS 可调）；
// 更早的日桶（受 dayKeep 约束）与无法解析时间的脏桶冷存回 data/usage.json
// （旧版单文件格式），所以 dayKeep=400 天的「同比」报表口径不变，旧 usage.json
// 也在启动时照常读入。原子替换 + 防抖刷新（默认 30s），重启不丢。
// 桶数上界 ≈ 账号数 × 模型数 × (hourlyKeep + dayKeep 天数)，实测单桶约 90 字节。
package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/safefile"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// hourlyKeep 小时桶的保留时长；超出后折叠为日桶。
//
// 旧值 90 天：小时桶 = 账号数 × 模型数 × 2160 小时，几十个号就能把 40 万桶的上限打满
// （≈130MB 常驻），而预测层只看撞线前 72h、面板小时级曲线也没人翻三个月前。
// 取 72h：覆盖「今天/昨天/前天」的预测样本与周内尖峰对比；更早的由日桶（dayKeep）保留。
// var 而非 const：测试要调小才能覆盖折叠路径。
var hourlyKeep = 72 * time.Hour

// dayKeep 日桶的保留时长；超出即淘汰（内存与落盘同时收缩）。
//
// 取舍：日桶此前**永不淘汰**，桶数 = 账号数 × 模型数 × 已过天数，内存与
// data/usage.json 体积随运行时间单调增长，没有上界。
//   - 预测层（internal/predict）只看撞线事件往前 72h + 24h 窗口样本；
//   - 面板统计的「全部历史」口径看长期趋势，一年多的日粒度足够回答
//     「去年同月用了多少」，再早的日粒度基本没人查；
//   - 需要永久留存的口径走请求归档（reqlog），不靠用量桶。
//
// 所以取 400 天：覆盖「去年同月 / 同比」这类最远的回看，又给总量一个硬上界。
// var 而非 const：测试要把它调小才能覆盖淘汰路径。
var dayKeep = 400 * 24 * time.Hour

// rollupEvery 后台折叠/淘汰的最小间隔。Rollup 是 O(桶数) 的全量扫描，不能每 30s
// 跟着落盘 tick 跑；小时桶按 hourlyKeep（72h）保留、精确到小时，小时级触发绰绰有余。
// 桶数超 maxBuckets 时不看这个间隔，立即折（硬上限优先）。
const rollupEvery = time.Hour

// shardKeepDays 按天分片文件保留的天数（含今天），默认 14。
//
// 分片只承载「最近 N 个本地日历日」的桶（小时桶 + 日桶）；比这更早的日桶会
// 移到冷存文件 usage.json 里继续保留到 dayKeep（400 天），所以缩短分片窗口
// 不会缩短报表可回看的历史。var 而非 const：测试要把它调小才能覆盖清理路径；
// WB2A_USAGE_SHARD_DAYS（>0 生效）让线上可按磁盘/文件数预算调整。
var shardKeepDays = 14

// flushInterval 防抖落盘间隔。
const flushInterval = 30 * time.Second

// maxBuckets 桶数硬上限。超过时立即触发一次折叠，避免异常流量把内存/文件撑爆。
//
// 旧值 40 万（单桶约 90B 落盘、内存里更大）≈130MB 常驻，对 407MB 的小机器是灾难。
// 取 2 万：约 2–4MB 落盘、内存十 MB 量级，由内存预算反推；可用环境变量
// WB2A_USAGE_MAX_BUCKETS 覆盖（>0 生效）。注意上限只靠「折叠小时桶」回收——
// 日桶要守 dayKeep（400 天同比口径），若 (账号×模型×天数) 本身超过上限，折叠无从下手，
// 此时只会打 WARN（见 Rollup）。
// var 而非 const：测试要把它调小才能覆盖该守卫。
var maxBuckets = 20_000

func init() {
	if v := strings.TrimSpace(os.Getenv("WB2A_USAGE_MAX_BUCKETS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxBuckets = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("WB2A_USAGE_SHARD_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			shardKeepDays = n
		}
	}
}

// hourLayout / dayLayout 分片键的时间格式（CST 固定时区，与调度/用量「今天」口径一致）。
const (
	hourLayout = "2006-01-02T15"
	dayLayout  = "2006-01-02"
)

// fileVersion 是 usage 落盘文件（分片与冷存 usage.json）的当前格式版本。
// 版本 2 增加积分观测字段，版本 3 增加模型生效倍率分区，版本 4 增加前缀缓存
// 命中/未命中累计，版本 5 按天分片（多了 day 字段，桶结构不变）；
// 旧版本缺失字段按零值加载，旧数据不会丢弃。
const fileVersion = 5

// bucket 一个 (时间片, realm, uid, model, rate) 的累计量。
// JSON 字段名刻意取短，因为桶数量会随时间增长。
type bucket struct {
	Scope string `json:"s"` // "h:2006-01-02T15" 或 "d:2006-01-02"
	Realm string `json:"r"`
	UID   string `json:"u"`
	Model string `json:"m"`
	// Rate 请求时生效的积分倍率（规范化数值；旧桶为空）。上游 PR #69 引入：
	// 同一模型不同倍率档分开聚合，才能算准「这段倍率下的积分/Token」。
	Rate  string  `json:"x,omitempty"`
	Req   int64   `json:"q"`  // 请求数（含失败）
	Err   int64   `json:"e"`  // 失败数
	PT    int64   `json:"p"`  // prompt tokens
	CT    int64   `json:"c"`  // completion tokens
	TT    int64   `json:"t"`  // total tokens（上游给什么用什么的合计）
	CH    int64   `json:"ch"` // prompt 缓存命中 token
	CM    int64   `json:"cm"` // prompt 缓存未命中 token
	LatMs int64   `json:"l"`  // 延迟累计（ms）
	LatN  int64   `json:"ln"` // 延迟样本数
	TPS   float64 `json:"v"`  // 吐字速率累计
	TPSN  int64   `json:"vn"` // 速率样本数
	// CR 本片实测扣费积分（上游末帧 usage.credit 累计）。仅统计拿到 credit 的请求：
	// 免费/限免请求记 0，没观测到 credit 的请求不参与，避免把"没测到"算成"没花钱"。
	CR float64 `json:"cr"`
	// CRN/CRT 同一次请求同时拿到 credit 与 token 的样本数/Token 合计（换算比例分母）。
	CRN int64 `json:"cn,omitempty"`
	CRT int64 `json:"ct,omitempty"`
}

// file 落盘结构。
type file struct {
	Version int    `json:"version"`
	Saved   string `json:"saved"`
	// Day 是按天分片文件名里的本地日历日（"2006-01-02"）；冷存 usage.json
	// （旧格式）没有这个字段，为空。
	Day     string   `json:"day,omitempty"`
	Buckets []bucket `json:"buckets"`
}

// Recorder 并发安全的用量记录器。
type Recorder struct {
	mu sync.Mutex
	// flushMu 把「快照 → 清 dirty → 写盘」串成一段临界区。
	//
	// 只有 mu 是不够的：快照与清 dirty 虽然原子，但写盘在锁外——后台 30s flush
	// 与面板 Save 并发时，先快照的那次可能**后**落盘，把更新的数据覆盖掉
	//（磁盘停在旧快照、内存已前进）。flushMu 保证落盘顺序与快照顺序一致。
	// 锁序：flushMu → mu（Add/Rollup/Snapshot 只拿 mu，不会与本锁成环）。
	flushMu sync.Mutex
	path    string
	buckets map[string]*bucket // key: scope|realm|uid|model|rate
	// byDay 按本地日历日（"2006-01-02"，无法解析日的脏桶归 ""）二级索引桶 key：
	// flush 只遍历 dirtyShards 涉及日期的桶，不再在锁内全桶扫描 + time.Parse。
	// 与 buckets 同受 mu 保护；Add 只追加当天索引，Rollup/load 整表重建。
	byDay map[string]map[string]struct{}
	// summary 是增量维护的 (时间片, realm, uid, model) 汇总，见 summary.go。
	// 与 buckets 同受 mu 保护；Add 同步更新，Rollup/load 整表重建。
	summary map[string]*scopeSummary

	// 分片落盘状态（同受 mu 保护）：
	//   - dirtyShards：需要重写的日期分片（"2006-01-02"）
	//   - archiveDirty：冷存 usage.json 需要重写
	//   - shardCutoff：当前分片窗口下界（含），早于它的桶归冷存
	//   - shardPrune：窗口滚动后，需要删除早于 shardCutoff 的旧分片文件
	dirtyShards  map[string]bool
	archiveDirty bool
	shardCutoff  string
	shardPrune   bool
	dirty        bool
	started      time.Time
	// lastRollup 上次 Rollup 的时刻（仅用于后台节流）。
	lastRollup time.Time
	// warnedOverCap 日桶本身超上限的 WARN 只打一次（否则每 30s 刷屏）。
	warnedOverCap bool

	// version 每次桶集合变化（Add 新建桶 / Rollup 折叠或淘汰 / load）自增。
	// ModelIndex 的缓存据此判断「桶没变就不必重建」。
	version int64

	// idxMu 保护 ModelIndex 缓存。锁序：idxMu → mu（与 flushMu → mu 同向，不成环）。
	idxMu  sync.Mutex
	idx    *ModelIndex
	idxAt  time.Time
	idxVer int64

	// 落盘失败观测（进 Snapshot，面板可见「用量文件已 N 轮没写成功」）：
	// 失败计数 + 最近一次错误。dirty 在失败后立即置回 true，等下个 tick 重试。
	lastErr       string
	failedFlushes int

	// aliasMerge 统计层模型别名归并（默认关，见 SetAliasMerge）：聚合时把
	// models.aliases 里的客户端名并到它指向的真实模型。只影响报表口径，
	// 不改桶的存储键——开关随时关掉，历史数据立即按原样呈现。
	aliasMerge func(realm, model string) string

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// New 创建记录器。path 为空时禁用落盘（纯内存，测试用）。
func New(path string) *Recorder {
	r := &Recorder{
		path:        path,
		buckets:     make(map[string]*bucket),
		byDay:       make(map[string]map[string]struct{}),
		summary:     make(map[string]*scopeSummary),
		dirtyShards: make(map[string]bool),
		shardCutoff: shardCutoffDay(time.Now()),
		started:     time.Now(),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	if path != "" {
		if err := r.load(); err != nil {
			log.Printf("[usage] 读取 %s 失败（从零开始）: %v", path, err)
		}
	}
	return r
}

// Start 启动后台防抖落盘与折叠。Stop 前一直运行。
func (r *Recorder) Start() {
	go func() {
		defer close(r.done)
		t := time.NewTicker(flushInterval)
		defer t.Stop()
		for {
			select {
			case <-r.stop:
				r.flush(true)
				return
			case <-t.C:
				r.mu.Lock()
				n := len(r.buckets)
				last := r.lastRollup
				r.mu.Unlock()
				// 桶数超硬上限立即折；否则按 rollupEvery 节流。
				// 此前只在超限时折，等于小时桶永远不折叠、日桶永不淘汰——
				// 保留策略整条是空转的。
				if n > maxBuckets || last.IsZero() || time.Since(last) >= rollupEvery {
					r.Rollup(time.Now())
				}
				r.flush(false)
			}
		}
	}()
}

// Stop 停止后台循环并做最后一次落盘。
func (r *Recorder) Stop() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

// Delta 一次请求尝试的用量增量（与 pool.TokenUsageDelta 同形，避免包间依赖）。
type Delta struct {
	PromptTokens     int64
	HasPromptTokens  bool
	CompletionTokens int64
	HasCompletion    bool
	TotalTokens      int64
	HasTotal         bool
	LatencyMs        int64
	HasLatency       bool
	TokensPerSecond  float64
	HasTPS           bool
	// 上游 usage 的 prompt 缓存命中/未命中 token。
	CacheHitTokens  int64
	CacheMissTokens int64
	HasCache        bool
	// 上游末帧 usage.credit：本次请求的真实扣费积分。没观测到 → HasCredit=false，
	// 该次不参与积分累计（与 token 的"有就给"同口径）。
	Credit    float64
	HasCredit bool
	// ModelRate 请求时生效的积分倍率（规范化数值文本；目录缓存取不到则为空）。
	ModelRate string
}

// Add 记录一次请求尝试。
//
// ok=false 表示该次尝试失败（传输错误 / 上游 >=400 / 解析失败）。失败尝试通常
// 没有 usage，但**仍要计入请求数与失败数**——重试放大正是靠这一列才看得出来。
func (r *Recorder) Add(now time.Time, realm, uid, model string, d Delta, ok bool) {
	if r == nil {
		return
	}
	if realm == "" {
		realm = "cn"
	}
	if model == "" {
		model = "(unknown)"
	}
	// 入桶前归一到 CST（internal/cst，固定 UTC+8，与调度/任务历史/日志按天切日同口径）：
	// 读侧（Rollup / 查询 / 日志回读）一律用 time.ParseInLocation(..., cst.Loc) 还原，写侧若带着别的时区的时间戳，
	// 同一个物理时刻会落进不同的小时键——跨日边界上表现为「昨天的桶里出现今天的量」
	// 或两份本该合并的记录被拆开。
	// 当前 4 个调用点都传 time.Now()，所以这是防御性加固而非在修活跃缺陷；
	// 但入参是公开 API 的一部分，交给调用方决定时区迟早会被误用。
	now = now.In(cst.Loc)
	scope := "h:" + now.Format(hourLayout)
	key := scope + "|" + realm + "|" + uid + "|" + model + "|" + d.ModelRate

	// 先算出本次请求的增量（一个只带数值的临时桶），再同时并入原始桶与增量
	// 汇总——两条路径用同一份增量，口径不会漂。
	var inc bucket
	inc.Req = 1
	if !ok {
		inc.Err = 1
	}
	if d.HasPromptTokens {
		inc.PT = d.PromptTokens
	}
	if d.HasCompletion {
		inc.CT = d.CompletionTokens
	}
	if d.HasTotal {
		inc.TT = d.TotalTokens
	} else if d.HasPromptTokens || d.HasCompletion {
		// 上游没给 total：用 pt+ct 兜底，保证总量口径连续。
		inc.TT = d.PromptTokens + d.CompletionTokens
	}
	if d.HasCredit {
		inc.CR = d.Credit
		inc.CRN = 1
		// 比例只使用同一次请求同时具备 credit 与 token 的样本，避免把
		// 仅 token 的旧记录或仅 credit 的观测混进分母。
		if d.HasTotal {
			inc.CRT = d.TotalTokens
		} else if d.HasPromptTokens || d.HasCompletion {
			inc.CRT = d.PromptTokens + d.CompletionTokens
		}
	}
	if d.HasLatency {
		inc.LatMs = d.LatencyMs
		inc.LatN = 1
	}
	if d.HasTPS {
		inc.TPS = d.TokensPerSecond
		inc.TPSN = 1
	}
	if d.HasCache {
		inc.CH = d.CacheHitTokens
		inc.CM = d.CacheMissTokens
	}

	day := now.Format(dayLayout)
	r.mu.Lock()
	defer r.mu.Unlock()

	b := r.buckets[key]
	isNew := false
	if b == nil {
		b = &bucket{Scope: scope, Realm: realm, UID: uid, Model: model, Rate: d.ModelRate}
		r.buckets[key] = b
		r.byDayAddLocked(day, key)
		isNew = true
	}
	wasCredit := b.CRN > 0
	b.merge(&inc)
	r.addSummaryLocked(b, &inc, isNew, wasCredit)
	r.markDirtyLocked(day)
	r.dirty = true
	r.version++ // 桶内容变了：ModelIndex 缓存据此失效
}

// merge 把 o 的全部数值累计量并入 b（不改 Scope/Realm/UID/Model/Rate 等标识字段）。
func (b *bucket) merge(o *bucket) {
	b.Req += o.Req
	b.Err += o.Err
	b.PT += o.PT
	b.CT += o.CT
	b.TT += o.TT
	b.CH += o.CH
	b.CM += o.CM
	b.CR += o.CR
	b.CRN += o.CRN
	b.CRT += o.CRT
	b.LatMs += o.LatMs
	b.LatN += o.LatN
	b.TPS += o.TPS
	b.TPSN += o.TPSN
}

// Rollup 把超出 hourlyKeep 的小时桶折叠为日桶（按本地日历日）；桶数超 maxBuckets
// 时额外从最旧的小时桶开始折（否则那个硬上限是空转，见下）；再把超出 dayKeep 的
// 日桶淘汰掉（内存与落盘体积因此有上界）。
// 幂等：同一小时反复折叠不会重复计数（先累加再删源桶）；淘汰只删不改，重复调用
// 不会动还在保留期内的桶。
func (r *Recorder) Rollup(now time.Time) {
	if r == nil {
		return
	}
	cutoff := now.Add(-hourlyKeep)
	dayCutoff := now.Add(-dayKeep)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastRollup = now

	type move struct {
		from, to string
		ts       time.Time
	}
	// 候选 = 全部小时桶（该不该折在下面的应用循环里判：年龄达标 或 桶数超硬上限）。
	// 上限是硬性的：Start 的守卫超限时调的就是本函数，只折到龄的桶在异常流量下
	// 永远折不下来（新桶都在保留窗口内）——那守卫等于空转。
	// 天花板：若每个 (账号,模型,倍率) 每小时都唯一，折叠无损但降不下来，这种情况
	// 只能靠保留策略兜（无损折叠换不来更小的上界）。
	var cand []move
	for k, b := range r.buckets {
		if !strings.HasPrefix(b.Scope, "h:") {
			continue
		}
		ts, err := time.ParseInLocation(hourLayout, strings.TrimPrefix(b.Scope, "h:"), cst.Loc)
		if err != nil {
			continue
		}
		day := "d:" + ts.Format(dayLayout)
		cand = append(cand, move{k, day + "|" + b.Realm + "|" + b.UID + "|" + b.Model + "|" + b.Rate, ts})
	}
	sort.Slice(cand, func(i, j int) bool { return cand[i].ts.Before(cand[j].ts) })
	folded := 0
	for _, m := range cand {
		src := r.buckets[m.from]
		if src == nil {
			continue
		}
		// 没到龄且桶数没超限 → 保留细粒度；超限时逐个折最旧的，直到回到上限内
		// （折一个不一定减少总量：目标日桶可能是新建的，所以按当前桶数判而非折叠次数）。
		if !m.ts.Before(cutoff) && len(r.buckets) <= maxBuckets {
			continue
		}
		dst := r.buckets[m.to]
		if dst == nil {
			cp := *src
			cp.Scope = strings.SplitN(m.to, "|", 2)[0]
			dst = &cp
			r.buckets[m.to] = dst
		} else {
			dst.merge(src)
		}
		delete(r.buckets, m.from)
		day := m.ts.Format(dayLayout)
		r.byDayDelLocked(day, m.from)
		r.byDayAddLocked(day, m.to)
		// 折叠只改「小时桶 → 同一天的日桶」，脏的日期分片就是这一天。
		r.markDirtyLocked(day)
		folded++
	}
	if folded > 0 {
		r.dirty = true
		r.version++
		log.Printf("[usage] 折叠 %d 个小时桶为日桶（保留 %v 细粒度，现 %d 桶）", folded, hourlyKeep, len(r.buckets))
	}

	// 日桶淘汰：超出 dayKeep 的整日桶直接删。删掉即从下一次落盘里消失，磁盘同步收缩。
	// 只淘汰「解析得出时间且确实超期」的桶——脏 scope（解析失败）一律留着，
	// 免得把无法判断年龄的数据当垃圾清掉。
	// 淘汰不改变统计语义：超出保留期的查询本来就查不到桶，返回空/零即可，
	// 不报错也不 panic（SnapshotWindow / ModelWindow 都是「桶不在就不计入」）。
	evicted := 0
	for k, b := range r.buckets {
		if !strings.HasPrefix(b.Scope, "d:") {
			continue
		}
		ts, err := time.ParseInLocation(dayLayout, strings.TrimPrefix(b.Scope, "d:"), cst.Loc)
		if err != nil {
			continue
		}
		if ts.Before(dayCutoff) {
			delete(r.buckets, k)
			day := ts.Format(dayLayout)
			r.byDayDelLocked(day, k)
			r.markDirtyLocked(day)
			evicted++
		}
	}
	if evicted > 0 {
		r.dirty = true
		r.version++
		log.Printf("[usage] 淘汰 %d 个超期日桶（保留最近 %v，现 %d 桶）", evicted, dayKeep, len(r.buckets))
	}
	if folded > 0 || evicted > 0 {
		// 汇总与按日索引依赖桶集合；结构变化后整表重建（Add 的增量路径不受影响）。
		// 重建同时兜住绕过 Add 直接改 buckets 的调用方。
		r.rebuildSummaryLocked()
		r.rebuildByDayLocked()
	}
	// 分片窗口随本地日历日滚动：跨出窗口的桶归冷存，旧分片文件待 flush 删除。
	r.rotateShardsLocked(now)
	// 上限只靠折叠小时桶回收；日桶要守 dayKeep（同比口径），折不动就是折不动。
	// 这里明确说出来，免得运维以为「配了上限就一定不超」。
	if len(r.buckets) > maxBuckets && !r.warnedOverCap {
		r.warnedOverCap = true
		log.Printf("WARN: [usage] 桶数 %d 超过上限 %d，但只剩日桶（受 dayKeep=%v 约束，折叠无法回收）——如需硬约束请调小 WB2A_USAGE_MAX_BUCKETS 或缩短 dayKeep",
			len(r.buckets), maxBuckets, dayKeep)
	}
}

// ---------------------------------------------------------------- 持久化 ----
//
// 落盘布局（目录 = r.path 的目录）：
//   - usage-YYYYMMDD.json：按本地日历日分片，承载该日 >= shardCutoff 的桶
//     （小时桶 + 已折叠日桶）。flush 只重写变脏的日期分片，不再每 30s 全量
//     序列化所有桶。
//   - usage.json：冷存（沿用旧单文件格式，version 5）。承载早于 shardCutoff 的
//     桶与无法按日期归类的脏 scope 桶。它同时就是旧版升级时的历史来源，启动
//     时照旧读入；dayKeep（400 天）的日桶继续保留在这里。
//
// 一天跨出分片窗口时 Rollup 前移 shardCutoff：内存桶按新窗口重新分区，冷存
// 在 flush 时重写并删除旧分片。为防「写完冷存、删旧分片前崩溃」与「旧文件比
// 某个分片更新」两类恢复场景，加载时按天比较两个来源的 saved 时间，取较新
// 的那份；同一天两个来源都在只应出现在崩溃窗口。

const shardFilePrefix = "usage-"

// shardPathFor 返回 path（usage.json）同目录下某日分片的路径。
func shardPathFor(path, day string) string {
	return filepath.Join(filepath.Dir(path), shardFilePrefix+day+".json")
}

// parseShardName 从文件名解析分片日期；不是本包的分片名返回 false。
func parseShardName(name string) (string, bool) {
	if !strings.HasPrefix(name, shardFilePrefix) || !strings.HasSuffix(name, ".json") {
		return "", false
	}
	day := strings.TrimSuffix(strings.TrimPrefix(name, shardFilePrefix), ".json")
	if len(day) != len(dayLayout) {
		return "", false
	}
	ts, err := time.ParseInLocation(dayLayout, day, cst.Loc)
	if err != nil || ts.Format(dayLayout) != day {
		return "", false
	}
	return day, true
}

// shardCutoffDay 是按 shardKeepDays 算出的分片窗口下界（CST 日历日，含当天）。
func shardCutoffDay(now time.Time) string {
	n := shardKeepDays
	if n < 1 {
		n = 1
	}
	return now.In(cst.Loc).AddDate(0, 0, -(n - 1)).Format(dayLayout)
}

// byDayAddLocked 把桶 key 挂到某自然日的二级索引。调用方必须持 mu。
func (r *Recorder) byDayAddLocked(day, key string) {
	if r.byDay == nil {
		r.byDay = make(map[string]map[string]struct{})
	}
	set := r.byDay[day]
	if set == nil {
		set = make(map[string]struct{})
		r.byDay[day] = set
	}
	set[key] = struct{}{}
}

// byDayDelLocked 从某自然日的二级索引移除桶 key。调用方必须持 mu。
func (r *Recorder) byDayDelLocked(day, key string) {
	if set := r.byDay[day]; set != nil {
		delete(set, key)
		if len(set) == 0 {
			delete(r.byDay, day)
		}
	}
}

// rebuildByDayLocked 按 buckets 全量重建按日索引（小时级 Rollup/load 调用）。
func (r *Recorder) rebuildByDayLocked() {
	byDay := make(map[string]map[string]struct{}, len(r.byDay))
	for key, b := range r.buckets {
		day, ok := bucketDay(b.Scope)
		if !ok {
			day = ""
		}
		set := byDay[day]
		if set == nil {
			set = make(map[string]struct{})
			byDay[day] = set
		}
		set[key] = struct{}{}
	}
	r.byDay = byDay
}

// shardBucketsLocked 取某自然日索引下的桶快照。调用方必须持 mu。
func (r *Recorder) shardBucketsLocked(day string) []bucket {
	keys := r.byDay[day]
	if len(keys) == 0 {
		return nil
	}
	out := make([]bucket, 0, len(keys))
	for key := range keys {
		if b := r.buckets[key]; b != nil {
			out = append(out, *b)
		}
	}
	return out
}

// coldBucketsLocked 取窗口外（含无法归日的脏桶）的桶快照。调用方必须持 mu。
func (r *Recorder) coldBucketsLocked(cutoff string) []bucket {
	var out []bucket
	for day, keys := range r.byDay {
		if day != "" && day >= cutoff {
			continue
		}
		for key := range keys {
			if b := r.buckets[key]; b != nil {
				out = append(out, *b)
			}
		}
	}
	return out
}

// markDirtyLocked 标记某个本地日历日（或无法归日）的数据需要落盘。
func (r *Recorder) markDirtyLocked(day string) {
	if day != "" && day >= r.shardCutoff {
		r.dirtyShards[day] = true
		return
	}
	r.archiveDirty = true
}

// rotateShardsLocked 滚动分片窗口（由 Rollup(now) 调用）：前移下界，重标脏
// 新窗口内的所有日期分片，并让冷存与旧分片待重写/清理。
func (r *Recorder) rotateShardsLocked(now time.Time) {
	cutoff := shardCutoffDay(now)
	if cutoff == r.shardCutoff {
		return
	}
	movedBack := cutoff < r.shardCutoff
	r.shardCutoff = cutoff
	dirty := make(map[string]bool, len(r.dirtyShards))
	for day := range r.dirtyShards {
		if day >= cutoff {
			dirty[day] = true
		}
	}
	archiveDirty := r.archiveDirty
	// 用按日索引重标：不再逐桶 time.Parse 判断归属。
	for day, keys := range r.byDay {
		if len(keys) == 0 {
			continue
		}
		if day != "" && day >= cutoff {
			dirty[day] = true
		} else {
			archiveDirty = true
		}
	}
	if movedBack {
		// 窗口往回挪（测试/手工调整）时冷存里可能有已不属冷存的日期，必须重写。
		archiveDirty = true
	}
	r.dirtyShards = dirty
	r.archiveDirty = archiveDirty
	r.shardPrune = true
	log.Printf("[usage] 分片窗口滚动到 %s 起（保留 %d 天）", cutoff, shardKeepDays)
}

// readUsageFile 读一个落盘文件；不存在返回 (nil, nil)。
func readUsageFile(path string) (*file, error) {
	// safefile.Read：正文坏（掉电留全 0、被截断）时回退 .bak，统计不归零。
	raw, err := safefile.Read(path, nil)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// savedTime 解析落盘文件的 saved。
func savedTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t
}

func (r *Recorder) load() error {
	dir := filepath.Dir(r.path)
	r.shardCutoff = shardCutoffDay(time.Now())

	legacy, legacyErr := readUsageFile(r.path)
	if legacyErr != nil {
		log.Printf("[usage] 忽略无法读取的旧文件 %s: %v", r.path, legacyErr)
	}
	legacySaved := time.Time{}
	if legacy != nil {
		legacySaved = savedTime(legacy.Saved)
	}

	// 读全部分片（不先按窗口过滤：窗口外的分片可能还没完成冷存搬迁，先读进
	// 来再按窗口/保留策略处理，不丢数据）。
	type shardRead struct {
		f     *file
		saved time.Time
	}
	shards := map[string]shardRead{}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseShardName(e.Name())
		if !ok {
			continue
		}
		path := filepath.Join(dir, e.Name())
		f, rerr := readUsageFile(path)
		if rerr != nil {
			log.Printf("[usage] 忽略无法读取的分片 %s: %v", path, rerr)
			continue
		}
		if f == nil {
			continue
		}
		if f.Day != "" && f.Day != day {
			log.Printf("[usage] 分片 %s 的 day=%q 与文件名不符，按文件名 %s 处理", path, f.Day, day)
		}
		shards[day] = shardRead{f: f, saved: savedTime(f.Saved)}
	}

	// 旧文件按日期分组；解析不出日期的脏 scope 只可能来自旧文件。
	legacyByDay := map[string][]bucket{}
	var legacyNoDay []bucket
	if legacy != nil {
		for _, b := range legacy.Buckets {
			if day, ok := bucketDay(b.Scope); ok {
				legacyByDay[day] = append(legacyByDay[day], b)
			} else {
				legacyNoDay = append(legacyNoDay, b)
			}
		}
	}

	add := func(b bucket) {
		bb := b
		key := b.Scope + "|" + b.Realm + "|" + b.UID + "|" + b.Model + "|" + b.Rate
		r.buckets[key] = &bb
		day, ok := bucketDay(b.Scope)
		if !ok {
			day = ""
		}
		r.byDayAddLocked(day, key)
	}
	// 同一天两个来源都在只应出现在崩溃窗口：比较 saved，取更新的那份。
	usedShard := map[string]bool{}
	for day, sr := range shards {
		lb := legacyByDay[day]
		if len(lb) > 0 && legacySaved.After(sr.saved) {
			for _, b := range lb {
				add(b)
			}
			continue
		}
		for _, b := range sr.f.Buckets {
			add(b)
		}
		usedShard[day] = true
	}
	for day, lb := range legacyByDay {
		if _, ok := shards[day]; ok {
			continue
		}
		for _, b := range lb {
			add(b)
		}
	}
	for _, b := range legacyNoDay {
		add(b)
	}

	// 迁移/恢复后的写回标记：
	//   - 窗口内、却由旧文件（没有可用分片）承载的日期 → 需要写分片；
	//   - 窗口外、却由分片承载的日期 → 需要并入冷存；
	//   - 窗口外还留着分片文件 → 待清理。
	for day := range legacyByDay {
		if usedShard[day] {
			continue
		}
		if day >= r.shardCutoff {
			r.dirtyShards[day] = true
		} else {
			// 窗口外、仅由旧单文件承载的历史日桶：Save()/flush(false) 也必须写回冷存。
			r.archiveDirty = true
		}
	}
	for day := range shards {
		if day < r.shardCutoff {
			r.shardPrune = true
			if usedShard[day] {
				r.archiveDirty = true
			}
		}
	}

	r.rebuildSummaryLocked()
	r.version++
	log.Printf("[usage] 已恢复 %d 个用量桶（%d 个分片 + %s）", len(r.buckets), len(shards), r.path)
	return nil
}

// markShardFailed 把写失败的分片日期重新标脏，等下个 tick 重试。
func (r *Recorder) markShardFailed(day string) {
	r.mu.Lock()
	if r.dirtyShards == nil {
		r.dirtyShards = make(map[string]bool)
	}
	r.dirtyShards[day] = true
	r.mu.Unlock()
}

// pruneShards 删除早于 cutoff 的旧分片文件（冷存已落盘之后再调）。
func (r *Recorder) pruneShards(cutoff string) error {
	dir := filepath.Dir(r.path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var firstErr error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseShardName(e.Name())
		if !ok || day >= cutoff {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
		// 分片自己的 .bak 也一起清掉，免得已过期的桶在备份里长期滞留。
		_ = os.Remove(safefile.Bak(p))
	}
	return firstErr
}

func (r *Recorder) flush(force bool) {
	if r == nil || r.path == "" {
		return
	}
	// flushMu 覆盖「快照 + 清 dirty + 写盘」整段：快照顺序必须等于落盘顺序。
	// 没有它时，后台 30s flush 先快照、面板 Save 后快照但先写完，慢的那次把
	// 更新的数据从磁盘上覆盖掉（内存是对的、磁盘停在旧快照，崩溃即丢数据）。
	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	r.mu.Lock()
	// full = 强制落盘整份（Save/Stop），或只剩聚合脏标记（外部直接改桶的兜底）。
	full := force || (r.dirty && len(r.dirtyShards) == 0 && !r.archiveDirty && !r.shardPrune)
	if !full && !r.dirty && len(r.dirtyShards) == 0 && !r.archiveDirty && !r.shardPrune {
		r.mu.Unlock()
		return
	}
	cutoff := r.shardCutoff
	writeDays := map[string]bool{}
	if full {
		for day, keys := range r.byDay {
			if day != "" && day >= cutoff && len(keys) > 0 {
				writeDays[day] = true
			}
		}
	}
	archiveDirty := r.archiveDirty
	for day := range r.dirtyShards {
		if day < cutoff {
			// 窗口已挪走却还标着分片脏：该日数据现在归冷存。
			archiveDirty = true
			continue
		}
		writeDays[day] = true
	}
	var archiveData []bucket
	if full || archiveDirty {
		archiveData = r.coldBucketsLocked(cutoff)
	}
	// 首次迁移或整份保存时，冷存里若有历史桶也要写（空冷存不造空文件）。
	if full && len(archiveData) > 0 {
		archiveDirty = true
	}
	// 只按写完日期遍历对应分片（非 full 时只涉及 dirtyShards 的日期）。
	shardData := make(map[string][]bucket, len(writeDays))
	for day := range writeDays {
		shardData[day] = r.shardBucketsLocked(day)
	}
	prune := r.shardPrune
	r.dirtyShards = make(map[string]bool)
	r.archiveDirty = false
	r.shardPrune = false
	r.dirty = false
	r.mu.Unlock()

	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.noteFlushFailure("建目录失败", err)
		r.restoreDirty(writeDays, archiveDirty, prune)
		return
	}

	// 分片先写、冷存后写：冷存的 saved 保证更新，崩溃后按「较新者」恢复时
	// 冷存优先，不会拿旧分片盖过刚写进冷存的数据。
	var lastSaved time.Time
	for day := range writeDays {
		buckets := shardData[day]
		path := shardPathFor(r.path, day)
		if len(buckets) == 0 {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.noteFlushFailure("删除空分片失败", err)
				r.markShardFailed(day)
			} else {
				_ = os.Remove(safefile.Bak(path))
			}
			continue
		}
		saved := time.Now()
		if !saved.After(lastSaved) {
			saved = lastSaved.Add(time.Nanosecond)
		}
		lastSaved = saved
		raw, err := json.Marshal(file{Version: fileVersion, Saved: saved.Format(time.RFC3339Nano), Day: day, Buckets: buckets})
		if err != nil {
			r.noteFlushFailure("序列化失败", err)
			r.markShardFailed(day)
			continue
		}
		if err := safefile.WriteKeep(path, raw, 0o600); err != nil {
			r.noteFlushFailure("原子替换失败", err)
			r.markShardFailed(day)
		}
	}
	archiveOK := !archiveDirty
	if archiveDirty {
		saved := time.Now()
		if !saved.After(lastSaved) {
			saved = lastSaved.Add(time.Nanosecond)
		}
		raw, err := json.Marshal(file{Version: fileVersion, Saved: saved.Format(time.RFC3339Nano), Buckets: archiveData})
		if err != nil {
			r.noteFlushFailure("序列化失败", err)
			r.mu.Lock()
			r.archiveDirty = true
			r.mu.Unlock()
		} else if err := safefile.WriteKeep(r.path, raw, 0o600); err != nil {
			r.noteFlushFailure("原子替换失败", err)
			r.mu.Lock()
			r.archiveDirty = true
			r.mu.Unlock()
		} else {
			archiveOK = true
		}
	}
	if prune && archiveOK {
		if err := r.pruneShards(cutoff); err != nil {
			log.Printf("[usage] 清理旧分片失败（下轮重试）: %v", err)
			r.mu.Lock()
			r.shardPrune = true
			r.mu.Unlock()
		}
	} else if prune {
		r.mu.Lock()
		r.shardPrune = true
		r.mu.Unlock()
	}
}

// restoreDirty 在落盘前的准备阶段失败时把标记还回去，避免改动等不到下个 tick。
func (r *Recorder) restoreDirty(writeDays map[string]bool, archiveDirty, prune bool) {
	r.mu.Lock()
	if r.dirtyShards == nil {
		r.dirtyShards = make(map[string]bool)
	}
	for day := range writeDays {
		r.dirtyShards[day] = true
	}
	if archiveDirty {
		r.archiveDirty = true
	}
	if prune {
		r.shardPrune = true
	}
	r.dirty = true
	r.mu.Unlock()
}

// noteFlushFailure 记一次落盘失败并恢复 dirty：此前 dirty 在写盘前就被清掉且
// 失败不恢复——若无新请求进来，后续每轮 flush 都直接跳过，改动只能等下一次
// Add 或进程退出兜底，期间进程崩溃即丢一个防抖周期的数据。
func (r *Recorder) noteFlushFailure(stage string, err error) {
	log.Printf("[usage] %s: %v", stage, err)
	r.mu.Lock()
	r.dirty = true
	r.lastErr = stage + ": " + err.Error()
	r.failedFlushes++
	r.mu.Unlock()
}

// Save 立即落盘（面板「刷新」或关闭前调用）：只写脏分片与必要的冷存，
// 不再强制重写全部分片 + 全部历史日桶；全量兜底留给 Stop() 的 flush(true)。
func (r *Recorder) Save() { r.flush(false) }

// ---------------------------------------------------------------- 聚合 ----

// Agg 一组累计量。
type Agg struct {
	Requests      int64   `json:"requests"`
	Errors        int64   `json:"errors"`
	PromptTokens  int64   `json:"prompt_tokens"`
	CompletionTok int64   `json:"completion_tokens"`
	TotalTokens   int64   `json:"total_tokens"`
	CacheHitTok   int64   `json:"cache_hit_tokens"`
	CacheMissTok  int64   `json:"cache_miss_tokens"`
	AvgLatencyMs  float64 `json:"avg_latency_ms"`
	AvgTPS        float64 `json:"avg_tokens_per_second"`
	// Credits 窗口内实测扣费积分合计（上游 usage.credit；未观测到的请求不计）。
	Credits float64 `json:"credits"`
	// CreditSamples/CreditTokens：同时拿到 credit 与 token 的样本数与 Token 合计；
	// CreditsPer1MTokens 按该分母换算（仅样本非空时有意义）。
	CreditSamples      int64   `json:"credit_samples"`
	CreditTokens       int64   `json:"credit_tokens"`
	CreditsPer1MTokens float64 `json:"credits_per_1m_tokens"`
	// CacheHitRate 前缀缓存命中率（%，命中/(命中+未命中)；无观测样本时 0 省略）。
	CacheHitRate float64 `json:"cache_hit_rate,omitempty"`
}

// aggAcc 是聚合过程中的累加器：Agg 只放已算好的结果，均值需要样本数才能
// 正确加权（不能对每桶的均值再取平均），所以样本数留在这里。
type aggAcc struct {
	Agg
	latSum     int64
	latSamples int64
	tpsSum     float64
	tpsSamples int64
}

func (g *aggAcc) add(b *bucket) {
	g.Requests += b.Req
	g.Errors += b.Err
	g.PromptTokens += b.PT
	g.CompletionTok += b.CT
	g.TotalTokens += b.TT
	g.CacheHitTok += b.CH
	g.CacheMissTok += b.CM
	g.Credits += b.CR
	g.CreditSamples += b.CRN
	g.CreditTokens += b.CRT
	g.latSum += b.LatMs
	g.latSamples += b.LatN
	g.tpsSum += b.TPS
	g.tpsSamples += b.TPSN
}

func (g *aggAcc) finish() Agg {
	a := g.Agg
	if g.latSamples > 0 {
		a.AvgLatencyMs = float64(g.latSum) / float64(g.latSamples)
	}
	if g.tpsSamples > 0 {
		a.AvgTPS = g.tpsSum / float64(g.tpsSamples)
	}
	if g.CreditTokens > 0 {
		a.CreditsPer1MTokens = g.Credits / float64(g.CreditTokens) * 1_000_000
	}
	if total := g.CacheHitTok + g.CacheMissTok; total > 0 {
		a.CacheHitRate = float64(g.CacheHitTok) / float64(total) * 100
	}
	return a
}

// KeyedAgg 按某个维度聚合的一行。
type KeyedAgg struct {
	Key   string `json:"key"`
	Realm string `json:"realm,omitempty"`
	Extra string `json:"extra,omitempty"` // 账号行放昵称
	Agg
}

// Point 时序上的一个点。
type Point struct {
	T     string `json:"t"`
	Scope string `json:"scope"` // "hour" | "day"
	Agg
}

// CreditAgg 积分扣除统计的一行。Key 在账号维度是 UID，在模型维度是「域:模型」
// （cn:xxx / global:xxx，与 /v1/models 的调用值同形）；行按 (域, 模型, 生效倍率)
// 分组；Rate 仅模型维度使用；比例分母只统计与 credit 同时存在的 Token 样本。
type CreditAgg struct {
	Key                string  `json:"key"`
	Realm              string  `json:"realm,omitempty"`
	Nickname           string  `json:"nickname,omitempty"`
	Rate               string  `json:"rate,omitempty"`
	Requests           int64   `json:"requests"`
	Credits            float64 `json:"credits"`
	CreditSamples      int64   `json:"credit_samples"`
	CreditTokens       int64   `json:"credit_tokens"`
	CreditsPer1MTokens float64 `json:"credits_per_1m_tokens"`
	// 前缀缓存维度（issue #92 同步）：命中率 = 命中/(命中+未命中)，无样本时省略。
	CacheHitTokens  int64   `json:"cache_hit_tokens,omitempty"`
	CacheMissTokens int64   `json:"cache_miss_tokens,omitempty"`
	CacheHitRate    float64 `json:"cache_hit_rate,omitempty"`
}

type creditAcc struct {
	CreditAgg
}

func (a *creditAcc) add(b *bucket) {
	a.Requests += b.Req
	a.Credits += b.CR
	a.CreditSamples += b.CRN
	a.CreditTokens += b.CRT
	a.CacheHitTokens += b.CH
	a.CacheMissTokens += b.CM
}

func (a *creditAcc) finish() CreditAgg {
	out := a.CreditAgg
	if a.CreditTokens > 0 {
		out.CreditsPer1MTokens = a.Credits / float64(a.CreditTokens) * 1_000_000
	}
	if total := a.CacheHitTokens + a.CacheMissTokens; total > 0 {
		out.CacheHitRate = float64(a.CacheHitTokens) / float64(total) * 100
	}
	return out
}

// Snapshot 面板一次拉取的全部用量视图数据。
type Snapshot struct {
	Totals          Agg         `json:"totals"`
	ByRealm         []KeyedAgg  `json:"by_realm"`
	ByAccount       []KeyedAgg  `json:"by_account"`
	ByModel         []KeyedAgg  `json:"by_model"`
	Series          []Point     `json:"series"`
	CreditByAccount []CreditAgg `json:"credit_by_account"`
	CreditByModel   []CreditAgg `json:"credit_by_model"`
	Buckets         int         `json:"buckets"`
	FileBytes       int64       `json:"file_bytes"`
	Since           string      `json:"since,omitempty"`
	// LastError/FailedFlushes 落盘健康观测：失败计数与最近一次错误（面板可显示
	// 「用量文件已 N 轮没写成功」）；零值省略，健康时不出现。
	LastError     string `json:"last_error,omitempty"`
	FailedFlushes int    `json:"failed_flushes,omitempty"`
	// WindowFrom/WindowTo 本次实际生效的统计区间（本地时间，RFC3339），供面板
	// 回显口径——「自定义」区间下用户必须能确认服务端到底按哪段算的。
	// 空串 = 该侧不设界（全部历史 / 到今天为止）。
	WindowFrom string `json:"window_from,omitempty"`
	WindowTo   string `json:"window_to,omitempty"`
	Generated  string `json:"generated"`
}

// Window 用量统计窗口。三种口径按优先级解析（见 bounds）：
//   - From/To 任一非零 → 显式区间 [From, To]（To 零值 = 不设上界）
//   - 否则 Hours>0     → 滚动窗口：当前整点往回 Hours-1 小时
//   - 否则             → 全部历史
//
// 为什么显式区间用「桶起点落在 [From, To] 内」判定而不是求交集：小时桶的粒度
// 就是一小时，用户选到 14:00 时把 14:00 这一小时的桶算进来符合直觉；同时这也
// 让 Hours 口径与历史行为逐位一致（原实现就是 ts.Before(from) 即跳过）。
type Window struct {
	Hours int
	From  time.Time
	To    time.Time
}

// bounds 解析出实际生效的 [from, to]；零值表示该侧不设界。
func (w Window) bounds() (time.Time, time.Time) {
	if !w.From.IsZero() || !w.To.IsZero() {
		return w.From, w.To
	}
	if w.Hours <= 0 {
		return time.Time{}, time.Time{}
	}
	h := w.Hours
	if h > 24*60 {
		h = 24 * 60
	}
	return time.Now().Truncate(time.Hour).Add(-time.Duration(h-1) * time.Hour), time.Time{}
}

// bucketTime 把桶 scope 解析成 CST 时间；脏 scope 返回 false（不进任何口径）。
func bucketTime(scope string) (time.Time, bool) {
	if strings.HasPrefix(scope, "h:") {
		ts, err := time.ParseInLocation(hourLayout, strings.TrimPrefix(scope, "h:"), cst.Loc)
		return ts, err == nil
	}
	ts, err := time.ParseInLocation(dayLayout, strings.TrimPrefix(scope, "d:"), cst.Loc)
	return ts, err == nil
}

// Snapshot 聚合**所选窗口内**的桶，产出面板一次拉取的全部用量视图数据。
//
// hours>0：窗口 = [当前整点-(hours-1)小时, now]，卡片汇总/按域/按账号/按模型/
// 时序**全部**按同一窗口口径统计——切窗口时所有数字随之变化（曾长期是"卡片为
// 全部历史累计、hours 只改时序分片"的口径，界面上被读成"筛选没生效"，已废弃）。
// 小时桶按整点入窗；日桶（Rollup 折叠出的长期数据）按日起点入窗，故小时窗口
// 天然不含更早的日桶。
// hours<=0：全部历史（含已折叠日桶），供「全部历史」选项看长期趋势。
//
// nicks 是 uid→昵称映射，仅用于展示。
func (r *Recorder) Snapshot(hours int, nicks map[string]string) Snapshot {
	return r.SnapshotWithRates(hours, nicks, nil)
}

// SnapshotWithRates 与 Snapshot 相同，但允许为缺少历史倍率的旧桶提供当前
// 模型倍率回填。currentRate 返回空串时该行按“未知倍率”聚合，不伪造价格。
func (r *Recorder) SnapshotWithRates(hours int, nicks map[string]string, currentRate func(realm, model string) string) Snapshot {
	return r.SnapshotWindow(Window{Hours: hours}, nicks, currentRate)
}

// CreditByModelAll 轻量聚合全部历史（含已折叠日桶）的按模型积分行，口径与
// Snapshot(0,nil).CreditByModel 一致。只遍历增量汇总的 credit 明细，不构建
// Total/ByRealm/ByAccount/Series，也不做 diskBytes 目录扫描——供面板 models()
// 取「实测单价」时避免跑整份全历史 Snapshot。
func (r *Recorder) CreditByModelAll() []CreditAgg {
	if r == nil {
		return nil
	}
	modelAgg := map[string]*creditAcc{}
	r.mu.Lock()
	for _, ss := range r.summary {
		for ck, cr := range ss.credit {
			model := canonicalUsageModel(ck.model)
			label := ck.realm + ":" + model
			modelKey := label + "\x00" + ck.rate
			cm := modelAgg[modelKey]
			if cm == nil {
				cm = &creditAcc{CreditAgg: CreditAgg{Key: label, Realm: ck.realm, Rate: ck.rate}}
				modelAgg[modelKey] = cm
			}
			cm.merge(cr)
		}
	}
	r.mu.Unlock()
	return creditKeyed(modelAgg)
}

// SnapshotWindow 聚合**所选窗口内**的桶，产出面板一次拉取的全部用量视图数据。
//
// 窗口语义见 Window：滚动窗口（Hours）/ 显式区间（From-To）/ 全部历史。卡片汇总、
// 按域、按账号、按模型、时序**全部**按同一窗口口径统计——切窗口时所有数字随之变化
// （曾长期是"卡片为全部历史累计、hours 只改时序分片"的口径，界面上被读成"筛选没
// 生效"，已废弃）。小时桶按整点入窗；日桶（Rollup 折叠出的长期数据）按日起点入窗，
// 故小时窗口天然不含更早的日桶。
func (r *Recorder) SnapshotWindow(w Window, nicks map[string]string, currentRate func(realm, model string) string) Snapshot {
	if r == nil {
		return Snapshot{Generated: time.Now().Format(time.RFC3339)}
	}
	from, to := w.bounds()
	explicit := !w.From.IsZero() || !w.To.IsZero()
	windowed := !from.IsZero() || !to.IsZero()

	var total aggAcc
	realmAgg := map[string]*aggAcc{}
	acctAgg := map[string]*aggAcc{}
	acctRealm := map[string]string{}
	modelAgg := map[string]*aggAcc{}
	var dayPoints, hourPoints []Point
	creditAcctAgg := map[string]*creditAcc{}
	creditModelAgg := map[string]*creditAcc{}
	rateCache := map[string]string{}
	since := ""
	matched := 0
	var lastErr string
	var failedFlushes int

	r.mu.Lock()
	lastErr, failedFlushes = r.lastErr, r.failedFlushes
	merge := r.aliasMerge
	statsModel := func(realm, model string) string {
		if merge != nil {
			if dst := merge(realm, model); dst != "" {
				model = dst
			}
		}
		return canonicalUsageModel(model)
	}
	// 只读增量汇总（scopeSummary.rows 按 (realm, uid, model) 预聚合过，rate 已折叠），
	// 不再逐桶重算。
	for _, ss := range r.summary {
		// since 是全库最早分片，不随窗口变化。
		if since == "" || ss.scope < since {
			since = ss.scope
		}
		if windowed {
			// 解析失败的脏 scope 不进窗口聚合（也不该出现在任何口径里）。
			if !ss.hasTS {
				continue
			}
			if !from.IsZero() && ss.ts.Before(from) {
				continue
			}
			if !to.IsZero() && ss.ts.After(to) {
				continue
			}
		}
		matched += ss.buckets
		total.merge(&ss.total)

		for key, row := range ss.rows {
			a := &row.acc
			if realmAgg[key.realm] == nil {
				realmAgg[key.realm] = &aggAcc{}
			}
			realmAgg[key.realm].merge(a)

			if acctAgg[key.uid] == nil {
				acctAgg[key.uid] = &aggAcc{}
			}
			acctAgg[key.uid].merge(a)
			// 一个账号只属于一个 realm，这里记下来供前端展示「域」列；
			// keyed() 的 Realm 字段默认是空的（它按 key 分组，不知道 realm）。
			if acctRealm[key.uid] == "" {
				acctRealm[key.uid] = key.realm
			}

			// 报表按「归并后」的模型名分组：models.aliases 的客户端名并到真实模型。
			mName := statsModel(key.realm, key.model)
			if modelAgg[mName] == nil {
				modelAgg[mName] = &aggAcc{}
			}
			modelAgg[mName].merge(a)
		}

		// credit 明细按桶的 (realm, uid, model, rate) 维护，CreditByAccount 与
		// CreditByModel 都从这里合并（旧实现只统计 CreditSamples>0 的桶，且按
		// 桶整体计入 Req/CH/CM —— 所以不能从跨 rate 的 rows 反推）。
		for ck, cr := range ss.credit {
			// CreditByAccount 按 uid 合并（不区分域/模型/倍率）。
			ca := creditAcctAgg[ck.uid]
			if ca == nil {
				ca = &creditAcc{CreditAgg: CreditAgg{
					Key:      ck.uid,
					Realm:    ck.realm,
					Nickname: nicks[ck.uid],
				}}
				creditAcctAgg[ck.uid] = ca
			}
			ca.merge(cr)

			// CreditByModel 按 (域, 归一化模型, 生效倍率) 合并（不区分账号）。
			model := canonicalUsageModel(ck.model)
			rate := ck.rate
			if rate == "" && currentRate != nil {
				cacheKey := ck.realm + "\x00" + model
				if cached, ok := rateCache[cacheKey]; ok {
					rate = cached
				} else {
					rate = currentRate(ck.realm, model)
					rateCache[cacheKey] = rate
				}
			}
			label := ck.realm + ":" + model
			modelKey := label + "\x00" + rate
			cm := creditModelAgg[modelKey]
			if cm == nil {
				cm = &creditAcc{CreditAgg: CreditAgg{Key: label, Realm: ck.realm, Rate: rate}}
				creditModelAgg[modelKey] = cm
			}
			cm.merge(cr)
		}

		// 时序点：该时间片全部桶的合计就是 Point（旧实现逐桶累加同一 scope）。
		if strings.HasPrefix(ss.scope, "h:") {
			hourPoints = append(hourPoints, Point{T: strings.TrimPrefix(ss.scope, "h:"), Scope: "hour", Agg: ss.total.finish()})
		} else {
			dayPoints = append(dayPoints, Point{T: strings.TrimPrefix(ss.scope, "d:"), Scope: "day", Agg: ss.total.finish()})
		}
	}
	r.mu.Unlock()

	snap := Snapshot{
		Totals: total.finish(),
		ByRealm: keyed(realmAgg, func(k string) (string, string) {
			return k, ""
		}),
		ByAccount: keyed(acctAgg, func(k string) (string, string) {
			return k, nicks[k]
		}),
		ByModel:         keyed(modelAgg, func(k string) (string, string) { return k, "" }),
		CreditByAccount: creditKeyed(creditAcctAgg),
		CreditByModel:   creditKeyed(creditModelAgg),
		Buckets:         matched,
		Generated:       time.Now().Format(time.RFC3339),
		LastError:       lastErr,
		FailedFlushes:   failedFlushes,
	}
	for i := range snap.ByAccount {
		snap.ByAccount[i].Realm = acctRealm[snap.ByAccount[i].Key]
	}

	// 日点（升序）+ 小时点（升序）拼成一条连续时序。
	sort.Slice(dayPoints, func(i, j int) bool { return dayPoints[i].T < dayPoints[j].T })
	sort.Slice(hourPoints, func(i, j int) bool { return hourPoints[i].T < hourPoints[j].T })
	snap.Series = append(snap.Series, dayPoints...)
	snap.Series = append(snap.Series, hourPoints...)

	// FileBytes 是目录下用量数据文件（全部分片 + 冷存 usage.json）的总字节数。
	snap.FileBytes = r.diskBytes()
	// since 去掉 scope 前缀（"h:2026-09-16T13" → "2026-09-16T13"）给前端展示；
	// 无任何桶时保持空（无数据不伪造起点）。
	snap.Since = strings.TrimPrefix(strings.TrimPrefix(since, "h:"), "d:")
	// 回显实际生效的区间：**仅显式区间口径**。滚动窗口由 hours 表达（前端自己
	// 知道选的是哪个预设），全部历史没有区间——两者回显都会变成噪音。
	if explicit {
		if !w.From.IsZero() {
			snap.WindowFrom = w.From.Format(time.RFC3339)
		}
		if !w.To.IsZero() {
			snap.WindowTo = w.To.Format(time.RFC3339)
		}
	}
	return snap
}

// SetAliasMerge 打开统计层模型别名归并：fn(realm, model) 返回别名指向的真实
// 模型名，空串 = 不改名。只影响聚合口径（ByModel / ModelWindow），桶仍按出站
// 真实名存储。fn 为 nil 关闭，与未接时逐字节一致。
func (r *Recorder) SetAliasMerge(fn func(realm, model string) string) {
	if r == nil {
		return
	}
	// 汇总快照在 r.mu 内读取别名函数；这里必须同样持锁，避免与并发快照竞争。
	r.mu.Lock()
	r.aliasMerge = fn
	r.mu.Unlock()
}

// statsModel 报表口径的模型名：先归并别名，再归一化（去域前缀 / 空值占位）。
// 顺序不能反——别名表的键是归一化小写、可带域前缀的形态，先剥前缀会查不到。
func (r *Recorder) statsModel(realm, model string) string {
	if r != nil && r.aliasMerge != nil {
		if dst := r.aliasMerge(realm, model); dst != "" {
			model = dst
		}
	}
	return canonicalUsageModel(model)
}

func canonicalUsageModel(model string) string {
	model = strings.TrimSpace(model)
	for _, prefix := range []string{"cn:", "global:"} {
		if strings.HasPrefix(model, prefix) {
			model = strings.TrimPrefix(model, prefix)
			break
		}
	}
	if model == "" {
		return "(unknown)"
	}
	return model
}

func creditKeyed(m map[string]*creditAcc) []CreditAgg {
	out := make([]CreditAgg, 0, len(m))
	for _, v := range m {
		out = append(out, v.finish())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Credits != out[j].Credits {
			return out[i].Credits > out[j].Credits
		}
		if out[i].CreditTokens != out[j].CreditTokens {
			return out[i].CreditTokens > out[j].CreditTokens
		}
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Rate < out[j].Rate
	})
	return out
}

func keyed(m map[string]*aggAcc, label func(string) (string, string)) []KeyedAgg {
	out := make([]KeyedAgg, 0, len(m))
	for k, v := range m {
		key, extra := label(k)
		out = append(out, KeyedAgg{Key: key, Extra: extra, Agg: v.finish()})
	}
	// 按总量降序；同量按 key 升序，保证输出稳定（前端 diff 不抖）。
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// Describe 返回一行人类可读的占用摘要（启动日志用）。
func (r *Recorder) Describe() string {
	if r == nil {
		return "disabled"
	}
	r.mu.Lock()
	n := len(r.buckets)
	r.mu.Unlock()
	return fmt.Sprintf("%d buckets, files %d bytes", n, r.diskBytes())
}

// diskBytes 汇总目录下用量落盘文件（全部分片 + 冷存 usage.json）的字节数。
// 旧 Snapshot.FileBytes 是单个 usage.json 的大小；分片后口径改成「全部用量
// 文件之和」，供面板展示实际磁盘占用。
func (r *Recorder) diskBytes() int64 {
	if r == nil || r.path == "" {
		return 0
	}
	var total int64
	if fi, err := os.Stat(r.path); err == nil {
		total += fi.Size()
	}
	entries, err := os.ReadDir(filepath.Dir(r.path))
	if err != nil {
		return total
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := parseShardName(e.Name()); !ok {
			continue
		}
		if fi, err := e.Info(); err == nil {
			total += fi.Size()
		}
	}
	return total
}
