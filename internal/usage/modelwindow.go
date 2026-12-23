package usage

import (
	"sort"
	"strings"
	"time"
)

// ModelUsage 是 (域, 账号, 模型) 在窗口内的消耗合计。
//
// 为什么单列一个类型而不复用 Agg：模型限流映射的配额是**按账号**发的（单账号 200M token /
// 24h 滚动），而 Agg 把账号这一维合并掉了；这里只带限流用得到的四个数，字段少到可以
// 逐条喂给 internal/ratelimit 的 Deps.Usage，中间不需要任何再解释。
type ModelUsage struct {
	Realm    string  `json:"realm"`
	UID      string  `json:"uid"`
	Model    string  `json:"model"`
	Tokens   int64   `json:"tokens"`
	Requests int64   `json:"requests"`
	Errors   int64   `json:"errors"`
	Credits  float64 `json:"credits"`
	// CreditSamples 是窗口内真正观测到 usage.credit 的请求数。0 表示没有积分样本，
	// 面板必须显示「—」而不是把 0 当成「没花积分」。
	CreditSamples int64 `json:"credit_samples"`
	// FirstAt 是窗口内最早一笔消耗所在的整点桶起点（近似值）。
	//
	// 模型限流映射要靠它推窗口边界（上游窗口从该号该模型第一次请求起算），桶只有整点
	// 粒度，所以是近似值——误差在一小时内，够用来给客户端一个 Retry-After 提示。
	FirstAt time.Time `json:"first_at,omitempty"`
}

// modelUsageKey 是聚合键。分桶 key 里还含「请求时生效的倍率」，同一账号同一模型在
// 倍率变化前后落在不同桶里，所以这里必须重新按三元组聚合，不能直接把桶当行。
type modelUsageKey struct {
	realm string
	uid   string
	model string
}

// ModelWindow 把窗口内的桶聚合成 (realm, uid, model) 行。
//
// 窗口边界复用 Window.bounds() / bucketTime()，与 Snapshot、BucketRows 同一口径：
// 小时桶按整点、日桶（hourlyKeep 之前折叠出来的长期数据）按日起点入窗。窗口判定只写一处，
// 改口径时不会在这里漂移成第二套。
//
// r 为 nil（用量记录未启用）返回 nil：调用方按「窗口内没有任何消耗」处理，不能
// 因为记录器缺席就把额度算成已用尽。
//
// 输出按 realm、model、uid 排序：请求路径与页面读的都是这份结果，顺序稳定才能让
// 同一份数据两次拉取逐字节相同（便于对账，也让测试能直接断言行序）。
func (r *Recorder) ModelWindow(w Window) []ModelUsage {
	if r == nil {
		return nil
	}
	from, to := w.bounds()
	windowed := !from.IsZero() || !to.IsZero()

	// 读增量汇总（与 SnapshotWindow 同一份 scopeSummary）：每个 (时间片, realm,
	// uid, model) 行已经是跨 rate 的预聚合，这里只按窗口把行并成 (realm, uid,
	// model) 结果。窗口判定与旧实现同口径（bucketTime / Window.bounds）。
	r.mu.Lock()
	agg := make(map[modelUsageKey]ModelUsage)
	for _, ss := range r.summary {
		if windowed {
			if !ss.hasTS {
				continue // 脏 scope 不进任何窗口口径（与 BucketRows 一致）
			}
			if !from.IsZero() && ss.ts.Before(from) {
				continue
			}
			if !to.IsZero() && ss.ts.After(to) {
				continue
			}
		}
		for key, row := range ss.rows {
			k := modelUsageKey{
				realm: strings.ToLower(strings.TrimSpace(key.realm)),
				uid:   key.uid,
				// 归并口径与 /panel/api/usage 的 ByModel 一致。
				model: r.statsModel(key.realm, key.model),
			}
			cur := agg[k]
			cur.Tokens += row.acc.TotalTokens
			cur.Requests += row.acc.Requests
			cur.Errors += row.acc.Errors
			cur.Credits += row.acc.Credits
			cur.CreditSamples += row.acc.CreditSamples
			if ss.hasTS && (cur.FirstAt.IsZero() || ss.ts.Before(cur.FirstAt)) {
				cur.FirstAt = ss.ts
			}
			agg[k] = cur
		}
	}
	r.mu.Unlock()

	out := make([]ModelUsage, 0, len(agg))
	for key, v := range agg {
		v.Realm, v.UID, v.Model = key.realm, key.uid, key.model
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Realm != b.Realm {
			return a.Realm < b.Realm
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.UID < b.UID
	})
	return out
}

// ---------------------------------------------------------------- 批量索引 ----
//
// 为什么需要它：预测层（internal/predict）每 15 秒重建一次除数快照，对**每个**
// (账号, 模型) 事件组合各调一次 UsedFn，而 main.go 里注入的 UsedFn 是
// 「ModelWindow(Window{From,To}) + 按 (uid, model) 过滤求和」——每次都全量扫一遍桶。
// 复杂度 O(组合数 × 桶数)，且每次扫描都长时间持 r.mu。
//
// ModelIndex 把这件事拆成两段：一次扫全部桶建索引（O(桶数)），之后每个组合只做
// 二分 + 前缀和查表（O(log 桶数)）。总复杂度 O(桶数 + 组合数 × log 桶数)。
// 口径与 ModelWindow **逐位一致**（同一套 key 归一化、同一个「桶起点落在
// [from,to] 内」判定、同一个脏 scope 规则），因为预测输入错一点就会改变用户
// 看到的预测。

// modelIndexTTL 索引缓存时长。桶在 Add 里随时增长，但预测快照本身 15s 才重建一次
// （predict.divSnapshotTTL），5s 的索引新鲜度足够；且**桶没变就不重建**（见
// ModelIndex 的 version 判定），空闲时零开销。
const modelIndexTTL = 5 * time.Second

type indexPair struct{ uid, model string }

// indexSeries 是单个 (realm, uid, model) 的时间序列：ts 升序，prefix 为前缀和。
type indexSeries struct {
	realm string
	// ts[i] / tokens[i]：能解析出时间的桶（脏 scope 不进这里，窗口口径下本就不计）。
	ts     []time.Time
	tokens []int64
	// prefix[i] = sum(tokens[:i])，长度 len(tokens)+1。区间和 = prefix[hi]-prefix[lo]。
	prefix []int64
	// dirtyTokens 解析不出时间的桶的 token 合计：无窗口口径（from/to 皆零）下
	// ModelWindow 仍会把它们计入，窗口口径下不计。
	dirtyTokens int64
}

// sum 口径与 ModelWindow + 「按 (uid, model[, realm]) 过滤求和」逐位一致：
// 桶起点 ts 满足 from <= ts <= to 才计入（from/to 零值 = 该侧不设界）。
func (s *indexSeries) sum(from, to time.Time) int64 {
	if from.IsZero() && to.IsZero() {
		total := s.dirtyTokens
		for _, t := range s.tokens {
			total += t
		}
		return total
	}
	lo := 0
	if !from.IsZero() {
		lo = sort.Search(len(s.ts), func(i int) bool { return !s.ts[i].Before(from) })
	}
	hi := len(s.ts)
	if !to.IsZero() {
		hi = sort.Search(len(s.ts), func(i int) bool { return s.ts[i].After(to) })
	}
	if hi < lo {
		return 0
	}
	return s.prefix[hi] - s.prefix[lo]
}

// ModelIndex 是一次扫全部桶产出的可批量查询索引（见本节开头）。
// 零值不可用；请通过 Recorder.BuildModelIndex / Recorder.ModelIndex 获取。
type ModelIndex struct {
	byPair map[indexPair][]*indexSeries
}

// Sum 返回 (uid, model) 在 [from, to] 内的 token 消耗合计，realm 的过滤口径与
// main.go 里原 UsedFn 闭包完全一致：realm 为空不过滤；行的 realm 为空（未知域）
// 时也不过滤。
func (ix *ModelIndex) Sum(uid, model, realm string, from, to time.Time) int64 {
	if ix == nil {
		return 0
	}
	var total int64
	for _, s := range ix.byPair[indexPair{uid: uid, model: model}] {
		if realm != "" && s.realm != "" && s.realm != realm {
			continue
		}
		total += s.sum(from, to)
	}
	return total
}

// Series 返回索引里的 (uid, model, realm) 序列条数（测试/诊断用）。
func (ix *ModelIndex) Series() int {
	if ix == nil {
		return 0
	}
	n := 0
	for _, list := range ix.byPair {
		n += len(list)
	}
	return n
}

// BuildModelIndex 立即扫一遍全部桶建索引（不读缓存）。
//
// 持锁只做必要的拷贝（把桶值拷进切片），排序与前缀和都在锁外完成——
// ModelWindow 是在锁内完成整段聚合的，这里刻意反过来把持锁时间压到最短。
func (r *Recorder) BuildModelIndex() *ModelIndex {
	if r == nil {
		return nil
	}
	// statsModel 的锁内等价物：aliasMerge 在锁内取一份快照，避免与 SetAliasMerge 竞争。
	r.mu.Lock()
	merge := r.aliasMerge
	statsModel := func(realm, model string) string {
		if merge != nil {
			if dst := merge(realm, model); dst != "" {
				model = dst
			}
		}
		return canonicalUsageModel(model)
	}

	type acc struct {
		series *indexSeries
		points []indexPoint
	}
	groups := map[indexPair]map[string]*acc{}
	// 直接读增量汇总的 (时间片, realm, uid, model) 行：同一行的 rate 桶已合并，
	// token 合计与旧实现逐桶累加相同。
	for _, ss := range r.summary {
		for key, row := range ss.rows {
			pair := indexPair{uid: key.uid, model: statsModel(key.realm, key.model)}
			realm := strings.ToLower(strings.TrimSpace(key.realm))
			byRealm := groups[pair]
			if byRealm == nil {
				byRealm = map[string]*acc{}
				groups[pair] = byRealm
			}
			a := byRealm[realm]
			if a == nil {
				a = &acc{series: &indexSeries{realm: realm}}
				byRealm[realm] = a
			}
			if ss.hasTS {
				a.points = append(a.points, indexPoint{ts: ss.ts, tokens: row.acc.TotalTokens})
			} else {
				a.series.dirtyTokens += row.acc.TotalTokens
			}
		}
	}
	r.mu.Unlock()

	ix := &ModelIndex{byPair: make(map[indexPair][]*indexSeries, len(groups))}
	for pair, byRealm := range groups {
		list := make([]*indexSeries, 0, len(byRealm))
		for _, a := range byRealm {
			sort.SliceStable(a.points, func(i, j int) bool { return a.points[i].ts.Before(a.points[j].ts) })
			s := a.series
			s.ts = make([]time.Time, len(a.points))
			s.tokens = make([]int64, len(a.points))
			s.prefix = make([]int64, len(a.points)+1)
			for i, p := range a.points {
				s.ts[i] = p.ts
				s.tokens[i] = p.tokens
				s.prefix[i+1] = s.prefix[i] + p.tokens
			}
			list = append(list, s)
		}
		ix.byPair[pair] = list
	}
	return ix
}

type indexPoint struct {
	ts     time.Time
	tokens int64
}

// ModelIndex 返回带缓存的索引：桶没变（version 未动）就复用，变了则在
// modelIndexTTL 之后才重建——既不重复全量扫描，也不会让索引长期滞后于真实数据。
//
// 预测层在一个重建周期里会连着调几十次 UsedFn，全部命中同一份索引。
func (r *Recorder) ModelIndex() *ModelIndex {
	if r == nil {
		return nil
	}
	r.idxMu.Lock()
	defer r.idxMu.Unlock()
	now := time.Now()
	r.mu.Lock()
	ver := r.version
	r.mu.Unlock()
	if r.idx != nil && (ver == r.idxVer || now.Sub(r.idxAt) < modelIndexTTL) {
		return r.idx
	}
	ix := r.BuildModelIndex()
	r.idx = ix
	r.idxAt = now
	r.idxVer = ver
	return ix
}
