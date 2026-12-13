package server

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"github.com/justin0406/workbuddy2api-hub/internal/httpauth"
)

// 多调用方身份（M3）：一把全局密钥只能回答「是不是自己人」，回答不了「谁在刷」。
// 本文件给每个调用方一条独立的 key + 四道闸：每分钟请求数、在途并发、每 key 模型
// 白名单、每 key 当日积分额度。
//
// 这一层刻意**只做**「对这个 key 的解释权」，不做跨 key 的取舍：
//   - 模型白名单在 handler 里判（那里才拿得到请求体的 model），不在中间件里判——
//     中间件不缓冲 body，为了鉴权去读一遍模型名会拖慢每条请求。
//   - 额度按 CST 自然日计，与全局 budget 闸同一个日界（cst.Day）。两套闸各自独立：
//     全局闸管「整个网关今天还能不能烧」，per-key 闸管「这个 key 今天烧了多少」。
//     先后顺序是先全局后 per-key——全局都过不了，就没必要区分是谁。
//   - 不做持久化：额度与滑窗都是运行态，重启清零。这与 budget 闸不同（那个要落盘），
//     因为 per-key 额度是「防滥用」而不是「硬账本」，重启后额度恢复是可接受的语义。

// CallerLimit 一个调用方的配置。所有数值 0 表示该维度不限；AllowedModels 留空
// 表示不限模型。Key 必填（见 config 校验）。
type CallerLimit struct {
	Name        string `json:"name"`
	Key         string `json:"key"`
	RPM         int    `json:"rpm"`
	MaxInFlight int    `json:"max_in_flight"`
	// DailyCreditLimit 当日（CST 00:00 起）可消耗的积分上限。
	DailyCreditLimit float64 `json:"daily_credit_limit"`
	// AllowedModels 模型白名单。条目可写带域前缀的 "cn:xxx" / "global:xxx"，
	// 也可写裸名（对两个域同时生效）。判据见 CallerAllowsModel。
	AllowedModels []string `json:"allowed_models"`
}

// CallerStat 供 /status 读的运行态。
type CallerStat struct {
	Name        string `json:"name"`
	RPM         int    `json:"rpm"`
	RPMUsed     int    `json:"rpm_used"`
	MaxInFlight int    `json:"max_in_flight"`
	InFlight    int    `json:"in_flight"`
	Rejected    int64  `json:"rejected"`

	// 额度：limit 为 0 时 used 仍如实累计（运维能看到用量分布，只是不拦）。
	DailyCreditLimit float64 `json:"daily_credit_limit"`
	CreditUsed       float64 `json:"credit_used"`
	CreditRejected   int64   `json:"credit_rejected"`
	// DailyModelLimited 非空表示这个调用方配了模型白名单（归一后的条目数），
	// 便于面板一眼看出「这个 key 是不是被限了模型」。
	ModelAllowCount int `json:"model_allow_count"`
}

type callerState struct {
	limit CallerLimit

	mu       sync.Mutex
	hits     []time.Time // 60s 滑窗内的放行时刻
	inFlight int
	rejected int64

	// 当日积分：day 变化时 used 归零（与 budget.rollLocked 同一日界）。
	day            string
	creditUsed     float64
	creditRejected int64
}

// callerGates 全部调用方的闸。空表（未配置）时 identify 只回落到全局密钥，
// 与未加这一层前逐字相同。
type callerGates struct {
	mu    sync.RWMutex
	byKey map[string]string // key 原文 → name（配置里本来就是明文，与全局 api_key 同口径）
	by    map[string]*callerState
}

func newCallerGates(limits []CallerLimit) *callerGates {
	g := &callerGates{}
	g.replace(limits)
	return g
}

// hasAny 是否配置了具名调用方。跨域白名单用它判定「网关是否处于有鉴权模式」：
// 只配 callers、不配全局 API Key 的部署同样不能让匿名跨域页面读走响应。
func (g *callerGates) hasAny() bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.byKey) > 0
}

// normalizeModels 归一模型白名单：去空白、去重，保留原大小写（模型名大小写敏感）。
func normalizeModels(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// replace 热重载。同名调用方**保留**滑动窗口、在途数、累计拒绝与当日积分——改个 RPM
// 不该把窗口清零，否则运维每保存一次面板就等于给所有人放一次行；额度同理，改阈值
// 不能顺便把今天的用量抹掉（那等于一键解封）。
// 新加入的调用方从空状态开始：它的当日用量在本进程里确实未知，宁可从严。
func (g *callerGates) replace(limits []CallerLimit) {
	byKey := make(map[string]string, len(limits))
	by := make(map[string]*callerState, len(limits))
	g.mu.RLock()
	old := g.by
	g.mu.RUnlock()
	today := cst.Day(time.Now())
	for _, l := range limits {
		if l.Name == "" {
			continue // 无名条目无法在 /status 里对上账，直接忽略
		}
		l.AllowedModels = normalizeModels(l.AllowedModels)
		st := &callerState{day: today}
		if prev, ok := old[l.Name]; ok && prev != nil {
			prev.mu.Lock()
			st.hits = prev.hits
			st.inFlight = prev.inFlight
			st.rejected = prev.rejected
			st.day = prev.day
			st.creditUsed = prev.creditUsed
			st.creditRejected = prev.creditRejected
			prev.mu.Unlock()
		}
		st.limit = l
		by[l.Name] = st
		if l.Key != "" {
			byKey[l.Key] = l.Name
		}
	}
	g.mu.Lock()
	g.byKey = byKey
	g.by = by
	g.mu.Unlock()
}

// identify 用请求头里的 Bearer 认出调用方。
// 返回 ("", true) 表示「不是具名调用方」——调用方据此回落到全局密钥校验。
// 空表时永远返回这一支，因此未配置 callers 的部署行为完全不变。
func (g *callerGates) identify(r *http.Request) (name string, hit bool) {
	if g == nil {
		return "", false
	}
	g.mu.RLock()
	n := len(g.byKey)
	g.mu.RUnlock()
	if n == 0 {
		return "", false
	}
	tok, ok := httpauth.BearerToken(r)
	if !ok {
		return "", false
	}
	g.mu.RLock()
	name, hit = g.byKey[tok]
	g.mu.RUnlock()
	return name, hit
}

// callerKey 把调用方名字做成 map 键。空名字表示「不是具名调用方」（全局 key），
// 用空串当键正好给它一席，额度/白名单都作业已不限。
func callerKey(name string) string { return name }

// admit 过限流并发一张放行凭证。release 必须调用（幂等），否则在途计数只增不减。
//
// 注意 admit 只管 RPM 与并发：额度与模型白名单由中间件之后的 handler 判定——
// 额度要等请求真的打了上游才知道花多少，而模型名在 body 里。
func (g *callerGates) admit(name string) (func(), error) {
	g.mu.RLock()
	st := g.by[name]
	g.mu.RUnlock()
	if st == nil {
		return func() {}, nil
	}
	now := time.Now()
	cut := now.Add(-callerRPMWindow)

	st.mu.Lock()
	// 滑窗裁剪：只留 60s 内的放行时刻。
	keep := st.hits[:0]
	for _, t := range st.hits {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	st.hits = keep

	if st.limit.RPM > 0 && len(st.hits) >= st.limit.RPM {
		st.rejected++
		st.mu.Unlock()
		return nil, &callerGateError{reason: "rate_limit_exceeded",
			msg: "调用方 " + st.limit.Name + " 超过限流：每分钟 " + strconv.Itoa(st.limit.RPM) + " 次"}
	}
	if st.limit.MaxInFlight > 0 && st.inFlight >= st.limit.MaxInFlight {
		st.rejected++
		st.mu.Unlock()
		return nil, &callerGateError{reason: "rate_limit_exceeded",
			msg: "调用方 " + st.limit.Name + " 超过并发上限：" + strconv.Itoa(st.limit.MaxInFlight) + " 个在途"}
	}
	st.hits = append(st.hits, now)
	st.inFlight++
	st.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			st.mu.Lock()
			if st.inFlight > 0 {
				st.inFlight--
			}
			st.mu.Unlock()
		})
	}, nil
}

// callerGateError 让中间件知道该回哪个错误码、该不该带 Retry-After。
type callerGateError struct {
	reason string // OpenAI 错误码
	msg    string
	retry  string // 非空则写 Retry-After（秒或 HTTP 日期）
}

func (e *callerGateError) Error() string { return e.msg }

// rollLocked 跨日清零当日积分。日界与 budget 闸一致（CST）。
func (st *callerState) rollLocked() {
	if today := cst.Day(time.Now()); today != st.day {
		st.day = today
		st.creditUsed = 0
		st.creditRejected = 0
	}
}

// creditSnapshot 当前 (已用, 上限, 日界)。
func (st *callerState) creditSnapshot() (used, limit float64, day string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.rollLocked()
	return st.creditUsed, st.limit.DailyCreditLimit, st.day
}

// checkCredit 判当日额度。放行返回 (nil, true)；超额返回错误且累计一次 creditRejected。
//
// 只看 used，不看在途：per-key 额度不是硬账本（没有 pending 概念），并发可能让
// 单日略超一点。这是有意的取舍——给每个 key 做预留要再来一套 EWMA 学习，收益不值。
// 真要严防死守，部署侧可以把 daily_credit_limit 留一点余量。
func (g *callerGates) checkCredit(name string) error {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	st := g.by[name]
	g.mu.RUnlock()
	if st == nil {
		return nil
	}
	used, limit, day := st.creditSnapshot()
	if limit <= 0 || used < limit {
		return nil
	}
	st.mu.Lock()
	st.creditRejected++
	st.mu.Unlock()
	return &callerGateError{
		reason: "key_quota_exceeded",
		msg: "调用方 " + st.limit.Name + " 今日积分额度已用尽：" +
			formatCredit(used) + " / " + formatCredit(limit) + "（" + day + "，北京时间 00:00 重置）",
		retry: retryAfterNextCSTMidnight(),
	}
}

// addCredit 记一次真实扣费。observed=false（上游没给 credit）不记——缺失不等于 0，
// 记 0 会让额度看起来永远用不完。
// caller 为空（全局 key / 未配置调用方）时不记：没有 key 就没有额度主体。
func (g *callerGates) addCredit(caller string, credit float64, observed bool) {
	if g == nil || caller == "" || !observed || credit <= 0 {
		return
	}
	g.mu.RLock()
	st := g.by[caller]
	g.mu.RUnlock()
	if st == nil {
		return
	}
	st.mu.Lock()
	st.rollLocked()
	st.creditUsed += credit
	st.mu.Unlock()
}

// allowsModel 判 (realm, 裸模型名) 是否在该调用方的白名单里。未配置白名单 → 一律放行。
//
// 匹配规则（三条，写清楚是因为这是最容易配错的一处）：
//   - 条目带 "cn:" / "global:" 前缀 → 只对那个域生效，比 realm 后比对裸名；
//   - 条目是裸名 → 两个域都算；
//   - 带未知前缀（比如 "openai:xxx"）→ 当作裸名处理，这样命名里本来就有冒号的模型不会被误杀。
func (g *callerGates) allowsModel(caller, realm, bare string) bool {
	if g == nil {
		return true
	}
	g.mu.RLock()
	st := g.by[caller]
	g.mu.RUnlock()
	if st == nil || len(st.limit.AllowedModels) == 0 {
		return true
	}
	key := realm + ":" + bare
	for _, m := range st.limit.AllowedModels {
		switch {
		case m == key || m == bare:
			return true
		case strings.HasPrefix(m, "cn:") || strings.HasPrefix(m, "global:"):
			// 已按上面的 `m == key` 判过；前缀不同域时不能放行。
		}
	}
	return false
}

// stats 供 /status：按名字排序，避免每次刷新顺序抖动。
func (g *callerGates) stats() []CallerStat {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	by := g.by
	names := make([]string, 0, len(by))
	for name := range by {
		names = append(names, name)
	}
	g.mu.RUnlock()
	sort.Strings(names)
	out := make([]CallerStat, 0, len(names))
	for _, name := range names {
		st := by[name]
		if st == nil {
			continue
		}
		st.mu.Lock()
		cut := time.Now().Add(-callerRPMWindow)
		used := 0
		for _, t := range st.hits {
			if t.After(cut) {
				used++
			}
		}
		st.rollLocked()
		cs := CallerStat{
			Name:             st.limit.Name,
			RPM:              st.limit.RPM,
			RPMUsed:          used,
			MaxInFlight:      st.limit.MaxInFlight,
			InFlight:         st.inFlight,
			Rejected:         st.rejected,
			DailyCreditLimit: st.limit.DailyCreditLimit,
			CreditUsed:       st.creditUsed,
			CreditRejected:   st.creditRejected,
			ModelAllowCount:  len(st.limit.AllowedModels),
		}
		st.mu.Unlock()
		out = append(out, cs)
	}
	return out
}

const callerRPMWindow = time.Minute

// formatCredit 两位小数、不带货币单位：额度是积分，不是钱。
func formatCredit(v float64) string {
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// retryAfterNextCSTMidnight 次日 CST 00:00 距今的秒数（向上取整，至少 1）。
// 用秒而不是 HTTP 日期：Retry-After 的绝对日期必须是 GMT，客户端要自己换算时区，
// 秒数在跨时区排障时更好读。
func retryAfterNextCSTMidnight() string {
	now := time.Now().In(cst.Loc)
	next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, cst.Loc).Add(24 * time.Hour)
	secs := int64(time.Until(next).Seconds() + 0.999)
	if secs < 1 {
		secs = 1
	}
	return strconv.FormatInt(secs, 10)
}
